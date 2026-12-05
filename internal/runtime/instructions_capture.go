package runtime

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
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

	recheckMu      sync.Mutex
	recheckRunning bool
	recheckAgain   bool

	// scanHook, when set by a test, replaces the instructions scan.
	scanHook func(server, text string, own []*config.ToolMetadata, peers map[string][]*config.ToolMetadata) (string, []scanner.ScanFinding, bool, string)
	// afterScanHook, when set by a test, runs after each phase-2 scan.
	afterScanHook func(server string, attempt int)
}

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
	ctx := r.lifetimeContext()
	if ctx.Err() != nil {
		return
	}
	r.instructions.wg.Add(1)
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
	if r.storageManager == nil {
		return
	}
	// A late callback from a retired client never reaches the record of the
	// server that replaced it (FR-001).
	if r.upstreamManager != nil && source != nil {
		cur, ok := r.upstreamManager.GetClient(serverName)
		if !ok || cur != source {
			return
		}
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
	if err != nil {
		if !errors.Is(err, errInstructionsSkip) && r.logger != nil {
			r.logger.Debug("upstream instructions capture not recorded", zap.String("server", serverName), zap.Error(err))
		}
		return
	}
	r.flushInstructionsEmits(ctx, emits)
	if usable {
		r.scanCapturedInstructions(ctx, serverName, text, hash, boot, seq, inc)
	}
}

var errInstructionsSkip = errors.New("instructions capture skipped")

// setInstructionsCurrent records the captured text on rec. An oversized text
// is kept only as its hash and length.
func setInstructionsCurrent(rec *storage.InstructionsRecord, text, hash string) {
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
}

func (r *Runtime) currentInstructionsScanInputs(serverName string) instructionsScanInputs {
	in := instructionsScanInputs{own: r.ownToolMetadata(serverName), peers: r.collectPeerToolMetadata(serverName)}
	in.ownDigest = toolInventoryDigest(map[string][]*config.ToolMetadata{serverName: in.own})
	in.peersDigest = toolInventoryDigest(in.peers)
	in.bundleDigest = scanner.CurrentBundleDigest()
	if movingBundle != nil {
		in.bundleDigest = movingBundle()
	}
	return in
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
				h.Write([]byte(part))
				h.Write([]byte{0})
			}
		}
		h.Write([]byte{1})
	}
	return hex.EncodeToString(h.Sum(nil))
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
func (r *Runtime) scanCapturedInstructions(ctx context.Context, serverName, text, hash, boot string, seq uint64, inc int64) {
	for attempt := 1; attempt <= instructionsScanRetries; attempt++ {
		if ctx.Err() != nil {
			return
		}
		in := r.currentInstructionsScanInputs(serverName)
		sc := r.runInstructionsScan(serverName, text, hash, in, seq)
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
			if now := r.currentInstructionsScanInputs(serverName); !now.same(in) {
				if attempt < instructionsScanRetries {
					retry = true
					return errInstructionsSkip
				}
				sc.Complete = false
				sc.HoldReason = "scan_inputs_moving"
			}
			prev := rec.Clone()
			d := decideInstructions(prev, text, hash, pol, instructionsScanState{known: true, clean: sc.Verdict == "clean" && len(sc.Findings) == 0, complete: sc.Complete})
			now := time.Now().UTC()
			applyInstructionsDecision(rec, prev, d, now)
			rec.Scan = sc
			if d.approve {
				served := *sc
				rec.ServedCheck = &served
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
