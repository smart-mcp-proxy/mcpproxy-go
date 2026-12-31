package server

import (
	"context"
	"errors"
	"sort"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/security/scanner"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/telemetry"
)

// Post-activation re-protection sweep (Spec 101 FR-019, SC-009; tasks B17).
//
// When a new TPA bundle activates, already-approved tools may match a signature
// that did not exist when they were approved. The sweep re-checks them from
// cached data only: leg (i) refreshes the held-scan evidence of pending and
// changed tools, leg (ii) runs a cached informational scan of every
// non-quarantined server with approved tools. It never approves, unquarantines
// or revokes anything (RT-02): findings flow toward human review only. It never
// connects to an upstream and never calls the live StartScan, so a server that
// is down, slow or hostile cannot influence it.

const (
	// defaultReprotectServerPause is the pause between two servers' scans, so a
	// large install does not run a burst of scans back to back.
	defaultReprotectServerPause = 2 * time.Second
	// reprotectMaxAttempts is how often one server's cached scan may fail to
	// start before the sweep gives up on it (and does not write its marker).
	reprotectMaxAttempts = 3

	// Reasons a sweep reports when it failed (BundleReprotectStatus.Reason).
	reprotectReasonScanFailed         = "scan_failed"
	reprotectReasonStorageUnavailable = "storage_unavailable"
)

// bundleReprotectState is the sweep's bookkeeping. The zero value is ready to
// use; the func and duration fields are test seams (nil/zero = production).
type bundleReprotectState struct {
	mu      sync.Mutex
	closed  bool
	nextID  int
	cancels map[int]context.CancelFunc
	// last is the digest of the most recent sweep started and latest the
	// digest of the newest activation seen: the same digest re-fired starts
	// nothing, and a sweep whose digest is no longer the latest is abandoned.
	last   string
	latest string
	// latestSeq is the highest dispatch sequence (BundleActivation.Seq) seen.
	// Observers run on separate goroutines, so a stale event can arrive after
	// a newer one; it is dropped.
	latestSeq uint64
	// suspended is true while the last sweep ended suspended by the
	// auto_baseline_scan kill switch; resumeSuspendedReprotect clears it.
	suspended bool
	// done remembers, for the digest in doneDigest, every cached scan job the
	// scanner ACCEPTED (registered) for a server - settled or not, with its
	// job ID and last known outcome - so a retry of a partly failed or
	// suspended sweep never registers a second job for a (server, digest) pair
	// (B17): a settled one is skipped, an unsettled or failed one is
	// re-inspected by job ID. It is reset whenever a sweep starts for a
	// different digest.
	doneDigest string
	done       map[string]reprotectOutcome
	// runMu serializes sweeps.
	runMu sync.Mutex

	statusSink       func(scanner.BundleReprotectStatus)
	refreshHeld      func(server string) error
	reevaluateTitles func(server string) error
	activeDigest     func() string
	recordHit        func()
	serverPause      time.Duration
	busyRetryDelay   time.Duration
}

func (st *bundleReprotectState) pause() time.Duration {
	if st.serverPause != 0 {
		return st.serverPause
	}
	return defaultReprotectServerPause
}

func (st *bundleReprotectState) busyDelay() time.Duration {
	if st.busyRetryDelay != 0 {
		return st.busyRetryDelay
	}
	return informationalRescanDebounce
}

// beginReprotect registers one sweep goroutine: it derives its context from
// parent, records the cancel so stopBundleReprotect can end it, and adds it to
// the WaitGroup Shutdown waits on. It refuses (ok=false) once the server is
// stopping. The closed check and the Add share one critical section with
// stopBundleReprotect's flag flip, so no Add can race the Wait.
func (s *Server) beginReprotect(parent context.Context) (ctx context.Context, end func(), ok bool) {
	st := &s.bundleReprotect
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.closed {
		return nil, nil, false
	}
	ctx, cancel := context.WithCancel(parent)
	if st.cancels == nil {
		st.cancels = make(map[int]context.CancelFunc)
	}
	st.nextID++
	id := st.nextID
	st.cancels[id] = cancel
	s.bundleReprotectWG.Add(1)
	return ctx, func() {
		cancel()
		st.mu.Lock()
		delete(st.cancels, id)
		st.mu.Unlock()
		s.bundleReprotectWG.Done()
	}, true
}

// stopBundleReprotect stops the sweep machinery for Shutdown: it refuses new
// sweeps, cancels the running ones and waits for their goroutines, so no sweep
// writes to the store once runtime.Close begins.
func (s *Server) stopBundleReprotect() {
	st := &s.bundleReprotect
	st.mu.Lock()
	st.closed = true
	for _, cancel := range st.cancels {
		cancel()
	}
	st.mu.Unlock()
	s.bundleReprotectWG.Wait()
}

// handleBundleActivation is the activation observer. It runs the sweep for one
// activation on the observer's own goroutine (the scanner dispatches observers
// off bundleRT.mu), tracked by bundleReprotectWG and bound to the informational
// scan context.
func (s *Server) handleBundleActivation(act scanner.BundleActivation) {
	ctx, end, ok := s.beginReprotect(s.informationalScanContext())
	if !ok {
		return
	}
	defer end()
	s.runBundleReprotect(ctx, act)
}

// runBundleReprotectCatchUp re-runs the sweep at startup when the persisted
// marker (storage.BundleReprotectState) differs from the active bundle digest:
// it covers the construction-time activation, a crash mid-sweep and a binary
// upgrade that changes the embedded corpus. It waits out the same startup delay
// as the baseline sweep so the cross-server snapshot is populated.
func (s *Server) runBundleReprotectCatchUp(ctx context.Context) {
	sweepCtx, end, ok := s.beginReprotect(ctx)
	if !ok {
		return
	}
	defer end()
	sm := s.runtime.StorageManager()
	if sm == nil {
		return
	}
	if delay := s.infoScanSweepDelay; delay > 0 {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-sweepCtx.Done():
			return
		case <-timer.C:
		}
	}
	digest := s.activeBundleDigest()
	if digest == "" {
		return
	}
	state, err := sm.LoadBundleReprotectState()
	if err != nil {
		// Unknown marker state: do not sweep on every start.
		s.logger.Warn("bundle re-protection catch-up: could not read the marker, skipping", zap.Error(err))
		return
	}
	if state.FullDigest == digest {
		return
	}
	s.runBundleReprotectFrom(sweepCtx, scanner.BundleActivation{Digest: digest, ActivatedAt: time.Now()}, true)
}

// startStartupReprotect launches the tracked startup catch-up. Both transports
// call it: the construction-time activation predates the activation observer,
// so without it a restart that serves a different bundle than the previous run
// would leave held tools carrying the old bundle's verdict. On stdio there is
// no scanner Service, so only leg (i), the held-evidence refresh, runs there
// and leg (ii) stays inert.
func (s *Server) startStartupReprotect(ctx context.Context) {
	go s.runBundleReprotectCatchUp(ctx)
}

func (s *Server) activeBundleDigest() string {
	if fn := s.bundleReprotect.activeDigest; fn != nil {
		return fn()
	}
	return scanner.BundleStatus().FullDigest
}

// runBundleReprotect sweeps once for act's bundle. A digest equal to the last
// sweep's starts nothing; sweeps are serialized, and one whose digest was
// superseded by a newer activation stops between servers.
func (s *Server) runBundleReprotect(ctx context.Context, act scanner.BundleActivation) {
	s.runBundleReprotectFrom(ctx, act, false)
}

// runBundleReprotectFrom is runBundleReprotect with the origin of the event.
// A synthetic event (the startup catch-up and the kill-switch resume) carries
// no dispatch sequence and read its digest some time before it gets here, so
// it must never supersede a real activation: it is dropped unless its digest
// is still the one serving and no newer sequenced activation names another.
func (s *Server) runBundleReprotectFrom(ctx context.Context, act scanner.BundleActivation, synthetic bool) {
	if !s.runBundleReprotectOnce(ctx, act, synthetic) || ctx.Err() != nil {
		return
	}
	// The sweep ended suspended, yet automatic scans are on again: the
	// operator re-enabled them while the sweep was still running, so the
	// config-reload resume saw the suspended flag unset (it is published only
	// when a sweep returns) and returned. Resume here, after the sweep's
	// serialization is released and on this tracked goroutine; the digest
	// bookkeeping deduplicates it against a concurrent reload-driven resume.
	s.resumeSuspendedReprotect()
}

// runBundleReprotectOnce is one sweep attempt. It reports whether the sweep
// ended suspended while the auto_baseline_scan switch is already back on - a
// resume that nothing else would schedule. The switch is read AFTER the
// suspended flag is published, so either a reload's resume sees the flag or
// this recheck sees the switch.
func (s *Server) runBundleReprotectOnce(ctx context.Context, act scanner.BundleActivation, synthetic bool) (resume bool) {
	if act.Digest == "" {
		return false
	}
	serving := ""
	if synthetic {
		serving = s.activeBundleDigest()
	}
	st := &s.bundleReprotect
	st.mu.Lock()
	if synthetic {
		if serving != act.Digest || (st.latestSeq != 0 && st.latest != act.Digest) {
			st.mu.Unlock()
			return
		}
	}
	if act.Seq != 0 {
		if act.Seq < st.latestSeq {
			st.mu.Unlock()
			return
		}
		st.latestSeq = act.Seq
	}
	st.latest = act.Digest
	if st.last == act.Digest {
		st.mu.Unlock()
		return
	}
	st.last = act.Digest
	if st.doneDigest != act.Digest {
		st.doneDigest, st.done = act.Digest, nil
	}
	st.mu.Unlock()

	st.runMu.Lock()
	defer st.runMu.Unlock()
	superseded := func() bool {
		st.mu.Lock()
		defer st.mu.Unlock()
		return st.latest != act.Digest
	}
	if ctx.Err() != nil || superseded() {
		return
	}
	result := s.reprotectSweep(ctx, act, superseded)

	// "last" means "swept to completion": a sweep that failed, was suspended or
	// was abandoned must not leave its digest latched, or the same digest could
	// never be retried in-process.
	st.mu.Lock()
	if result != reprotectSweepCompleted && st.last == act.Digest {
		st.last = ""
	}
	published := false
	if st.latest == act.Digest {
		// A failure elsewhere does not clear the deferral: the switch-off skipped
		// cached scans that only a resume can run.
		st.suspended = result == reprotectSweepSuspended || result == reprotectSweepFailedSuspended
		published = st.suspended
	}
	st.mu.Unlock()
	// Read the live switch only after the flag is visible (see the doc).
	return published && s.informationalScansEnabled()
}

// resumeSuspendedReprotect re-runs a sweep that ended suspended by the
// auto_baseline_scan kill switch, once the switch is back on. It sweeps the
// bundle that serves now. Called (off the event loop) from the config reload
// path; a no-op unless the last sweep was suspended and scans are enabled.
func (s *Server) resumeSuspendedReprotect() {
	st := &s.bundleReprotect
	st.mu.Lock()
	suspended := st.suspended
	st.mu.Unlock()
	if !suspended || !s.informationalScansEnabled() {
		return
	}
	digest := s.activeBundleDigest()
	if digest == "" {
		return
	}
	ctx, end, ok := s.beginReprotect(s.informationalScanContext())
	if !ok {
		return
	}
	defer end()
	s.runBundleReprotectFrom(ctx, scanner.BundleActivation{Digest: digest, ActivatedAt: time.Now()}, true)
}

// reprotectSweep walks every configured server once: leg (i) for servers with
// held records, then leg (ii) for non-quarantined servers with approved ones.
func (s *Server) reprotectSweep(ctx context.Context, act scanner.BundleActivation, superseded func() bool) reprotectSweepResult {
	sm := s.runtime.StorageManager()
	if sm == nil {
		return reprotectSweepIncomplete
	}
	s.publishReprotectStatus(scanner.BundleReprotectStatus{State: scanner.ReprotectStateRunning})
	servers, err := sm.ListUpstreamServers()
	if err != nil {
		s.logger.Warn("bundle re-protection: could not list servers", zap.Error(err))
		s.publishReprotectStatus(scanner.BundleReprotectStatus{State: scanner.ReprotectStateFailed, Reason: reprotectReasonStorageUnavailable})
		return reprotectSweepIncomplete
	}
	sort.Slice(servers, func(i, j int) bool { return servers[i].Name < servers[j].Name })

	scanSvc := s.securityScannerSvc()
	// Leg (ii) needs a scanner service (absent in stdio mode) and the
	// auto_baseline_scan kill switch; with the switch off the sweep is
	// suspended and says so on every status surface.
	suspended := scanSvc != nil && !s.informationalScansEnabled()

	var scanned, hits, failed int
	scannedAny := false
	for _, sc := range servers {
		if ctx.Err() != nil || superseded() {
			s.logger.Debug("bundle re-protection sweep abandoned", zap.String("digest", shortDigest(act.Digest)))
			return reprotectSweepIncomplete
		}
		if sc == nil || sc.Name == "" {
			continue
		}
		records, err := sm.ListToolApprovals(sc.Name)
		if err != nil {
			failed++
			s.logger.Debug("bundle re-protection: could not read tool approvals", zap.String("server", sc.Name), zap.Error(err))
			continue
		}
		hasHeld, hasApproved := false, false
		for _, rec := range records {
			if rec == nil {
				continue
			}
			switch rec.Status {
			case storage.ToolApprovalStatusPending, storage.ToolApprovalStatusChanged:
				hasHeld = true
			case storage.ToolApprovalStatusApproved:
				hasApproved = true
			}
		}

		// Leg (i): evidence on held tools, quarantined servers included.
		if hasHeld {
			if err := s.reprotectRefreshHeld(sc.Name); err != nil {
				failed++
				s.logger.Debug("bundle re-protection: held evidence refresh failed", zap.String("server", sc.Name), zap.Error(err))
			}
		}

		// Titles are not part of either leg: every withheld one is scanned
		// again on its own, whatever the server's state (Spec 137 FR-010).
		if err := s.reprotectTitles(sc.Name); err != nil {
			failed++
			s.logger.Debug("bundle re-protection: title re-evaluation failed", zap.String("server", sc.Name), zap.Error(err))
		}

		// Leg (ii): a cached informational scan of the approved tools.
		if !hasApproved || sc.Quarantined || scanSvc == nil {
			continue
		}
		// A retry of a partly failed or suspended sweep resumes the servers
		// that have no accepted job for this digest yet. A server whose job
		// was already accepted gets no second one (one job and one hit
		// contribution per server and digest): a settled verdict is reused, a
		// failed or unsettled job is re-inspected by its job ID and, while it
		// still has no verdict, keeps the sweep incomplete (the next startup
		// catch-up is the retry path).
		if prior, ok := s.reprotectAcceptedScan(act.Digest, sc.Name); ok {
			if prior.kind != reprotectScanned {
				prior = s.reprotectRecheckAccepted(ctx, scanSvc, act.Digest, sc.Name, prior)
				if prior.kind == reprotectScanned && prior.hit {
					s.reprotectRecordHit()
				}
			}
			if prior.kind == reprotectScanned {
				scanned++
				if prior.hit {
					hits++
				}
			} else {
				failed++
			}
			continue
		}
		if !s.informationalScansEnabled() {
			suspended = true
			continue
		}
		if scannedAny && !sleepContext(ctx, s.bundleReprotect.pause()) {
			return reprotectSweepIncomplete
		}
		if superseded() {
			return reprotectSweepIncomplete
		}
		outcome := s.reprotectScanServer(ctx, scanSvc, sc.Name, act.Digest, superseded)
		switch outcome.kind {
		case reprotectAborted:
			return reprotectSweepIncomplete
		case reprotectSuspended:
			suspended = true
		case reprotectFailed:
			failed++
		case reprotectScanned:
			scanned++
			scannedAny = true
			outcome.accepted = true
			s.reprotectRememberScan(act.Digest, sc.Name, outcome)
			if outcome.hit {
				hits++
				s.reprotectRecordHit()
			}
		}
	}

	if ctx.Err() != nil || superseded() {
		return reprotectSweepIncomplete
	}
	status := scanner.BundleReprotectStatus{State: scanner.ReprotectStateIdle, ServersScanned: scanned, ServersWithHits: hits}
	switch {
	case failed > 0:
		status.State, status.Reason = scanner.ReprotectStateFailed, reprotectReasonScanFailed
	case suspended:
		status.State, status.Reason = scanner.ReprotectStateSuspended, scanner.ReprotectReasonAutoBaselineScanOff
	default:
		now := time.Now().UTC()
		status.LastCompletedAt = &now
	}
	s.publishReprotectStatus(status)

	// The marker is written only when the whole sweep, scan leg included, ran
	// and nothing failed: it is the catch-up's only memory.
	if failed == 0 && !suspended && scanSvc != nil && ctx.Err() == nil {
		if err := sm.SaveBundleReprotectState(storage.BundleReprotectState{FullDigest: act.Digest, CompletedAt: time.Now().UTC()}); err != nil {
			s.logger.Warn("bundle re-protection: failed to persist the completion marker", zap.Error(err))
		}
	}
	s.logger.Info("bundle re-protection sweep completed",
		zap.String("digest", shortDigest(act.Digest)),
		zap.Bool("rollback", act.Rollback),
		zap.Int("servers_scanned", scanned),
		zap.Int("servers_with_hits", hits),
		zap.Int("failed", failed),
		zap.Bool("suspended", suspended))
	switch {
	case failed > 0 && suspended:
		return reprotectSweepFailedSuspended
	case failed > 0:
		return reprotectSweepIncomplete
	case suspended:
		return reprotectSweepSuspended
	case scanSvc == nil:
		return reprotectSweepIncomplete
	}
	return reprotectSweepCompleted
}

// reprotectSweepResult is how one sweep ended.
type reprotectSweepResult int

const (
	// reprotectSweepIncomplete: failed, abandoned, aborted or no scanner.
	reprotectSweepIncomplete reprotectSweepResult = iota
	// reprotectSweepSuspended: ended because auto_baseline_scan is off.
	reprotectSweepSuspended
	// reprotectSweepFailedSuspended: a leg failed AND the kill switch skipped
	// cached scans. Reported as failed, retried like any failure, but the
	// deferral is tracked on its own so the resume still fires.
	reprotectSweepFailedSuspended
	// reprotectSweepCompleted: every leg ran and nothing failed.
	reprotectSweepCompleted
)

type reprotectOutcomeKind int

const (
	reprotectSkipped reprotectOutcomeKind = iota
	reprotectScanned
	reprotectFailed
	reprotectSuspended
	reprotectAborted
)

type reprotectOutcome struct {
	kind reprotectOutcomeKind
	hit  bool
	// accepted and jobID identify the cached scan job the scanner registered
	// for the server, when one was; they survive in the sweep's bookkeeping so
	// a resume re-inspects that job instead of registering another.
	accepted bool
	jobID    string
}

// Why a cached scan ended without a usable verdict (reprotectScanServer maps
// each to an outcome).
var (
	// errReprotectSuspended: the auto_baseline_scan kill switch was found off
	// at the last decision point before the job would have started.
	errReprotectSuspended = errors.New("automatic scans were switched off before the cached scan started")
	// errReprotectSuperseded: a newer bundle activated while the sweep waited
	// for the scan queue; its job would be labelled with a stale digest.
	errReprotectSuperseded = errors.New("the sweep was superseded by a newer bundle activation before the cached scan started")
	// errReprotectSettleTimeout: the job did not finish within the settle
	// timeout. It was cancelled and joined; it is a failure, never a success.
	errReprotectSettleTimeout = errors.New("the cached scan did not finish in time")
	// errReprotectNoVerdict: the job finished but left no terminal summary.
	errReprotectNoVerdict = errors.New("the cached scan finished without a terminal verdict")
)

// reprotectScanServer runs one server's cached scan with its retry rules: a
// busy answer (ErrScanInProgress) re-arms without spending a failure, a server
// with nothing to scan is skipped, any other error spends one of the
// reprotectMaxAttempts. Each attempt holds infoScanRunMu, so the sweep never
// runs concurrently with an admission or per-change informational scan.
func (s *Server) reprotectScanServer(ctx context.Context, scanSvc securityScannerService, name, digest string, superseded func() bool) reprotectOutcome {
	attempts, busy := 0, 0
	for {
		if ctx.Err() != nil || superseded() {
			return reprotectOutcome{kind: reprotectAborted}
		}
		if !s.informationalScansEnabled() {
			return reprotectOutcome{kind: reprotectSuspended}
		}
		summary, err := s.startReprotectScan(ctx, scanSvc, name, digest, superseded)
		switch {
		case err == nil:
			if summary.Status == "failed" {
				return reprotectOutcome{kind: reprotectFailed}
			}
			return reprotectOutcome{kind: reprotectScanned, hit: summary.Status == "dangerous"}
		case errors.Is(err, errReprotectSuspended):
			return reprotectOutcome{kind: reprotectSuspended}
		case errors.Is(err, errReprotectSuperseded), errors.Is(err, scanner.ErrBundleSuperseded):
			return reprotectOutcome{kind: reprotectAborted}
		case errors.Is(err, errReprotectSettleTimeout), errors.Is(err, errReprotectNoVerdict):
			// Not retried: the job did run (or ran too long), so a second one
			// would only duplicate it. The sweep stays incomplete.
			s.logger.Debug("bundle re-protection scan did not settle", zap.String("server", name), zap.Error(err))
			return reprotectOutcome{kind: reprotectFailed}
		case errors.Is(err, scanner.ErrNoCachedContracts), errors.Is(err, scanner.ErrServerQuarantined):
			return reprotectOutcome{kind: reprotectSkipped}
		case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded), ctx.Err() != nil:
			return reprotectOutcome{kind: reprotectAborted}
		case errors.Is(err, scanner.ErrScanInProgress):
			busy++
			if busy > maxRescanBusyRetries {
				return reprotectOutcome{kind: reprotectFailed}
			}
			if !sleepContext(ctx, s.bundleReprotect.busyDelay()) {
				return reprotectOutcome{kind: reprotectAborted}
			}
		default:
			attempts++
			s.logger.Debug("bundle re-protection scan did not start", zap.String("server", name), zap.Int("attempt", attempts), zap.Error(err))
			if attempts >= reprotectMaxAttempts {
				return reprotectOutcome{kind: reprotectFailed}
			}
		}
	}
}

// startReprotectScan starts one cached scan under infoScanRunMu and waits for
// THAT job to settle, returning its terminal summary. The job runs under a
// context derived from the sweep's, so a stopping sweep ends it, and it is
// always joined before this returns: no scan worker outlives the sweep that
// started it (Shutdown joins the sweep, hence the worker, before the store
// closes). A job that does not settle in time, or settles without a terminal
// verdict, is an error - never a success.
func (s *Server) startReprotectScan(ctx context.Context, scanSvc securityScannerService, name, digest string, superseded func() bool) (*scanner.ScanSummary, error) {
	s.infoScanRunMu.Lock()
	defer s.infoScanRunMu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// The sweep may have queued behind another scan while a newer bundle
	// activated: the cached contracts are scanned against the bundle serving
	// NOW, so a job labelled with this sweep's digest would be mislabelled.
	if superseded() {
		return nil, errReprotectSuperseded
	}
	// The kill switch is read live at every decision point, and this is the
	// last one: the sweep may have queued behind another scan for minutes.
	if !s.informationalScansEnabled() {
		return nil, errReprotectSuspended
	}
	// The sweep listed its servers up front and may have waited minutes for
	// this lock, so quarantine is judged here, at the moment the scan starts:
	// a server quarantined meanwhile never gets a cached scan job (B17).
	if sc := s.findServerConfig(name); sc == nil || sc.Quarantined {
		return nil, scanner.ErrServerQuarantined
	}
	scanCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	job, err := scanSvc.StartScanFromCachedContracts(scanCtx, name, digest)
	if err != nil {
		return nil, err
	}
	// Remember the job the moment it is registered, whatever happens to it
	// next: a failed, timed-out or verdict-less job must not be repeated by a
	// resume of the same digest.
	s.reprotectRememberScan(digest, name, reprotectOutcome{kind: reprotectFailed, accepted: true, jobID: job.ID})

	var timeoutC <-chan time.Time
	if timeout := s.infoScanSettleTimeout; timeout > 0 {
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		timeoutC = timer.C
	}
	if done := job.Done(); done != nil {
		select {
		case <-done:
		case <-ctx.Done():
			cancel()
			<-done
			return nil, ctx.Err()
		case <-timeoutC:
			cancel()
			<-done
			return nil, errReprotectSettleTimeout
		}
	} else if err := s.pollReprotectSettle(ctx, scanSvc, name, timeoutC); err != nil {
		// A scan service that hands back no completion handle can only be
		// polled; it is not joinable, which the real service always is.
		return nil, err
	}
	summary := s.reprotectJobSummary(ctx, scanSvc, name, job.ID)
	if summary == nil || !isTerminalScanStatus(summary.Status) {
		return nil, errReprotectNoVerdict
	}
	return summary, nil
}

// scanJobSummarizer is the scan service's by-job verdict read. The real service
// implements it; a stand-in that does not falls back to the server's latest
// summary.
type scanJobSummarizer interface {
	GetScanJobSummary(ctx context.Context, serverName, jobID string) *scanner.ScanSummary
}

// reprotectJobSummary is the settled verdict of the cached scan job the sweep
// started, read by that job's ID. The server-wide latest summary is not the
// job's: a manual scan does not take infoScanRunMu, so by now it may read
// "scanning", or carry the verdict of a newer scan of the same server.
func (s *Server) reprotectJobSummary(ctx context.Context, scanSvc securityScannerService, name, jobID string) *scanner.ScanSummary {
	if js, ok := scanSvc.(scanJobSummarizer); ok {
		return js.GetScanJobSummary(ctx, name, jobID)
	}
	return scanSvc.GetScanSummary(ctx, name)
}

// pollReprotectSettle waits until the server's scan summary is terminal, the
// context ends or the timeout fires.
func (s *Server) pollReprotectSettle(ctx context.Context, scanSvc securityScannerService, name string, timeoutC <-chan time.Time) error {
	ticker := time.NewTicker(informationalScanPollInterval)
	defer ticker.Stop()
	for {
		if summary := scanSvc.GetScanSummary(ctx, name); summary != nil && isTerminalScanStatus(summary.Status) {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timeoutC:
			return errReprotectSettleTimeout
		case <-ticker.C:
		}
	}
}

// reprotectAcceptedScan reports the outcome recorded for the cached scan job
// the scanner accepted for server under digest, if any.
func (s *Server) reprotectAcceptedScan(digest, server string) (reprotectOutcome, bool) {
	st := &s.bundleReprotect
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.doneDigest != digest {
		return reprotectOutcome{}, false
	}
	out, ok := st.done[server]
	return out, ok
}

// reprotectRecheckAccepted re-inspects, by its job ID, a job accepted earlier
// whose outcome was not a verdict. It registers nothing. A job that has since
// settled with a usable verdict is remembered as scanned; otherwise the
// failure stands.
func (s *Server) reprotectRecheckAccepted(ctx context.Context, scanSvc securityScannerService, digest, name string, prior reprotectOutcome) reprotectOutcome {
	summary := s.reprotectJobSummary(ctx, scanSvc, name, prior.jobID)
	if summary == nil || !isTerminalScanStatus(summary.Status) || summary.Status == "failed" {
		return prior
	}
	out := reprotectOutcome{kind: reprotectScanned, hit: summary.Status == "dangerous", accepted: true, jobID: prior.jobID}
	s.reprotectRememberScan(digest, name, out)
	return out
}

// reprotectRememberScan records server's accepted cached scan under digest. A
// sweep whose digest is no longer the one being tracked (a newer activation
// reset it) records nothing.
func (s *Server) reprotectRememberScan(digest, server string, out reprotectOutcome) {
	st := &s.bundleReprotect
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.doneDigest != digest {
		return
	}
	if st.done == nil {
		st.done = make(map[string]reprotectOutcome)
	}
	st.done[server] = out
}

func (s *Server) reprotectRefreshHeld(server string) error {
	if fn := s.bundleReprotect.refreshHeld; fn != nil {
		return fn(server)
	}
	return s.runtime.RefreshHeldScanEvidence(server)
}

func (s *Server) reprotectTitles(server string) error {
	if fn := s.bundleReprotect.reevaluateTitles; fn != nil {
		return fn(server)
	}
	return s.runtime.ReevaluateServerTitlesAt(server, 0)
}

func (s *Server) reprotectRecordHit() {
	if fn := s.bundleReprotect.recordHit; fn != nil {
		fn()
		return
	}
	telemetry.RecordTPABundleReprotectHitOn(s.runtime.TelemetryRegistry())
}

func (s *Server) publishReprotectStatus(status scanner.BundleReprotectStatus) {
	if fn := s.bundleReprotect.statusSink; fn != nil {
		fn(status)
		return
	}
	scanner.SetReprotectStatus(status)
}

// sleepContext waits d or until ctx ends; it reports whether the full wait
// elapsed.
func sleepContext(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// shortDigest is the first 12 characters of a digest, for logs.
func shortDigest(d string) string {
	if len(d) > 12 {
		return d[:12]
	}
	return d
}
