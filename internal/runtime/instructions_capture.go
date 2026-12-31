package runtime

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"hash"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/security/scanner"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/managed"
)

// Spec 146 plan D2: capture of upstream initialize instructions.
//
// Every successful handshake of the current managed client reaches
// onUpstreamInstructions, which stamps it with the next capture sequence of
// this boot and queues it. Phase 1 (under the server's approval lock L1)
// records the text and decides with the scan unknown; phase 2 scans outside
// L1 and decides again under L1 only if the record still holds that capture
// and the scan inputs did not move (FR-012).

// instructionsScanRetries bounds the phase-2 re-scans when its inputs move.
const instructionsScanRetries = 3

// instructionsInputsMoving is the hold reason of a scan whose bundle, coverage
// or inventories moved around it.
const instructionsInputsMoving = "scan_inputs_moving"

// instructionsHeldRowInterval collapses held_changed rows per server (FR-014).
const instructionsHeldRowInterval = time.Hour

// instructionsState is the runtime's per-process capture state.
type instructionsState struct {
	bootOnce sync.Once
	bootID   string
	seq      atomic.Uint64

	mu          sync.Mutex
	lastHeldRow map[string]time.Time

	wg sync.WaitGroup

	// checkSeq numbers served-copy checks in the order they read their
	// inputs; servedSeq (under mu) is the newest one stored per server.
	checkSeq  atomic.Uint64
	servedSeq map[string]uint64

	recheckMu      sync.Mutex
	recheckRunning bool
	recheckAgain   bool

	// scanHook, when set by a test, replaces the instructions scan.
	scanHook func(server, text string, own []*config.ToolMetadata, peers map[string][]*config.ToolMetadata) (string, []scanner.ScanFinding, bool, string)
	// afterScanHook, when set by a test, runs after each phase-2 scan.
	afterScanHook func(server string, attempt int)
	// ownToolsReady, when set by a test, replaces the check that serverName's
	// own tool discovery has completed.
	ownToolsReady func(server string) bool

	// inflight holds, per server, the capture sequences stamped at the
	// handshake whose phase 1 has not finished. An approval refuses while a
	// handshake newer than the record's is still queued (FR-010).
	inflight map[string]map[uint64]bool
	// quarantinedAt records, per server, the capture sequences whose
	// handshake completed while the server was quarantined; an entry lives
	// until its capture finishes both phases.
	quarantinedAt map[string]map[uint64]bool

	// closed is set (under mu) when the runtime closes: no new worker joins
	// wg after it, so Close can wait without racing an Add.
	closed bool
	// ctx/cancel scope capture and check workers; Close cancels it before
	// the lifetime context, joins the workers, and only then stops the
	// activity consumer.
	ctxOnce sync.Once
	ctx     context.Context
	cancel  context.CancelFunc
}

// newestServedCheck records seq as the number of the served-copy check that is
// about to be stored for server; false when a newer one is stored already.
// The caller holds server's approval lock.
func (s *instructionsState) newestServedCheck(server string, seq uint64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if seq < s.servedSeq[server] {
		return false
	}
	if s.servedSeq == nil {
		s.servedSeq = map[string]uint64{}
	}
	s.servedSeq[server] = seq
	return true
}

// workerContext is the context instructions workers run under.
func (s *instructionsState) workerContext() context.Context {
	s.ctxOnce.Do(func() { s.ctx, s.cancel = context.WithCancel(context.Background()) })
	return s.ctx
}

// begin registers a worker; false once the runtime is closing.
func (s *instructionsState) begin() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.workerContext().Err() != nil {
		return false
	}
	s.wg.Add(1)
	return true
}

// shutdown stops new workers, cancels running ones and waits for them.
func (s *instructionsState) shutdown() {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	s.workerContext()
	s.cancel()
	s.wg.Wait()
}

// stamp records seq as serverName's newest handshake.
func (s *instructionsState) stamp(server string, seq uint64, quarantined bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.inflight == nil {
		s.inflight = map[string]map[uint64]bool{}
		s.quarantinedAt = map[string]map[uint64]bool{}
	}
	if s.inflight[server] == nil {
		s.inflight[server] = map[uint64]bool{}
	}
	s.inflight[server][seq] = true
	if quarantined {
		if s.quarantinedAt[server] == nil {
			s.quarantinedAt[server] = map[uint64]bool{}
		}
		s.quarantinedAt[server][seq] = true
	}
}

// unstamp marks seq's phase 1 as finished (recorded or skipped).
func (s *instructionsState) unstamp(server string, seq uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.inflight[server], seq)
	if len(s.inflight[server]) == 0 {
		delete(s.inflight, server)
	}
}

// newestInflight is serverName's newest queued capture sequence (0 if none).
func (s *instructionsState) newestInflight(server string) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	var n uint64
	for seq := range s.inflight[server] {
		if seq > n {
			n = seq
		}
	}
	return n
}

// wasQuarantinedAt reports that the handshake seq of server completed while
// the server was quarantined.
func (s *instructionsState) wasQuarantinedAt(server string, seq uint64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.quarantinedAt[server][seq]
}

// quarantinedInflight reports that a handshake of server completed while
// the server was quarantined and its capture has not finished: until it
// has, every capture of server is decided as for a quarantined server, so a
// handshake after an unbound release cannot baseline the same text first.
func (s *instructionsState) quarantinedInflight(server string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.quarantinedAt[server]) > 0
}

// forget drops what was kept for seq once its capture finished both phases.
func (s *instructionsState) forget(server string, seq uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.quarantinedAt[server], seq)
	if len(s.quarantinedAt[server]) == 0 {
		delete(s.quarantinedAt, server)
	}
}

// instructionsCaptureQueued reports that a handshake of serverName newer than
// rec's capture has completed but is not recorded yet: a review of rec is
// then out of date.
func (r *Runtime) instructionsCaptureQueued(serverName string, rec *storage.InstructionsRecord) bool {
	newest := r.instructions.newestInflight(serverName)
	if newest == 0 {
		return false
	}
	if rec == nil || rec.CaptureBootID != r.instructions.boot() {
		return true
	}
	return newest > rec.CaptureSeq
}

// instructionsOwnToolsWait bounds how long phase 2 waits for the server's
// own tool discovery before it scans (an own tool is otherwise read as a
// peer's). Past it the scan is recorded as incomplete.
var instructionsOwnToolsWait = 30 * time.Second

func (s *instructionsState) boot() string {
	s.bootOnce.Do(func() {
		var b [8]byte
		if _, err := rand.Read(b[:]); err != nil {
			s.bootID = time.Now().UTC().Format(time.RFC3339Nano)
			return
		}
		s.bootID = hex.EncodeToString(b[:])
	})
	return s.bootID
}

// onUpstreamInstructions is the upstream manager's instructions hook. It runs
// on the handshake path (possibly with the core client's lock held), so it
// only stamps the capture and queues it.
func (r *Runtime) onUpstreamInstructions(serverName, text string, source *managed.Client) {
	seq := r.instructions.seq.Add(1)
	quarantined := false
	if cfg := r.Config(); cfg != nil {
		for _, sc := range cfg.Servers {
			if sc != nil && sc.Name == serverName {
				quarantined = sc.Quarantined
				break
			}
		}
	}
	// A release published between the handshake and the read above already
	// says trusted. It replaces the client, so the config of the client that
	// made this handshake still says quarantined.
	if source != nil {
		if sc := source.GetConfig(); sc != nil && sc.Quarantined {
			quarantined = true
		}
	}
	r.instructions.stamp(serverName, seq, quarantined)
	if !r.instructions.begin() {
		r.instructions.unstamp(serverName, seq)
		r.instructions.forget(serverName, seq)
		return
	}
	ctx := r.instructions.workerContext()
	go func() {
		defer r.instructions.wg.Done()
		r.captureInstructions(ctx, serverName, text, source, seq)
	}()
}

// instructionsPolicyHeld reads the trust policy for serverName from storage
// (the committed row and quarantine flag), as resolveToolQuarantineGate does.
// found is false when the server is not configured.
func (r *Runtime) instructionsPolicyHeld(serverName string) (pol instructionsPolicy, entry *config.ServerConfig) {
	cfg := r.Config()
	pol.quarantineOn = cfg != nil && cfg.IsQuarantineEnabled()
	if cfg != nil {
		for _, sc := range cfg.Servers {
			if sc != nil && sc.Name == serverName {
				entry = sc
				break
			}
		}
	}
	if r.storageManager != nil {
		if committed, err := r.storageManager.ConfigCommitted(); err == nil && committed {
			if enabled, ok, qerr := r.storageManager.StoredQuarantineEnabled(); qerr == nil && ok {
				pol.quarantineOn = enabled
			}
			if row, rerr := r.storageManager.GetStoredServer(serverName); rerr == nil && row != nil {
				entry = row.Config
			}
		}
	}
	pol.mode = config.TrustModeManual
	if entry != nil {
		pol.mode = entry.EffectiveTrustMode()
		pol.serverQuarantined = entry.Quarantined
	}
	return pol, entry
}

// getInstructionsRecord returns the record or nil when there is none.
func (r *Runtime) getInstructionsRecord(serverName string) (*storage.InstructionsRecord, error) {
	rec, err := r.storageManager.GetInstructionsRecord(serverName)
	if errors.Is(err, storage.ErrInstructionsNotFound) {
		return nil, nil
	}
	return rec, err
}

// instructionsEmit is what a write publishes after L1 is released.
type instructionsEmit struct {
	server       string
	action       string
	previousHash string
	currentHash  string
	reason       string
	approvedBy   string
	changed      bool
	status       string
}

func (r *Runtime) flushInstructionsEmits(ctx context.Context, emits []instructionsEmit) {
	for _, e := range emits {
		if e.action != "" {
			r.emitInstructionsChangeCtx(ctx, e.server, e.action, e.previousHash, e.currentHash, e.reason, e.approvedBy)
		}
		if e.changed {
			r.publishInstructionsChanged(e.server, e.status)
		}
	}
}

// heldRowAllowed collapses held_changed rows to one per server per hour.
func (r *Runtime) heldRowAllowed(server string, now time.Time) bool {
	r.instructions.mu.Lock()
	defer r.instructions.mu.Unlock()
	if r.instructions.lastHeldRow == nil {
		r.instructions.lastHeldRow = map[string]time.Time{}
	}
	if last, ok := r.instructions.lastHeldRow[server]; ok && now.Sub(last) < instructionsHeldRowInterval {
		return false
	}
	r.instructions.lastHeldRow[server] = now
	return true
}

// instructionsDigestState is the part of a record whose change is announced.
func instructionsDigestState(rec *storage.InstructionsRecord) string {
	if rec == nil {
		return ""
	}
	sc := ""
	if rec.Scan != nil {
		sc = rec.Scan.Hash + rec.Scan.ScannedAt.String()
	}
	served := ""
	if rec.ServedCheck != nil {
		served = rec.ServedCheck.Hash + rec.ServedCheck.ScannedAt.String()
	}
	b, _ := json.Marshal([]any{rec.Status, rec.CurrentHash, rec.ApprovedHash, rec.Blocked, rec.OperatorReviewRequired, sc, served})
	return string(b)
}

// emitForDecision builds the activity/event emit for one written decision.
func (r *Runtime) emitForDecision(prev, rec *storage.InstructionsRecord, d instructionsDecision, now time.Time) instructionsEmit {
	e := instructionsEmit{server: rec.ServerName, currentHash: rec.CurrentHash, status: InstructionsDisplayStatus(rec, false)}
	if prev != nil {
		e.previousHash = prev.ApprovedHash
	}
	e.action = d.action
	if d.approve {
		e.approvedBy = d.approvedBy
	}
	if rec.Status == storage.InstructionsStatusUnusable {
		e.reason = rec.UnusableReason
	}
	if e.action == InstructionsActionHeldChanged && !r.heldRowAllowed(rec.ServerName, now) {
		e.action = ""
	}
	e.changed = instructionsDigestState(prev) != instructionsDigestState(rec)
	return e
}

// captureInstructions runs both phases for one handshake.
func (r *Runtime) captureInstructions(ctx context.Context, serverName, text string, source *managed.Client, seq uint64) {
	phase1Done := false
	defer func() {
		if !phase1Done {
			r.instructions.unstamp(serverName, seq)
		}
		r.instructions.forget(serverName, seq)
	}()
	if r.storageManager == nil {
		return
	}
	// A late callback from a retired client never reaches the record of the
	// server that replaced it (FR-001).
	if !r.instructionsSourceCurrent(serverName, source) {
		r.holdRetiredQuarantinedCapture(serverName, seq)
		return
	}
	inc, err := r.CaptureApprovalIncarnation(serverName, 0)
	if err != nil {
		return
	}
	boot := r.instructions.boot()
	hash := storage.InstructionsHash(text)
	usable := text != "" && len(text) <= MaxUpstreamInstructionsBytes

	var emits []instructionsEmit
	err = r.WithServerApprovalLockAt(serverName, inc, func() error {
		pol, entry := r.instructionsPolicyHeld(serverName)
		if entry == nil || entry.UpstreamInstructionsOff() {
			return errInstructionsSkip
		}
		// Re-checked under L1: a server removed and re-added between the
		// first check and the incarnation read has a new client (FR-001).
		if !r.instructionsSourceCurrent(serverName, source) {
			if r.instructions.wasQuarantinedAt(serverName, seq) {
				if err := r.markInstructionsReviewRequiredHeld(serverName); err != nil {
					return err
				}
			}
			return errInstructionsSkip
		}
		// A server quarantined when the handshake completed is reviewed with
		// the server, even if an unbound release overtook this capture.
		if r.instructions.wasQuarantinedAt(serverName, seq) || r.instructions.quarantinedInflight(serverName) {
			pol.serverQuarantined = true
		}
		prev, err := r.getInstructionsRecord(serverName)
		if err != nil {
			return err
		}
		if prev != nil && prev.CaptureBootID == boot && prev.CaptureSeq >= seq {
			return errInstructionsSkip // an older handshake than the recorded one
		}
		now := time.Now().UTC()
		rec := prev.Clone()
		if rec == nil {
			rec = &storage.InstructionsRecord{ServerName: serverName, FirstSeen: now}
		}
		rec.ServerName = serverName
		if inc > 0 {
			rec.Incarnation = inc
		}
		rec.CaptureBootID, rec.CaptureSeq = boot, seq
		rec.HashSchemaVersion = storage.InstructionsHashSchemaVersion
		setInstructionsCurrent(rec, text, hash)
		d := decideInstructions(prev, text, hash, pol, instructionsScanState{})
		applyInstructionsDecision(rec, prev, d, now)
		enforceInstructionsInvariant(rec, r.logger)
		rec.UpdatedAt = now
		if err := r.storageManager.SaveInstructionsRecord(rec); err != nil {
			return err
		}
		emits = append(emits, r.emitForDecision(prev, rec, d, now))
		return nil
	})
	phase1Done = true
	r.instructions.unstamp(serverName, seq)
	if err != nil {
		if !errors.Is(err, errInstructionsSkip) && r.logger != nil {
			r.logger.Debug("upstream instructions capture not recorded", zap.String("server", serverName), zap.Error(err))
		}
		return
	}
	r.flushInstructionsEmits(ctx, emits)
	if usable {
		r.scanCapturedInstructions(ctx, serverName, text, hash, boot, seq, inc, source)
	}
}

var errInstructionsSkip = errors.New("instructions capture skipped")

// holdRetiredQuarantinedCapture runs when a handshake that completed while
// serverName was quarantined reaches the capture after its client was
// retired (an unbound release reconnects the server). Its text is never
// recorded from the retired client (FR-001), but the record is marked
// operator_review_required under L1 before the stamp is dropped, so the
// replacement connection's handshake (same or other text) is held for an
// operator instead of being baselined as the first text of a trusted server.
func (r *Runtime) holdRetiredQuarantinedCapture(serverName string, seq uint64) {
	if !r.instructions.wasQuarantinedAt(serverName, seq) {
		return
	}
	inc, err := r.CaptureApprovalIncarnation(serverName, 0)
	if err != nil {
		return
	}
	err = r.WithServerApprovalLockAt(serverName, inc, func() error {
		return r.markInstructionsReviewRequiredHeld(serverName)
	})
	if err != nil && r.logger != nil {
		r.logger.Debug("upstream instructions review hold not recorded", zap.String("server", serverName), zap.Error(err))
	}
}

// markInstructionsReviewRequiredHeld marks serverName's record
// operator_review_required (creating an absent record holding only the
// mark). The caller holds serverName's approval lock.
func (r *Runtime) markInstructionsReviewRequiredHeld(serverName string) error {
	_, entry := r.instructionsPolicyHeld(serverName)
	if entry == nil || entry.UpstreamInstructionsOff() {
		return nil
	}
	rec, err := r.getInstructionsRecord(serverName)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	if rec == nil {
		rec = &storage.InstructionsRecord{ServerName: serverName, FirstSeen: now, Status: storage.InstructionsStatusAbsent,
			HashSchemaVersion: storage.InstructionsHashSchemaVersion}
	} else if rec.OperatorReviewRequired {
		return nil
	}
	rec.OperatorReviewRequired = true
	rec.UpdatedAt = now
	return r.storageManager.SaveInstructionsRecord(rec)
}

// instructionsSourceCurrent reports that source is still serverName's
// managed client (true when either is unknown, as in tests).
func (r *Runtime) instructionsSourceCurrent(serverName string, source *managed.Client) bool {
	if r.upstreamManager == nil || source == nil {
		return true
	}
	cur, ok := r.upstreamManager.GetClient(serverName)
	return ok && cur == source
}

// setInstructionsCurrent records the captured text on rec. An oversized text
// is kept only as its hash and length.
func setInstructionsCurrent(rec *storage.InstructionsRecord, text, hash string) {
	if rec.CurrentHash != hash {
		rec.Scan = nil // the previous text's evidence never describes this one
	}
	rec.CurrentHash = hash
	rec.CurrentBytes = len(text)
	rec.UnusableReason = ""
	if len(text) > MaxUpstreamInstructionsBytes {
		rec.Current = ""
		rec.UnusableReason = storage.InstructionsUnusableSize
		return
	}
	rec.Current = text
}

// instructionsScanInputs are the own and peer inventories a scan runs over,
// with their digests and the active bundle digest.
type instructionsScanInputs struct {
	own          []*config.ToolMetadata
	peers        map[string][]*config.ToolMetadata
	ownDigest    string
	peersDigest  string
	bundleDigest string
	// coverageDegraded is the bundle coverage read before the scan.
	coverageDegraded bool
}

func (r *Runtime) currentInstructionsScanInputs(serverName string) instructionsScanInputs {
	in := instructionsScanInputs{own: r.ownToolMetadata(serverName), peers: r.collectPeerToolMetadata(serverName)}
	in.ownDigest = toolInventoryDigest(map[string][]*config.ToolMetadata{serverName: in.own})
	in.peersDigest = toolInventoryDigest(in.peers)
	in.bundleDigest = scanner.CurrentBundleDigest()
	if movingBundle != nil {
		in.bundleDigest = movingBundle()
	}
	in.coverageDegraded, _ = scanner.BundleCoverageDegraded()
	in.bundleDigest = withBundleCoverage(in.bundleDigest, in.coverageDegraded)
	return in
}

// withBundleCoverage keys a bundle digest with its coverage state, so a
// check made under complete coverage is not reused once the same bundle's
// coverage degrades (and the other way round).
func withBundleCoverage(digest string, degraded bool) string {
	if degraded {
		return digest + "+degraded"
	}
	return digest
}

// movingBundle, when set by a test, replaces the active bundle digest.
var movingBundle func() string

func (in instructionsScanInputs) same(o instructionsScanInputs) bool {
	return in.ownDigest == o.ownDigest && in.peersDigest == o.peersDigest && in.bundleDigest == o.bundleDigest
}

// ownToolMetadata returns serverName's published tools from the StateView.
func (r *Runtime) ownToolMetadata(serverName string) []*config.ToolMetadata {
	if r.supervisor == nil {
		return nil
	}
	snapshot := r.supervisor.StateView().Snapshot()
	if snapshot == nil {
		return nil
	}
	status := snapshot.Servers[serverName]
	if status == nil {
		return nil
	}
	metas := make([]*config.ToolMetadata, 0, len(status.Tools))
	for i := range status.Tools {
		t := status.Tools[i]
		paramsJSON := ""
		if t.InputSchema != nil {
			if raw, err := json.Marshal(t.InputSchema); err == nil {
				paramsJSON = string(raw)
			}
		}
		metas = append(metas, &config.ToolMetadata{
			ServerName: serverName, Name: t.Name, RawName: t.Name, Description: t.Description,
			ParamsJSON: paramsJSON, OutputSchemaJSON: t.OutputSchemaJSON,
		})
	}
	return metas
}

// toolInventoryDigest is a stable digest of an inventory.
func toolInventoryDigest(inv map[string][]*config.ToolMetadata) string {
	names := make([]string, 0, len(inv))
	for n := range inv {
		names = append(names, n)
	}
	sort.Strings(names)
	h := sha256.New()
	for _, n := range names {
		tools := append([]*config.ToolMetadata(nil), inv[n]...)
		sort.Slice(tools, func(i, j int) bool { return tools[i].Name < tools[j].Name })
		for _, t := range tools {
			if t == nil {
				continue
			}
			for _, part := range []string{n, t.Name, t.Description, t.ParamsJSON, t.OutputSchemaJSON} {
				writeDigestField(h, part)
			}
		}
		writeDigestField(h, "") // end of server
	}
	return hex.EncodeToString(h.Sum(nil))
}

// writeDigestField writes s length-prefixed, so field boundaries are
// unambiguous whatever bytes a description holds.
func writeDigestField(h hash.Hash, s string) {
	var n [8]byte
	binary.BigEndian.PutUint64(n[:], uint64(len(s)))
	h.Write(n[:])
	h.Write([]byte(s))
}

// ownToolsDiscovered reports that serverName's tool discovery has completed
// for its live connection: the published discovery carries the live
// client's connection epoch (source, or the manager's current client).
func (r *Runtime) ownToolsDiscovered(serverName string, source *managed.Client) bool {
	if r.instructions.ownToolsReady != nil {
		return r.instructions.ownToolsReady(serverName)
	}
	if r.supervisor == nil {
		return true
	}
	snapshot := r.supervisor.StateView().Snapshot()
	if snapshot == nil {
		return false
	}
	status := snapshot.Servers[serverName]
	if status == nil || !status.ToolsDiscovered {
		return false
	}
	if source == nil && r.upstreamManager != nil {
		if cur, ok := r.upstreamManager.GetClient(serverName); ok {
			source = cur
		}
	}
	if source == nil {
		return true
	}
	// A Connect whose handshake was reported has not opened its epoch yet:
	// the published discovery belongs to the previous connection.
	if source.ConnectInProgress() {
		return false
	}
	return status.DiscoveryEpoch == source.ConnectionEpoch()
}

// liveConnectionAt reports that discoveryEpoch (read with the inventory) is
// the live managed client's connection epoch and no Connect is opening a
// newer one.
func (r *Runtime) liveConnectionAt(serverName string, discoveryEpoch int64) bool {
	if r.instructions.ownToolsReady != nil {
		return r.instructions.ownToolsReady(serverName)
	}
	if r.supervisor == nil || r.upstreamManager == nil {
		return true
	}
	cur, ok := r.upstreamManager.GetClient(serverName)
	if !ok || cur == nil {
		return false // no live connection: nothing certifies the inventory
	}
	return !cur.ConnectInProgress() && cur.ConnectionEpoch() == discoveryEpoch
}

// ownDiscoveryEpoch returns the published discovery epoch of serverName and
// whether a discovery is published at all.
func (r *Runtime) ownDiscoveryEpoch(serverName string) (int64, bool) {
	if r.instructions.ownToolsReady != nil || r.supervisor == nil {
		return 0, true
	}
	snapshot := r.supervisor.StateView().Snapshot()
	if snapshot == nil {
		return 0, false
	}
	status := snapshot.Servers[serverName]
	if status == nil || !status.ToolsDiscovered {
		return 0, false
	}
	return status.DiscoveryEpoch, true
}

// waitOwnToolsDiscovered waits up to instructionsOwnToolsWait for
// serverName's tool discovery; false when it did not complete.
func (r *Runtime) waitOwnToolsDiscovered(ctx context.Context, serverName string, source *managed.Client) bool {
	deadline := time.Now().Add(instructionsOwnToolsWait)
	for {
		if r.ownToolsDiscovered(serverName, source) {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(250 * time.Millisecond):
		}
	}
}

// runInstructionsScan scans text against in.
func (r *Runtime) runInstructionsScan(serverName, text, hash string, in instructionsScanInputs, seq uint64) *storage.InstructionsScan {
	scanFn := scanner.ScanInstructionsVerdict
	if r.instructions.scanHook != nil {
		scanFn = r.instructions.scanHook
	}
	verdict, findings, coverageOK, bundleDigest := scanFn(serverName, text, in.own, in.peers)
	sc := &storage.InstructionsScan{
		Hash: hash, BundleDigest: bundleDigest, OwnToolsDigest: in.ownDigest, PeersDigest: in.peersDigest,
		CaptureSeq: seq, Verdict: verdict, Complete: coverageOK, ScannedAt: time.Now().UTC(),
	}
	if sc.BundleDigest == "" {
		sc.BundleDigest = in.bundleDigest
	} else {
		sc.BundleDigest = withBundleCoverage(sc.BundleDigest, in.coverageDegraded)
	}
	// Coverage that moved around the scan: a complete result is only
	// trusted when coverage was complete before, inside (the scanner's own
	// snapshot, part of coverageOK) and after the scan; otherwise it is
	// incomplete and never reused (HoldReason set).
	after, _ := scanner.BundleCoverageDegraded()
	if after != in.coverageDegraded || (coverageOK && in.coverageDegraded) {
		sc.Complete = false
		sc.HoldReason = instructionsInputsMoving
	} else if !coverageOK && !in.coverageDegraded {
		// Incomplete for a reason the surrounding reads did not see (the
		// scanner's snapshot was degraded, or checks failed): never reused,
		// so a recovered coverage is checked again.
		sc.HoldReason = "scan_incomplete"
	}
	// The bundle was switched before the scan and back after it: the result
	// says nothing about the active bundle.
	if sc.BundleDigest != in.bundleDigest {
		sc.Complete = false
		sc.HoldReason = instructionsInputsMoving
	}
	const maxFindings = 20
	for i, f := range findings {
		sc.Signals = append(sc.Signals, f.Signals...)
		if i < maxFindings {
			ev := f.Evidence
			if len(ev) > 512 {
				ev = ev[:512]
			}
			sc.Findings = append(sc.Findings, storage.InstructionsFinding{Rule: f.RuleID, Severity: f.Severity, Evidence: ev, Signals: f.Signals})
		}
	}
	return sc
}

// scanCapturedInstructions is phase 2 (FR-012).
func (r *Runtime) scanCapturedInstructions(ctx context.Context, serverName, text, hash, boot string, seq uint64, inc int64, source *managed.Client) {
	// A quarantined server's text is pending whatever the scan says, and its
	// tools are captured for review outside the live inventory: no wait.
	quarantined := r.instructions.wasQuarantinedAt(serverName, seq)
	var ownReady bool
	if quarantined {
		ownReady = r.ownToolsDiscovered(serverName, source)
	} else {
		ownReady = r.waitOwnToolsDiscovered(ctx, serverName, source)
	}
	for attempt := 1; attempt <= instructionsScanRetries; attempt++ {
		if ctx.Err() != nil {
			return
		}
		checkSeq := r.instructions.checkSeq.Add(1)
		in := r.currentInstructionsScanInputs(serverName)
		sc := r.runInstructionsScan(serverName, text, hash, in, seq)
		if !ownReady {
			sc.Complete = false
			sc.HoldReason = "own_tools_pending"
		}
		if r.instructions.afterScanHook != nil {
			r.instructions.afterScanHook(serverName, attempt)
		}
		retry := false
		var emits []instructionsEmit
		err := r.WithServerApprovalLockAt(serverName, inc, func() error {
			rec, err := r.getInstructionsRecord(serverName)
			if err != nil {
				return err
			}
			if rec == nil || rec.CaptureBootID != boot || rec.CaptureSeq != seq {
				return errInstructionsSkip // a newer capture owns the record
			}
			pol, entry := r.instructionsPolicyHeld(serverName)
			if entry == nil || entry.UpstreamInstructionsOff() {
				return errInstructionsSkip
			}
			if r.instructions.wasQuarantinedAt(serverName, seq) || r.instructions.quarantinedInflight(serverName) {
				pol.serverQuarantined = true
			}
			if now := r.currentInstructionsScanInputs(serverName); !now.same(in) || sc.BundleDigest != in.bundleDigest {
				if attempt < instructionsScanRetries {
					retry = true
					return errInstructionsSkip
				}
				sc.Complete = false
				sc.HoldReason = instructionsInputsMoving
			}
			prev := rec.Clone()
			d := decideInstructions(prev, text, hash, pol, instructionsScanState{known: true, clean: sc.Verdict == "clean" && len(sc.Findings) == 0, complete: sc.Complete})
			now := time.Now().UTC()
			applyInstructionsDecision(rec, prev, d, now)
			rec.Scan = sc
			if d.approve {
				served := *sc
				rec.ServedCheck = &served
				r.instructions.newestServedCheck(serverName, checkSeq)
			}
			enforceInstructionsInvariant(rec, r.logger)
			rec.UpdatedAt = now
			if err := r.storageManager.SaveInstructionsRecord(rec); err != nil {
				return err
			}
			emits = append(emits, r.emitForDecision(prev, rec, d, now))
			if d.approve && d.approvedBy == "auto" && !sc.CleanAndComplete() {
				emits = append(emits, instructionsEmit{server: serverName, action: InstructionsActionWithheld, currentHash: rec.ApprovedHash, reason: "served_check"})
			}
			return nil
		})
		if retry {
			continue
		}
		if err == nil {
			r.flushInstructionsEmits(ctx, emits)
		}
		return
	}
}

// waitInstructionsCaptures waits for queued captures (tests and Close).
func (r *Runtime) waitInstructionsCaptures() { r.instructions.wg.Wait() }
