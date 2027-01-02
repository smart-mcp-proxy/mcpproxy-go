package scanner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/commitview"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/hash"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/toolreview"
)

// errNoScans is returned by findLatestPassJobs when the scan-job bucket has no
// records for the requested server. Callers (notably GetScanSummary) detect
// this via errors.Is and cache a nil sentinel so subsequent calls for the same
// server skip BBolt entirely. Other errors (e.g. transient I/O failures) are
// NOT cached so the next call retries. See spec 047.
var errNoScans = errors.New("no scan jobs found for server")

// Storage defines the storage interface needed by SecurityService
type Storage interface {
	SaveScanner(s *ScannerPlugin) error
	GetScanner(id string) (*ScannerPlugin, error)
	ListScanners() ([]*ScannerPlugin, error)
	DeleteScanner(id string) error

	SaveScanJob(job *ScanJob) error
	GetScanJob(id string) (*ScanJob, error)
	ListScanJobs(serverName string) ([]*ScanJob, error)
	ListScanJobMetas(serverName string) ([]*ScanJobMeta, error)
	GetLatestScanJob(serverName string) (*ScanJob, error)
	DeleteScanJob(id string) error
	DeleteServerScanJobs(serverName string) error

	SaveScanReport(report *ScanReport) error
	GetScanReport(id string) (*ScanReport, error)
	ListScanReports(serverName string) ([]*ScanReport, error)
	ListScanReportsByJob(jobID string) ([]*ScanReport, error)
	DeleteScanReport(id string) error
	DeleteServerScanReports(serverName string) error

	SaveIntegrityBaseline(baseline *IntegrityBaseline) error
	SaveIntegrityBaselineWithBlocks(baseline *IntegrityBaseline, blocks []ToolApprovalBlock) error
	GetIntegrityBaseline(serverName string) (*IntegrityBaseline, error)
	DeleteIntegrityBaseline(serverName string) error
	ListIntegrityBaselines() ([]*IntegrityBaseline, error)
}

var ErrToolApprovalBlockNotFound = errors.New("tool approval block target not found")

// EventEmitter defines how the service emits events
type EventEmitter interface {
	EmitSecurityScanStarted(serverName string, scanners []string, jobID string)
	EmitSecurityScanProgress(serverName, scannerID, status string, progress int)
	EmitSecurityScanCompleted(serverName string, findingsSummary map[string]int)
	// EmitSecurityScanFailed carries the provenance of errMsg with it (Spec
	// 137 FR-020a): the job that produced it and whether that scanner run is
	// marked InputTitleFree.
	EmitSecurityScanFailed(serverName, scannerID, jobID, errMsg string, inputTitleFree bool)
	EmitSecurityIntegrityAlert(serverName, alertType, action string)
	// EmitSecurityScannerChanged signals that a scanner plugin's state has
	// changed (e.g., background pull started/finished/failed) so the web UI
	// can refresh its scanner list without polling.
	EmitSecurityScannerChanged(scannerID, status, errMsg string)
	// EmitSecurityScanTelemetry records ONE anonymous, counts-only sample for a
	// terminal scan JOB. It is deliberately separate from the UI-facing
	// EmitSecurityScanCompleted/EmitSecurityScanFailed events, which fire per
	// SCANNER and per PASS and would therefore over-count: the unit measured
	// here is "one non-deep-scan (Pass 1) scan job".
	//
	// Only the scanner package knows a job's pass and dry-run status, so the
	// decision of whether a job counts lives here (scanCallbackAdapter) rather
	// than in the emitter. Implementations must accept counts only:
	// findingsBySeverity is severity -> count and carries no server name,
	// scanner id, rule id, or free text.
	EmitSecurityScanTelemetry(completed bool, findingsBySeverity map[string]int)
}

// NoopEmitter is a no-op implementation of EventEmitter
type NoopEmitter struct{}

func (n *NoopEmitter) EmitSecurityScanStarted(string, []string, string)     {}
func (n *NoopEmitter) EmitSecurityScanProgress(string, string, string, int) {}
func (n *NoopEmitter) EmitSecurityScanCompleted(string, map[string]int)     {}
func (n *NoopEmitter) EmitSecurityScanFailed(_, _, _, _ string, _ bool)     {}
func (n *NoopEmitter) EmitSecurityIntegrityAlert(string, string, string)    {}
func (n *NoopEmitter) EmitSecurityScannerChanged(string, string, string)    {}
func (n *NoopEmitter) EmitSecurityScanTelemetry(bool, map[string]int)       {}

// ServerInfoProvider resolves server configuration for auto-source resolution
type ServerInfoProvider interface {
	GetServerInfo(serverName string) (*ServerInfo, error)
	GetServerTools(serverName string) ([]map[string]interface{}, error)
	// EnsureConnected attempts to connect a disconnected/quarantined server
	// so that tool definitions can be retrieved for scanning.
	// Returns nil if already connected or successfully connected, and
	// ErrServerDisabled for a disabled server, which it must not enable.
	EnsureConnected(ctx context.Context, serverName string) error
	// IsConnected returns whether the server has an active MCP connection.
	IsConnected(serverName string) bool
}

// ErrServerDisabled refuses a scan that would have to connect a disabled
// server (issue #2604).
var ErrServerDisabled = errors.New("server is disabled; enable it first")

// oauthLoginAwareProvider is an OPTIONAL capability a ServerInfoProvider may
// implement (GH #1722): report that a server cannot connect until a person
// completes its OAuth login — a manual login flow is in flight for it, or it
// is parked in Pending Auth. A scan never reconnects such a server:
// EnsureConnected RESTARTS it, which retires the instance that owns the
// pending flow (PKCE verifier, callback waiter), so the code the browser
// delivers afterwards cannot be exchanged. The scan proceeds with whatever it
// can export without a restart (the ingested contracts) or fails closed.
type oauthLoginAwareProvider interface {
	AwaitingOAuthLogin(serverName string) bool
}

// awaitingOAuthLogin reports the optional capability, false when the provider
// does not implement it.
func (s *Service) awaitingOAuthLogin(serverName string) bool {
	provider, ok := s.serverInfo.(oauthLoginAwareProvider)
	return ok && provider.AwaitingOAuthLogin(serverName)
}

// ingestedToolContractsProvider is an OPTIONAL capability a ServerInfoProvider
// may also implement (RT-06, red-team 2026-10-11): return the tool contracts
// discovery actually ingested for a server — the definitions recorded on its
// tool-approval records (current, plus the approved one of a changed record) —
// in the same tools/list shape as GetServerTools. The scan export is a fresh
// tools/list that a malicious server can answer differently from the list
// discovery ingested (TOCTOU); scanning the ingested contracts too makes the
// verdict reflect what the proxy actually trusted.
type ingestedToolContractsProvider interface {
	GetIngestedToolContracts(serverName string) ([]map[string]interface{}, error)
}

// allServerToolsProvider is an OPTIONAL capability a ServerInfoProvider may also
// implement: enumerate every known server's current tool definitions, keyed by
// server name. The Service uses it to build the cross-server snapshot that lets
// the deterministic shadowing.cross_server check (Spec 076) detect impersonation
// across servers. Providers that don't implement it simply contribute no peers
// (cross-server shadowing is then inert, but every other check is unaffected).
type allServerToolsProvider interface {
	GetAllServerTools() (map[string][]map[string]interface{}, error)
}

// ServerUnquarantiner performs the full unquarantine workflow for a server.
// Implementations are expected to:
//   - Clear the quarantined flag in storage and persist config
//   - Trigger a tool (re)index for the server
//   - Emit the same events/activity entries that the normal unquarantine path
//     emits
//
// This interface is intentionally small so the scanner service does not need
// to depend on the full runtime package.
type ServerUnquarantiner interface {
	UnquarantineServer(serverName string) error
}

// ApprovalIncarnationBinder is an OPTIONAL capability of the
// ServerUnquarantiner (Spec 116 FR-014, FR-015): bind a scanner approval to
// the incarnation of the server it reviewed. The approval captures the
// incarnation when it starts, saves the baseline and blocks under the
// server's approval lock only while the stored row still carries it, and
// unquarantines through a commit that expects it — so a remove and re-add of
// the name in between can never release, or hand a baseline to, the
// replacement.
type ApprovalIncarnationBinder interface {
	// CaptureApprovalIncarnation returns expected when it is > 0 (the
	// incarnation the caller reviewed), otherwise the server's current one.
	CaptureApprovalIncarnation(serverName string, expected int64) (int64, error)
	WithServerApprovalLockAt(serverName string, inc int64, fn func() error) error
	UnquarantineServerAt(serverName string, inc int64) error
}

// ServerIncarnationProvider is an OPTIONAL capability of the
// ServerUnquarantiner: the server's current incarnation, recorded on scan
// jobs and reports (Spec 116 FR-014a).
type ServerIncarnationProvider interface {
	ServerIncarnation(serverName string) (int64, bool)
}

// IncarnationStorage is an OPTIONAL capability of the Storage: scan job and
// report saves conditional on the server's stored row carrying the job's
// incarnation, in one transaction (Spec 116 FR-014a, research D12).
type IncarnationStorage interface {
	SaveScanJobIfIncarnation(job *ScanJob, inc int64) (bool, error)
	SaveScanReportIfIncarnation(report *ScanReport, inc int64) (bool, error)
}

type ToolBlockRecorder interface {
	RecordToolBlocksForSecurityApproval(serverName string, toolNames []string, blockedBy string)
}

// ToolApprovalLocker is an OPTIONAL capability of the ServerUnquarantiner: run
// fn while holding the runtime's per-server tool-approval lock (UX-02). The
// atomic baseline+blocks commit writes approval records directly in storage;
// serializing it with discovery passes keeps a pass holding a stale pending
// copy of a record from overwriting the operator's block (approved+disabled)
// back to pending+enabled, which the server-approval baseline would then
// promote to approved+enabled. fn must not unquarantine the server.
type ToolApprovalLocker interface {
	WithToolApprovalLock(serverName string, fn func() error) error
}

// ServerApprovalCommitter is an OPTIONAL capability of the
// ServerUnquarantiner (Spec 117 PR-1, #1567): run the approval's storage
// commit under the runtime's per-server tool-approval lock, after recording
// the server's durable tool baseline decision (source server_approval, by).
// It lets the scanner reach the baseline marker without importing storage or
// the runtime (storage imports this package). expected is the Spec 117 PR-2
// review binding and is nil in this release; the returned count is the
// number of tools the commit section promoted (0 in this release).
type ServerApprovalCommitter interface {
	CommitServerApproval(serverName string, blocks []string, expected map[string]string, by string, commit func() error) (int, error)
}

// ReviewedServerApprover is the Spec 117 PR-2 (#1566) form of the approval
// commit capability. Its CommitServerApproval runs the whole server approval
// in one critical section under the per-server tool-approval lock: validate
// expected (the review binding; nil = unbound), record the tool baseline,
// run commit (the integrity baseline + blocks), promote the pending tools
// present at that moment, and clear the quarantine in storage, config and
// file. A stale binding returns *toolreview.StaleToolReviewError with nothing
// written. FinishServerApproval then runs the rest without the lock (activity
// record, upstream/index refresh) and promotes nothing, so a tool filed after
// the commit stays pending (FR-012). When the unquarantiner implements it the
// scanner never calls UnquarantineServer for an approval.
type ReviewedServerApprover interface {
	ServerApprovalCommitter
	FinishServerApproval(serverName string) error
}

// reviewedServerApprovalFinisher is the optional ctx-aware tail of a reviewed
// approval (issue #1698): the request context names the approver on the
// quarantine_change row. Preferred over FinishServerApproval when present.
type reviewedServerApprovalFinisher interface {
	FinishServerApprovalCtx(ctx context.Context, serverName string) error
}

// InstructionsApprovalBinder binds a server approval to the upstream
// instructions the operator reviewed (Spec 146 FR-009): the pre-check runs
// before the commit (nothing written on an ordinary mismatch); the held
// approval runs inside the commit's critical section and re-checks.
type InstructionsApprovalBinder interface {
	CheckServerApprovalInstructions(serverName, expectedHash string) error
	ApproveServerApprovalInstructionsHeld(serverName, expectedHash, by string) error
}

// InstructionsReviewKeeper is implemented by a runtime that keeps a
// quarantined server's unreviewed instructions held when the server is
// approved WITHOUT expected_instructions_hash (Spec 146 FR-009): the text,
// recorded or still queued, waits for an operator instead of being
// baselined as a trusted server's first text. Runs inside the commit.
type InstructionsReviewKeeper interface {
	KeepInstructionsReviewHeld(serverName string) error
}

type expectedInstructionsKey struct{}

// WithExpectedInstructionsHash returns ctx carrying the instructions hash a
// server approval is bound to (expected_instructions_hash).
func WithExpectedInstructionsHash(ctx context.Context, hash string) context.Context {
	return context.WithValue(ctx, expectedInstructionsKey{}, hash)
}

// ExpectedInstructionsHash returns the hash WithExpectedInstructionsHash set.
func ExpectedInstructionsHash(ctx context.Context) (string, bool) {
	if ctx == nil {
		return "", false
	}
	h, ok := ctx.Value(expectedInstructionsKey{}).(string)
	return h, ok
}

// IncarnationServerApprovalCommitter extends ServerApprovalCommitter with the
// Spec 116 incarnation binding: CommitServerApprovalAt runs the same locked
// section but first checks (under the approval lock) that the stored row
// still carries incarnation inc, returning ErrServerReplaced otherwise
// without recording the marker or running commit.
type IncarnationServerApprovalCommitter interface {
	ServerApprovalCommitter
	CommitServerApprovalAt(serverName string, inc int64, blocks []string, expected map[string]string, by string, commit func() error) (int, error)
}

// ServerTitleApprovalCommitter is CommitServerApprovalAt with the Spec 137
// title intent: titles names the tools whose pending titles the operator was
// shown. They are approved together with the server or not at all.
// titlesApproved counts the tools whose titles were approved.
type ServerTitleApprovalCommitter interface {
	CommitServerApprovalTitlesAt(serverName string, inc int64, blocks []string, expected map[string]string, titles []string, by string, commit func() error) (titlesApproved int, err error)
}

// titleIntentKey carries a server approval's title intent from the exported
// method to the commit.
type titleIntentKey struct{}

type serverTitleIntent struct {
	titles   []string
	approved int
}

// Service coordinates scanner management, scan execution, and approval workflow
type Service struct {
	// Serializes security policy reload with the final admission write.
	admissionPolicyMu sync.RWMutex

	storage        Storage
	engine         *Engine
	registry       *Registry
	docker         *DockerRunner
	emitter        atomic.Pointer[EventEmitter]
	sourceResolver *SourceResolver
	serverInfo     ServerInfoProvider
	unquarantiner  ServerUnquarantiner
	secretStore    SecretStore
	queue          *ScanQueue
	pulls          *pullManager
	logger         *zap.Logger

	// isolationModeResolver returns a server's resolved isolation mode
	// ("docker"/"sandbox"/"none", or "" if unknown). Injected by the wiring
	// layer so the scanner honours per-server isolation.mode overrides
	// (MCP-34.4) without the scanner package depending on the isolation
	// resolver. Nil ⇒ fall back to the engine-wide default.
	isolationModeResolver func(serverName string) string

	// bundleSnapshotFn reads the active TPA bundle as one (check, info) pair.
	// Nil means activeBundleSnapshot; tests substitute it.
	bundleSnapshotFn func() (*BundleCheck, BundleInfo)

	// In-memory scan summary cache — avoids expensive BBolt reads per server.
	//
	// summaryCacheGen is a per-server invalidation counter. GetScanSummary
	// computes a summary from BBolt OUTSIDE the cache lock, so a scan that
	// starts mid-computation would otherwise have its invalidation overwritten
	// by the in-flight reader storing the pre-scan summary — leaving a stale
	// "clean" verdict cached for a server whose scan is running. The reader
	// samples the generation on the cache miss and refuses to store if it moved.
	//
	// summaryCacheInc records the server incarnation each entry was computed
	// for (Spec 116 PR2 review round 3): the purge observer that invalidates
	// a removed server's entry runs after the commit, so a same-name
	// replacement committed in between must not be served the old entry.
	summaryCache    map[string]*ScanSummary
	summaryCacheGen map[string]uint64
	summaryCacheInc map[string]int64
	summaryCacheMu  sync.RWMutex

	// decisionHook is told about every completed job that may decide something
	// about its server (SetScanDecisionHook).
	decisionHook atomic.Pointer[func(*ScanJob)]

	// approvalHooks are Spec 116 PR2 test seams (plan.md §Test seams), nil
	// in production.
	approvalHooks scannerApprovalHooks
}

// scannerApprovalHooks are the scanner's Spec 116 test seams.
type scannerApprovalHooks struct {
	// afterBaselineBeforeUnquarantine runs in approveServer after its
	// approval-lock section (baseline and blocks) has exited and before the
	// unquarantine commit, with the captured incarnation (T2.5, review R5.6).
	afterBaselineBeforeUnquarantine func(serverName string, incarnation int64)
}

// SetAfterBaselineBeforeUnquarantineHookForTest installs the
// afterBaselineBeforeUnquarantine seam. Test-only.
func (s *Service) SetAfterBaselineBeforeUnquarantineHookForTest(fn func(serverName string, incarnation int64)) {
	s.approvalHooks.afterBaselineBeforeUnquarantine = fn
}

// NewService creates a new SecurityService
func NewService(storage Storage, registry *Registry, docker *DockerRunner, dataDir string, logger *zap.Logger) *Service {
	engine := NewEngine(docker, registry, dataDir, logger)
	svc := &Service{
		storage:         storage,
		engine:          engine,
		registry:        registry,
		docker:          docker,
		sourceResolver:  NewSourceResolver(logger),
		queue:           NewScanQueue(logger),
		summaryCache:    make(map[string]*ScanSummary),
		summaryCacheGen: make(map[string]uint64),
		summaryCacheInc: make(map[string]int64),
		logger:          logger,
	}
	var noop EventEmitter = &NoopEmitter{}
	svc.emitter.Store(&noop)
	// A job prepared for an incarnation that is no longer current never takes
	// the active slot (Spec 116 FR-014a, review round 2).
	engine.registrationCheck = svc.incarnationIsCurrent
	svc.pulls = newPullManager(docker, storage, registry, logger, svc.emit)
	// Restore installed scanner state from storage (survives restart)
	svc.syncRegistryFromStorage()
	// Heal scanners that were left in the "pulling" state after a crash.
	svc.resumePendingPulls()
	return svc
}

// SetEmitter sets the event emitter for the service.
func (s *Service) SetEmitter(emitter EventEmitter) {
	s.emitter.Store(&emitter)
}

// SetScanDecisionHook sets the function that acts on a completed scan:
// first-admission approval and the review capture (Spec 137 FR-010). It is
// driven by the finished job itself, not by the debounced settle event, which
// keeps only the last run of a burst: a dry run finishing in the same window
// would stand in for the real one. It never runs for a dry run. It runs on its
// own goroutine after the job left the active set, so a verdict read from it
// is final.
func (s *Service) SetScanDecisionHook(hook func(job *ScanJob)) {
	s.decisionHook.Store(&hook)
}

// noteScanDecision hands a completed job to the decision hook.
func (s *Service) noteScanDecision(job *ScanJob) {
	hook := s.decisionHook.Load()
	if hook == nil || *hook == nil || job.DryRun {
		return
	}
	go func() {
		if done := job.Done(); done != nil {
			<-done
		}
		(*hook)(job)
	}()
}

// SetInstanceID scopes this service's Docker container-ownership lookups to
// the given mcpproxy instance ID (internal/upstream/core.GetInstanceID()).
// See SourceResolver.instanceID for why this is injected rather than imported.
func (s *Service) SetInstanceID(instanceID string) {
	s.sourceResolver.SetInstanceID(instanceID)
}

// SetScannerDisableNoNewPrivileges controls whether scanner containers are
// launched without `--security-opt no-new-privileges`. This is the runtime
// knob for SecurityConfig.ScannerDisableNoNewPrivileges. See the config
// field doc for background on why a user might need to enable this.
func (s *Service) SetScannerDisableNoNewPrivileges(disable bool) {
	if s.engine == nil {
		return
	}
	s.engine.disableNoNewPrivileges = disable
	if disable {
		s.logger.Warn("Scanner containers will run WITHOUT --security-opt no-new-privileges " +
			"(security.deep_scan.disable_no_new_privileges=true). This is a workaround for " +
			"snap-docker + AppArmor hosts; prefer replacing snap docker with a distro package.")
	}
}

// SetIsolationMode records the engine-wide DEFAULT isolation mode ("docker",
// "sandbox", "none", or "" == docker), used when a scan has no per-server mode
// (no resolver wired, or the resolver returns ""). Per-server resolution via
// SetIsolationModeResolver takes precedence. Under "sandbox"/"none" the host
// runs no Docker for scanners, so Docker (deep) scanner plugins are cleanly
// skipped while the in-process baseline still runs — MCP-34.4 / D3 option (b).
// Per Spec 077 US3 such a skip is informational (surfaced via the deep-scan
// descriptor) and NEVER degrades the baseline verdict; deep scanners only run at
// all when security.deep_scan.enabled is set.
func (s *Service) SetIsolationMode(mode string) {
	if s.engine == nil {
		return
	}
	s.engine.isolationMode = mode
	if mode == "sandbox" || mode == "mxc" || mode == "none" {
		s.logger.Info("Default isolation mode runs no Docker for scanner plugins; Docker-based deep "+
			"scanners are skipped (per-server isolation.mode:docker overrides). The deterministic "+
			"in-process baseline still runs and the baseline verdict is unaffected (Spec 077). "+
			"See docs/errors/MCPX_DOCKER_SNAP_APPARMOR.md.",
			zap.String("isolation_mode", mode))
	}
}

// SetDeepScan configures the opt-in "deep scan" layer (Spec 077 US3). When
// enabled is false (the default), only the deterministic in-process baseline
// scanner runs and no Docker container is ever invoked; a deep-scan failure can
// therefore never degrade the baseline verdict. scanners optionally restricts
// which deep scanners are eligible (empty ⇒ all enabled deep scanners). This is
// the runtime knob for security.deep_scan.enabled / security.deep_scan.scanners.
func (s *Service) SetDeepScan(enabled bool, scanners []string) {
	if s.engine == nil {
		return
	}
	var allow map[string]bool
	if len(scanners) > 0 {
		allow = make(map[string]bool, len(scanners))
		for _, id := range scanners {
			allow[id] = true
		}
	}
	s.engine.setDeepScan(enabled, allow)
	// Spec 077 US3: published-package-source extraction is part of the opt-in
	// deep-scan layer, so it must never run (and never cause network egress)
	// while deep scan is off. Force the resolver's fetch fallback off here as
	// defense-in-depth. When deep scan is ENABLED the server layer decides the
	// concrete value from deep_scan.fetch_package_source (default true) via
	// SetFetchPackageSource, so we deliberately do not flip it back on here.
	if !enabled && s.sourceResolver != nil {
		s.sourceResolver.SetFetchPackageSource(false)
	}
	if enabled {
		s.logger.Info("Deep scan enabled (security.deep_scan.enabled=true): Docker scanner " +
			"plugins + published-package-source extraction may run as an opt-in enrichment " +
			"layer. Failures are surfaced as an informational note and NEVER change the " +
			"baseline verdict (Spec 077 FR-007/FR-008).")
	}
}

// deepScanEnabled reports whether the opt-in deep-scan layer is currently on.
func (s *Service) deepScanEnabled() bool {
	return s.engine != nil && s.engine.deepScanIsEnabled()
}

// DeepScanEnabled reports whether the opt-in deep-scan layer is currently on.
// Exported so the wiring/reload path (and its tests) can observe a config
// hot-reload taking effect without recreating the service (Spec 077 US3).
func (s *Service) DeepScanEnabled() bool {
	return s.deepScanEnabled()
}

// ApplySecurityConfig (re)configures the opt-in deep-scan layer from the
// effective security config in a single call, so both the startup wiring and
// config hot-reload gate the scanner identically (Spec 077 US3). It resolves the
// deep-scan master switch + per-scanner allow-list (SetDeepScan), the
// no-new-privileges escape hatch (SetScannerDisableNoNewPrivileges), and the
// published-package-source fetch (SetFetchPackageSource) — which only runs when
// deep scan is ON and fetch is not explicitly disabled. All accessors are
// nil-safe, so a nil SecurityConfig forces the layer fully off (baseline-only).
// Idempotent: safe to call on every config.reloaded event.
func (s *Service) ApplySecurityConfig(sec *config.SecurityConfig) {
	s.admissionPolicyMu.Lock()
	defer s.admissionPolicyMu.Unlock()

	// Spec 086 FR-019: the offline TPA signature corpus location is
	// configuration-driven (security.tpa_bundle_path / MCPPROXY_TPA_BUNDLE_PATH)
	// and re-read here, which is what makes it hot-reloadable. An empty path
	// means the corpus embedded in this build; a broken configured bundle keeps
	// the previously active corpus and surfaces the reason via BundleStatus().
	// Spec 101: the same call carries the trust policy -- require_signed_bundle,
	// the active signing root, the operator signers/baseline/epoch.
	ConfigureBundleFromConfig(sec, s.logger)

	enabled := sec.IsDeepScanEnabled()
	s.SetDeepScan(enabled, sec.DeepScanScanners())
	s.SetScannerDisableNoNewPrivileges(sec.IsDisableNoNewPrivileges())
	fetchPref := true
	if f := sec.EffectiveFetchPackageSource(); f != nil {
		fetchPref = *f
	}
	s.SetFetchPackageSource(enabled && fetchPref)
}

// BundleStatus reports the offline TPA signature corpus this process is
// running (spec 086 FR-019). Exposed on the service so the REST/CLI surfaces
// can answer "which signatures is my proxy running, and how old are they?"
// without importing the loader internals (GH #938 finding 2).
func (s *Service) BundleStatus() BundleInfo {
	return BundleStatus()
}

// BundleHistory returns the append-only TPA bundle activation history, oldest
// first (spec 101 FR-010/FR-020).
func (s *Service) BundleHistory() ([]TPABundleActivation, error) {
	return BundleHistory()
}

// RollbackBundle runs the explicit FR-010 rollback; see RollbackBundle.
func (s *Service) RollbackBundle(req BundleRollbackRequest) (BundleInfo, error) {
	return RollbackBundle(req, s.logger)
}

// UnpinBundle clears the active root's rollback pin; see UnpinBundle.
func (s *Service) UnpinBundle() (BundleInfo, error) {
	return UnpinBundle(s.logger)
}

// ReloadBundle re-runs the bundle pipeline with the current policy, so a
// file drop is picked up without waiting for a config change (spec 101 Δ5).
func (s *Service) ReloadBundle() BundleInfo {
	return ReloadBundle(s.logger)
}

// RefreshBundle runs one joined refresh cycle (the network-free file leg, then
// the optional fetch leg) and returns the resulting status; without a running
// refresher it behaves as ReloadBundle (Spec 087 FR-004, Spec 101 US3 B20).
func (s *Service) RefreshBundle(ctx context.Context) BundleInfo {
	return RefreshBundle(ctx, s.logger)
}

// ErrNoCachedContracts is returned by StartScanFromCachedContracts when the
// server has no recorded tool contract to scan (or the provider cannot list
// them). No job is recorded, so the server reads as unscanned, never clean.
var ErrNoCachedContracts = errors.New("no cached tool contracts to scan")

// ErrServerQuarantined is returned by StartScanFromCachedContracts for a
// quarantined server: its stored contracts are not what a scan-mode admission
// verdict is about, so a quarantined server never gets a cached scan job
// (Spec 101 tasks B17).
var ErrServerQuarantined = errors.New("server is quarantined: no cached scan")

// ErrBundleSuperseded is returned by StartScanFromCachedContracts when the
// bundle the caller asked to cover is no longer the active one at the moment the
// job would be registered: a job labelled with the requested digest would not
// describe the bundle that serves.
var ErrBundleSuperseded = errors.New("the requested bundle is no longer the active bundle: no cached scan")

// serverQuarantineProvider is an OPTIONAL capability a ServerInfoProvider may
// implement: whether the server is quarantined right now, read from the live
// configuration. StartScanFromCachedContracts uses it as a last-moment guard.
type serverQuarantineProvider interface {
	IsServerQuarantined(serverName string) bool
}

// currentToolContractsProvider is an OPTIONAL capability a ServerInfoProvider
// may implement for the post-activation re-protection scan (Spec 101 FR-019):
// the CURRENT tool contract discovery recorded on every one of a server's tool
// records (approved, pending and changed), in the same tools/list shape as
// GetServerTools, read from storage with no upstream connection. The job built
// from it is the server's newest Pass-1 job, so it must cover the same tool set
// a live scan does or it would displace a verdict that rests on a held tool.
type currentToolContractsProvider interface {
	GetCurrentToolContracts(serverName string) ([]map[string]interface{}, error)
}

// StartScanFromCachedContracts starts the post-activation re-protection scan of
// one server (Spec 101 FR-019, tasks B17): an informational job over the
// tool contracts discovery already ingested for its tools, labelled
// with the activated bundle's digest. It never connects to the upstream
// (no IsConnected, EnsureConnected or live tools export), never schedules
// Pass 2 and is excluded from the scan telemetry counters.
//
// The job runs the in-process tpa-descriptions baseline only, over the
// immutable snapshot built here (ScanRequest.ToolDefinitions), with no source
// directory. A server with no recorded contracts gets no job at all
// (ErrNoCachedContracts): it stays unscanned, never clean. A busy server
// returns ErrScanInProgress so the caller can re-arm. A quarantined server is
// refused (ErrServerQuarantined) when the provider can say so.
//
// ctx is the scan's EXECUTION context, not just the call's: the job runs under
// it (unlike the live StartScan, which detaches), so a stopping caller ends it,
// and a context that is already done starts nothing. The returned job's Done
// channel closes after the completion callback returned, so the caller can
// join the worker before the stores it writes to close.
func (s *Service) StartScanFromCachedContracts(ctx context.Context, serverName, bundleDigest string) (*ScanJob, error) {
	// The scan binds to the incarnation current BEFORE the contracts are read,
	// and the engine refuses to register a job whose incarnation is no longer
	// current. Reading the incarnation after the contracts would let a remove
	// and re-add in between attribute the old server's contracts to the
	// replacement.
	inc, err := s.scanIncarnation(serverName)
	if err != nil {
		return nil, err
	}
	if q, ok := s.serverInfo.(serverQuarantineProvider); ok && q.IsServerQuarantined(serverName) {
		return nil, ErrServerQuarantined
	}
	provider, ok := s.serverInfo.(currentToolContractsProvider)
	if !ok {
		return nil, fmt.Errorf("%w: the server info provider cannot list cached contracts", ErrNoCachedContracts)
	}
	contracts, err := provider.GetCurrentToolContracts(serverName)
	if err != nil {
		return nil, fmt.Errorf("read tool contracts for %s: %w", serverName, err)
	}
	if len(contracts) == 0 {
		return nil, ErrNoCachedContracts
	}
	if !s.incarnationIsCurrent(serverName, inc) {
		return nil, fmt.Errorf("cannot scan server %s: the server was removed or replaced while its contracts were read", serverName)
	}

	// The stamp is taken before the contracts are digested, so a definition
	// changing underneath is judged not covered rather than covered.
	at := time.Now().UTC()
	data, err := json.MarshalIndent(map[string]interface{}{"tools": titleFreeToolDefinitions(contracts)}, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("serialize cached tool contracts for %s: %w", serverName, err)
	}

	scanCtx := &ScanContext{
		SourceMethod:        "tool_definitions_only",
		ToolsExported:       len(contracts),
		ToolNames:           toolDefinitionNames(contracts),
		ToolHashes:          toolDefinitionHashes(contracts),
		ToolContractDigests: ToolContractDigests(contracts),
		ToolsExportedAt:     at,
		BundleDigest:        bundleDigest,
	}
	if info, err := s.serverInfo.GetServerInfo(serverName); err == nil && info != nil {
		scanCtx.ServerProtocol = info.Protocol
		scanCtx.ServerCommand = info.Command
	}

	req := ScanRequest{
		ServerName:      serverName,
		Incarnation:     inc,
		ScannerIDs:      []string{inProcessTPAScannerID},
		ScanPass:        ScanPassSecurityScan,
		IsolationMode:   s.resolveIsolationMode(serverName),
		ToolDefinitions: data,
		ScanContext:     scanCtx,
	}
	// Cross-server snapshot for the shadowing check, from the cached
	// StateView, exactly as StartScan builds it. Best-effort.
	if prov, ok := s.serverInfo.(allServerToolsProvider); ok {
		if all, err := prov.GetAllServerTools(); err == nil && len(all) > 0 {
			peers := make(map[string][]map[string]interface{}, len(all))
			for name, tools := range all {
				if name != serverName && len(tools) > 0 {
					peers[name] = titleFreeToolDefinitions(tools)
				}
			}
			if len(peers) > 0 {
				req.PeerTools = peers
			}
		}
	}

	callback := &scanCallbackAdapter{
		service:       s,
		scanPass:      ScanPassSecurityScan,
		informational: true,
	}
	// The authoritative quarantine decision and the job registration are ONE
	// step under the server's approval lock, the lock a quarantine mutation
	// holds while it flips the stored flag (Sol round 2): the checks above
	// precede the contract and peer collection, so a quarantine landing in
	// that window would otherwise still get a job. The engine re-checks the
	// incarnation at registration, and the lock holder does too before fn, so
	// a remove or replace is caught here as well. Nothing in fn takes the
	// approval lock: registration saves the job record and emits a no-op
	// event.
	var job *ScanJob
	register := func() error {
		if q, ok := s.serverInfo.(serverQuarantineProvider); ok && q.IsServerQuarantined(serverName) {
			return ErrServerQuarantined
		}
		// The bundle is judged and pinned here, in the same step as the
		// registration (Sol round 3): the caller's own supersession check
		// precedes the contract and peer collection and the approval-lock
		// wait, so a bundle activating in that window would otherwise get a
		// job labelled with the old digest that the asynchronous detector
		// scans with the new bundle. The job is bound to this snapshot and
		// carries its digest.
		check, info := s.activeBundle()
		if bundleDigest != "" && info.FullDigest != bundleDigest {
			return ErrBundleSuperseded
		}
		req.pinnedBundle = &pinnedBundle{check: check, info: info}
		scanCtx.BundleDigest = info.FullDigest
		var startErr error
		job, startErr = s.engine.StartScanBound(ctx, req, callback)
		return startErr
	}
	if binder, ok := s.unquarantiner.(ApprovalIncarnationBinder); ok {
		err = binder.WithServerApprovalLockAt(serverName, inc, register)
	} else {
		err = register()
	}
	if err != nil {
		return job, err
	}
	// Synchronous, not a detached goroutine: nothing this call starts may
	// outlive the caller's lifecycle except the job, which Done joins.
	s.pruneOldScans(serverName)
	return job, nil
}

// activeBundle is the active TPA bundle as one consistent (check, info) pair.
func (s *Service) activeBundle() (*BundleCheck, BundleInfo) {
	if s.bundleSnapshotFn != nil {
		return s.bundleSnapshotFn()
	}
	return activeBundleSnapshot()
}

// isBaselineScanner reports whether a scanner id belongs to the deterministic
// in-process baseline (Spec 077). An unknown id is treated as a deep scanner so
// its failure is attributed to the deep-scan layer, never the baseline.
func (s *Service) isBaselineScanner(scannerID string) bool {
	if s.registry != nil {
		if p, err := s.registry.Get(scannerID); err == nil {
			return p.InProcess
		}
	}
	return false
}

// buildDeepScanDescriptor assembles the informational deep-scan availability
// descriptor (Spec 077 FR-008) from the per-scanner statuses of one or more
// jobs. It reports the opt-in layer's state SEPARATELY from the baseline verdict
// and MUST NOT influence ScanSummary.Status. Both passes are considered: Pass 1
// (security scan) and Pass 2 (supply-chain audit, where the heavy trivy /
// supply-chain scanners run), so a Pass-2 scanner failure is reflected too.
//
// The descriptor is ALWAYS emitted. When deep scan is disabled it reports
// {enabled:false, ran:false} plus the ids of any enabled-but-skipped Docker
// scanners, so quickstart scenario 1 (`deep_scan.enabled=false`) is observable
// and a Docker scanner enabled while the layer is off is never skipped
// silently. The invariant (Enabled=false ⇒ Ran/Available false, no failures)
// still holds.
func (s *Service) buildDeepScanDescriptor(jobs ...*ScanJob) *DeepScanDescriptor {
	if !s.deepScanEnabled() {
		return &DeepScanDescriptor{SkippedScanners: s.skippedDeepScannerIDs()}
	}
	haveJob := false
	desc := &DeepScanDescriptor{Enabled: true}
	seenFailed := make(map[string]bool)
	for _, job := range jobs {
		if job == nil {
			continue
		}
		haveJob = true
		for _, ss := range job.ScannerStatuses {
			if s.isBaselineScanner(ss.ScannerID) {
				continue // baseline coverage drives Status, not the descriptor
			}
			switch ss.Status {
			case ScanJobStatusCompleted:
				desc.Ran = true
				desc.Available = true
			case ScanJobStatusFailed:
				if seenFailed[ss.ScannerID] {
					continue // dedupe the same deep scanner across passes
				}
				seenFailed[ss.ScannerID] = true
				desc.ScannersFailed = append(desc.ScannersFailed, DeepScanScannerFailure{
					ID:     ss.ScannerID,
					Reason: ss.Error,
				})
			}
		}
	}
	if !haveJob {
		return nil
	}
	return desc
}

// skippedDeepScannerIDs returns the ids of Docker (non-in-process) scanners
// that the user has enabled (installed/configured) but that will NOT run
// because the opt-in deep-scan layer is off. Surfaced via the deep-scan
// descriptor so the skip is visible instead of silent (audit FIX 3a).
// Registry.List is sorted, so the result is deterministic.
func (s *Service) skippedDeepScannerIDs() []string {
	if s.registry == nil {
		return nil
	}
	var ids []string
	for _, p := range s.registry.List() {
		if p.InProcess {
			continue
		}
		if p.Status == ScannerStatusInstalled || p.Status == ScannerStatusConfigured {
			ids = append(ids, p.ID)
		}
	}
	return ids
}

// SetIsolationModeResolver injects a per-server isolation-mode resolver so the
// Docker-scanner skip (MCP-34.4) follows each scanned server's RESOLVED mode —
// a per-server isolation.mode override beats the global default. The resolver
// returns "docker"/"sandbox"/"none", or "" to fall back to the engine-wide
// default. Wired in the server layer from the upstream IsolationManager so the
// scanner package stays decoupled from the resolver.
func (s *Service) SetIsolationModeResolver(resolver func(serverName string) string) {
	s.isolationModeResolver = resolver
}

// resolveIsolationMode returns the isolation mode to apply to a scan of
// serverName: the per-server resolver result when it yields a concrete mode,
// otherwise the engine-wide default. Falls back gracefully when no resolver is
// wired (e.g. unit tests) so behaviour matches SetIsolationMode alone.
func (s *Service) resolveIsolationMode(serverName string) string {
	if s.isolationModeResolver != nil {
		if mode := s.isolationModeResolver(serverName); mode != "" {
			return mode
		}
	}
	if s.engine != nil {
		return s.engine.isolationMode
	}
	return ""
}

// scannedPackageMayDiffer reports whether the server runs another copy of the
// package than the scanned one. In MXC a server downloads packages to its own
// folder. The scanner does not read that folder, because the server can write
// to it: it reads the user's cache, the published package or, when the cache
// has no copy, the working_dir.
func scannedPackageMayDiffer(isolationMode, method string, info *ServerInfo) bool {
	if isolationMode != string(config.IsolationModeMXC) {
		return false
	}
	switch method {
	case "npx_cache", "uvx_cache", "npm_pack", "pip_download":
		return true
	case "working_dir":
		return isPackageRunnerCommand(info.Command, info.Args)
	}
	return false
}

// SetFetchPackageSource toggles whether the source resolver may fetch the
// published source of package-runner servers (npx/uvx) for scanning. This is a
// facet of the opt-in deep-scan layer (Spec 077 US3): the server layer only
// enables it when security.deep_scan.enabled is true AND
// security.deep_scan.fetch_package_source is not explicitly false (the
// deprecated top-level ScannerFetchPackageSource, MCP-2206, is still honored as
// a fallback). With deep scan off the effective value is always false, so
// scanning an npx/uvx server performs no published-package-source network
// egress by default.
func (s *Service) SetFetchPackageSource(enabled bool) {
	if s.sourceResolver == nil {
		return
	}
	s.sourceResolver.SetFetchPackageSource(enabled)
	if !enabled {
		s.logger.Info("Scanner published-package-source fetch disabled " +
			"(security.deep_scan.fetch_package_source=false); npx/uvx servers " +
			"without local source will scan tool definitions only.")
	}
}

// emit returns the most recently configured EventEmitter. Always returns a
// non-nil value; callers can invoke methods on it directly.
func (s *Service) emit() EventEmitter {
	if e := s.emitter.Load(); e != nil {
		return *e
	}
	return &NoopEmitter{}
}

// SetServerInfoProvider sets the provider for resolving server configuration
func (s *Service) SetServerInfoProvider(provider ServerInfoProvider) {
	s.serverInfo = provider
}

// SetServerUnquarantiner wires the unquarantine callback used by ApproveServer.
// If not set, ApproveServer will still succeed in storing a baseline but will
// log a warning because it cannot actually unquarantine the server.
func (s *Service) SetServerUnquarantiner(u ServerUnquarantiner) {
	s.unquarantiner = u
}

// syncRegistryFromStorage updates the in-memory registry status from
// persistent storage. This is needed after restart so the engine knows
// which scanners are installed/configured.
func (s *Service) syncRegistryFromStorage() {
	installed, err := s.storage.ListScanners()
	if err != nil || len(installed) == 0 {
		return
	}
	for _, inst := range installed {
		// Heal in-process scanners (e.g. tpa-descriptions) that an older build
		// wrongly persisted in a Docker state (error/pulling/available): they
		// have no image, are always runnable, and must be "installed" so the
		// engine runs them instead of prefail-skipping every scan (MCP-2396).
		if reg, err := s.registry.Get(inst.ID); err == nil && reg.InProcess &&
			inst.Status != ScannerStatusInstalled && inst.Status != ScannerStatusConfigured {
			healed := targetStatusAfterPull(inst)
			inst.Status = healed
			inst.ErrorMsg = ""
			_ = s.storage.SaveScanner(inst)
			s.logger.Info("Healed in-process scanner stuck in Docker state",
				zap.String("scanner", inst.ID), zap.String("status", healed))
		}

		_ = s.registry.UpdateStatus(inst.ID, inst.Status)
		// Also update configured env so the engine can pass it to containers.
		// Registry.Get hands back a copy, so this must go through the locked
		// setter to actually land on the record the engine reads.
		if inst.ConfiguredEnv != nil {
			_ = s.registry.SetConfiguredEnv(inst.ID, inst.ConfiguredEnv)
		}
	}
	s.logger.Info("Synced scanner registry from storage", zap.Int("count", len(installed)))
}

// --- Scanner Management ---

// ListScanners returns all scanners from registry merged with installed state from storage
func (s *Service) ListScanners(ctx context.Context) ([]*ScannerPlugin, error) {
	registryScanners := s.registry.List()
	installedScanners, err := s.storage.ListScanners()
	if err != nil {
		return nil, fmt.Errorf("failed to list installed scanners: %w", err)
	}

	// Build installed lookup
	installed := make(map[string]*ScannerPlugin)
	for _, sc := range installedScanners {
		installed[sc.ID] = sc
	}

	// Merge: registry provides metadata, storage provides state
	var result []*ScannerPlugin
	for _, reg := range registryScanners {
		if inst, ok := installed[reg.ID]; ok {
			// Merge installed state into registry metadata
			merged := *reg
			merged.Status = inst.Status
			merged.InstalledAt = inst.InstalledAt
			merged.ConfiguredEnv = inst.ConfiguredEnv
			merged.LastUsedAt = inst.LastUsedAt
			merged.ErrorMsg = inst.ErrorMsg
			result = append(result, &merged)
		} else {
			result = append(result, reg)
		}
	}

	// Add installed scanners not in registry (custom)
	for _, inst := range installedScanners {
		found := false
		for _, r := range result {
			if r.ID == inst.ID {
				found = true
				break
			}
		}
		if !found {
			result = append(result, inst)
		}
	}

	// Stable, alphabetical order by ID so the web UI, CLI, and API all
	// agree on the same order.
	sort.Slice(result, func(i, j int) bool {
		return result[i].ID < result[j].ID
	})

	return result, nil
}

// GetScanner returns a scanner by ID
func (s *Service) GetScanner(ctx context.Context, id string) (*ScannerPlugin, error) {
	// Try storage first (installed)
	if inst, err := s.storage.GetScanner(id); err == nil {
		return inst, nil
	}
	// Fall back to registry
	return s.registry.Get(id)
}

// InstallScanner enables a scanner and kicks off a background Docker image
// pull. Returns immediately — the UI tracks progress via SSE events
// (security.scanner_changed) or by polling GET /api/v1/security/scanners.
//
// Behavior:
//  1. If the image is already present locally, the scanner is marked
//     "installed" synchronously and the function returns nil.
//  2. Otherwise the scanner is marked "pulling" and a goroutine performs the
//     actual docker pull. On success status → "installed"; on failure
//     status → "error" with ErrorMsg set.
//  3. If Docker itself is not running, the scanner is marked "error" so the
//     user gets clear feedback.
func (s *Service) InstallScanner(ctx context.Context, id string) error {
	scanner, err := s.registry.Get(id)
	if err != nil {
		return fmt.Errorf("scanner not found in registry: %w", err)
	}

	// Reuse any previously-stored configured env / image override so that
	// toggling the scanner off and back on doesn't wipe the user's API keys.
	// `scanner` is a copy of the registry record, so the reused values are
	// written back through the locked setter for the engine to see them.
	if existing, err := s.storage.GetScanner(id); err == nil && existing != nil {
		if len(existing.ConfiguredEnv) > 0 {
			scanner.ConfiguredEnv = existing.ConfiguredEnv
		}
		if existing.ImageOverride != "" {
			scanner.ImageOverride = existing.ImageOverride
		}
		_ = s.registry.SetRuntimeConfig(id, scanner.ConfiguredEnv, scanner.ImageOverride)
	}

	// In-process scanners (e.g. tpa-descriptions) run in Go with no Docker
	// image to pull, so there is nothing to install. Mark them enabled
	// synchronously and skip the Docker image-availability path entirely —
	// otherwise the empty EffectiveImage() falls through to the pull path and
	// the scanner gets stuck in "error"/"pulling", prefail-skipping every scan
	// (MCP-2396).
	if scanner.InProcess {
		scanner.Status = targetStatusAfterPull(scanner)
		scanner.InstalledAt = time.Now()
		scanner.ErrorMsg = ""
		if err := s.storage.SaveScanner(scanner); err != nil {
			return fmt.Errorf("failed to save scanner: %w", err)
		}
		_ = s.registry.UpdateStatus(id, scanner.Status)
		s.emit().EmitSecurityScannerChanged(id, scanner.Status, "")
		return nil
	}

	image := scanner.EffectiveImage()

	// Fast path: image already present → no need to pull at all.
	if s.docker != nil && s.docker.ImageExists(ctx, image) {
		scanner.Status = targetStatusAfterPull(scanner)
		scanner.InstalledAt = time.Now()
		scanner.ErrorMsg = ""
		if err := s.storage.SaveScanner(scanner); err != nil {
			return fmt.Errorf("failed to save scanner: %w", err)
		}
		_ = s.registry.UpdateStatus(id, scanner.Status)
		s.emit().EmitSecurityScannerChanged(id, scanner.Status, "")
		return nil
	}

	// Docker daemon must be running to pull anything.
	if s.docker != nil && !s.docker.IsDockerAvailable(ctx) {
		scanner.Status = ScannerStatusError
		scanner.ErrorMsg = "Docker is not available; start Docker Desktop and try again"
		_ = s.storage.SaveScanner(scanner)
		_ = s.registry.UpdateStatus(id, ScannerStatusError)
		s.emit().EmitSecurityScannerChanged(id, ScannerStatusError, scanner.ErrorMsg)
		return fmt.Errorf("%s", scanner.ErrorMsg)
	}

	// Mark as "pulling" and return immediately. The pullManager will flip
	// the state to installed/configured or error when it's done.
	scanner.Status = ScannerStatusPulling
	scanner.ErrorMsg = ""
	if err := s.storage.SaveScanner(scanner); err != nil {
		return fmt.Errorf("failed to save scanner: %w", err)
	}
	_ = s.registry.UpdateStatus(id, ScannerStatusPulling)
	s.emit().EmitSecurityScannerChanged(id, ScannerStatusPulling, "")
	s.pulls.Enqueue(id, targetStatusAfterPull(scanner))
	return nil
}

// targetStatusAfterPull picks the success status for a scanner once its
// image has been pulled. Scanners with stored env vars land in "configured";
// everything else lands in "installed".
func targetStatusAfterPull(sc *ScannerPlugin) string {
	if len(sc.ConfiguredEnv) > 0 {
		return ScannerStatusConfigured
	}
	return ScannerStatusInstalled
}

// resumePendingPulls scans the persistent scanner table at startup and
// either reschedules or heals scanners that were left in the "pulling"
// state after a crash. Without this, a scanner that was pulling when
// mcpproxy died would be stuck in that state forever.
func (s *Service) resumePendingPulls() {
	scanners, err := s.storage.ListScanners()
	if err != nil || s.pulls == nil || s.docker == nil {
		return
	}
	for _, sc := range scanners {
		if sc.Status != ScannerStatusPulling {
			continue
		}
		image := sc.EffectiveImage()
		// If the image already exists locally, just fix the status.
		if image != "" && s.docker.ImageExists(context.Background(), image) {
			sc.Status = targetStatusAfterPull(sc)
			sc.ErrorMsg = ""
			_ = s.storage.SaveScanner(sc)
			_ = s.registry.UpdateStatus(sc.ID, sc.Status)
			continue
		}
		// Otherwise re-queue the pull so it finishes in the background.
		s.logger.Info("Resuming interrupted scanner image pull",
			zap.String("scanner", sc.ID),
			zap.String("image", image),
		)
		s.pulls.Enqueue(sc.ID, targetStatusAfterPull(sc))
	}
}

// RemoveScanner removes a scanner, its Docker image, and stored configuration.
// If a background pull is in progress for this scanner it is cancelled.
func (s *Service) RemoveScanner(ctx context.Context, id string) error {
	sc, err := s.storage.GetScanner(id)
	if err != nil {
		return fmt.Errorf("scanner not installed: %w", err)
	}

	// Stop any in-flight background pull for this scanner.
	if s.pulls != nil {
		s.pulls.cancelPending(id)
	}

	// Remove Docker image (best effort)
	if sc.DockerImage != "" {
		_ = s.docker.RemoveImage(ctx, sc.DockerImage)
	}

	// Delete from storage
	if err := s.storage.DeleteScanner(id); err != nil {
		return fmt.Errorf("failed to delete scanner: %w", err)
	}

	// Update registry status and broadcast the change.
	_ = s.registry.UpdateStatus(id, ScannerStatusAvailable)
	s.emit().EmitSecurityScannerChanged(id, ScannerStatusAvailable, "")
	return nil
}

// SecretStore allows storing and resolving secrets via the OS keyring
type SecretStore interface {
	StoreSecret(ctx context.Context, name, value string) error
	ResolveSecret(ctx context.Context, ref string) (string, error)
}

// SetSecretStore sets the secret store for secure API key management.
// Also wires secret resolution into the scan engine for resolving
// ${keyring:...} references in scanner env vars at scan time.
func (s *Service) SetSecretStore(store SecretStore) {
	s.secretStore = store
	if store != nil {
		s.engine.secretResolver = func(ctx context.Context, ref string) (string, error) {
			return store.ResolveSecret(ctx, ref)
		}
	}
}

// ConfigureScanner sets environment variables (API keys) and/or an image
// override for a scanner.
//
// Scanner env values are stored DIRECTLY in the scanner's ConfiguredEnv
// map in BBolt, NOT in the OS keyring. Previous versions attempted to write
// to the OS keyring and fall back on failure, but that path is unsafe on
// macOS: keyring.Set (which wraps Security.framework under the hood) can
// pop a blocking "Keychain Not Found" system modal when the user's default
// keychain is in an unusual state, and the underlying goroutine cannot be
// cancelled once started (it stays live until it hits the real backend,
// which may never happen). The scanner env values end up in the container's
// /proc/environ at scan time anyway, so keyring storage adds no meaningful
// confidentiality — it's a trust-boundary we don't actually have.
//
// Users who want OS-keyring storage for a specific secret can still use a
// `${keyring:my-secret-name}` reference as the env value. The resolver
// expands it at scan time via a read-only keyring Get, which is safe on
// all platforms.
//
// If the effective Docker image changes (user set a new override) and the
// new image is not already cached locally, the scanner is transitioned to
// the "pulling" state and a background pull is kicked off. The call returns
// immediately — the UI tracks the pull via SSE or polling.
func (s *Service) ConfigureScanner(_ context.Context, id string, env map[string]string, dockerImage string) error {
	sc, err := s.storage.GetScanner(id)
	if err != nil {
		// If not in storage yet (just registered in registry), create from registry
		regScanner, regErr := s.registry.Get(id)
		if regErr != nil {
			return fmt.Errorf("scanner not found: %w", err)
		}
		sc = regScanner
	}

	if sc.ConfiguredEnv == nil {
		sc.ConfiguredEnv = make(map[string]string)
	}

	// Store scanner env values directly in the scanner record. Do NOT call
	// keyring.Set — see the doc comment above for the reason. Values that
	// look like `${keyring:name}` references are passed through as-is; the
	// resolver expands them via a read-only Get at scan time.
	for k, v := range env {
		sc.ConfiguredEnv[k] = v
	}

	// Track whether the effective image changed so we know when to re-pull.
	prevImage := sc.EffectiveImage()
	if dockerImage != "" {
		sc.ImageOverride = dockerImage
	}
	newImage := sc.EffectiveImage()
	imageChanged := newImage != prevImage

	// Pick the resting status. If we have to pull, we'll override this to
	// "pulling" just below.
	sc.Status = targetStatusAfterPull(sc)
	sc.ErrorMsg = ""

	// Only kick off a background pull if the effective image actually
	// changed. If the user is just updating env vars we trust the previous
	// installation (status "installed"/"configured"/"error" handled via
	// retry/Install, not here).
	needsPull := imageChanged && newImage != "" && s.docker != nil
	if needsPull {
		sc.Status = ScannerStatusPulling
	}

	if err := s.storage.SaveScanner(sc); err != nil {
		return fmt.Errorf("failed to save scanner config: %w", err)
	}

	_ = s.registry.UpdateStatus(id, sc.Status)

	// Also update the registry's ConfiguredEnv and ImageOverride so the engine
	// picks up changes without requiring a restart. Both fields land in one
	// locked update — a reader never sees the new env against the old image.
	_ = s.registry.SetRuntimeConfig(id, sc.ConfiguredEnv, sc.ImageOverride)

	s.emit().EmitSecurityScannerChanged(id, sc.Status, "")

	if needsPull {
		s.pulls.Enqueue(id, targetStatusAfterPull(sc))
	}

	return nil
}

// GetScannerStatus returns the current status of a scanner
func (s *Service) GetScannerStatus(ctx context.Context, id string) (*ScannerPlugin, error) {
	sc, err := s.GetScanner(ctx, id)
	if err != nil {
		return nil, err
	}

	// Check Docker image exists
	if sc.Status == ScannerStatusInstalled || sc.Status == ScannerStatusConfigured {
		if !s.docker.ImageExists(ctx, sc.DockerImage) {
			sc.Status = ScannerStatusError
			sc.ErrorMsg = "Docker image not found locally"
		}
	}

	return sc, nil
}

// --- Scan Operations ---

// scanCallbackAdapter adapts scan engine callbacks to service operations
type scanCallbackAdapter struct {
	service    *Service
	cleanup    func()      // Optional cleanup function (e.g., remove temp source dir)
	scanPass   int         // Which pass this callback is for (1 or 2)
	serverInfo *ServerInfo // Cached server info for pass 2 auto-start
	// informational marks a post-activation re-protection job (Spec 101
	// FR-019): it schedules no Pass 2 and is not counted in the anonymous
	// scan telemetry, so the sweep cannot inflate scans_completed.
	informational bool
}

// countsForTelemetry reports whether this job is the unit the anonymous
// schema-v8 scanner counters measure: one real (non-dry-run) Pass-1 scan job.
//
// Pass 2 (the deep supply-chain audit auto-started after Pass 1) is excluded
// deliberately — counting it would double the reported scan volume of exactly
// the deep-scan cohort the counters exist to compare. Dry-run jobs are excluded
// because they do not affect quarantine state and are not real scans.
func (a *scanCallbackAdapter) countsForTelemetry(job *ScanJob) bool {
	return job != nil && a.scanPass == ScanPassSecurityScan && !job.DryRun && !a.informational
}

// saveJob persists job, conditionally on its incarnation when both the job
// and the storage support it (Spec 116 FR-014a). A job of a server that was
// removed or replaced since the scan started is dropped.
func (s *Service) saveJob(job *ScanJob) {
	if job == nil {
		return
	}
	// Every save goes through the conditional writer when the storage has
	// one, an unbound (zero) incarnation included: the storage refuses an
	// unbound write once a config commit exists (review round 1).
	if cs, ok := s.storage.(IncarnationStorage); ok {
		written, err := cs.SaveScanJobIfIncarnation(job, job.Incarnation)
		if err == nil && !written {
			s.logger.Debug("Scan job dropped: the server was removed or replaced since the scan started",
				zap.String("server", job.ServerName), zap.String("job", job.ID), zap.Int64("incarnation", job.Incarnation))
		}
		return
	}
	_ = s.storage.SaveScanJob(job)
}

// saveReport persists report for job's incarnation (see saveJob).
func (s *Service) saveReport(job *ScanJob, report *ScanReport) {
	if report == nil {
		return
	}
	if job != nil && report.Incarnation == 0 {
		report.Incarnation = job.Incarnation
	}
	if cs, ok := s.storage.(IncarnationStorage); ok {
		written, err := cs.SaveScanReportIfIncarnation(report, report.Incarnation)
		if err == nil && !written {
			s.logger.Debug("Scan report dropped: the server was removed or replaced since the scan started",
				zap.String("server", report.ServerName), zap.String("report", report.ID), zap.Int64("incarnation", report.Incarnation))
		}
		return
	}
	_ = s.storage.SaveScanReport(report)
}

// currentIncarnation returns the server's current incarnation. configured is
// false only when a committed-view provider is installed and does not know
// the server; without a provider it returns (0, true): an unbound scan.
func (s *Service) currentIncarnation(serverName string) (inc int64, configured bool) {
	p, ok := s.unquarantiner.(ServerIncarnationProvider)
	if !ok {
		return 0, true
	}
	return p.ServerIncarnation(serverName)
}

// scanIncarnation is the incarnation a new scan of serverName binds to. With
// a committed-view provider installed, a server it does not know is refused
// (review round 1, FR-014a): an unbound job started in a remove/re-add gap
// would persist evidence the later same-name server inherits.
func (s *Service) scanIncarnation(serverName string) (int64, error) {
	inc, configured := s.currentIncarnation(serverName)
	if !configured {
		return 0, fmt.Errorf("cannot scan server %s: server is not configured", serverName)
	}
	return inc, nil
}

// incarnationIsCurrent reports whether inc is still serverName's incarnation
// (always true without a provider, or for an unbound inc of 0 there).
func (s *Service) incarnationIsCurrent(serverName string, inc int64) bool {
	p, ok := s.unquarantiner.(ServerIncarnationProvider)
	if !ok {
		return true
	}
	cur, found := p.ServerIncarnation(serverName)
	return found && cur == inc
}

// InvalidateServerState drops the scan state of a server whose stored scan
// state was purged (Spec 116 FR-014a: a removal), so a re-added server never
// shows the old server's verdict: the cached summary, and the engine's active
// job when it belongs to an incarnation that is no longer current (review
// round 1). A job of the current incarnation — a re-added server's own scan
// that started before this observer ran — is kept; the engine's identity-
// checked cleanup keeps the detached job's goroutine from evicting it.
func (s *Service) InvalidateServerState(serverName string) {
	if s.engine != nil {
		// The incarnation is read inside the predicate, under the engine
		// lock that registration also takes (review round 3): a value read
		// before it could predate a re-add whose own scan registered in
		// between, and that scan would be detached as obsolete.
		s.engine.DetachObsoleteJob(serverName, func(job *ScanJob) bool {
			cur, configured := s.currentIncarnation(serverName)
			return !configured || job.Incarnation != cur
		})
	}
	s.invalidateScanSummaryCache(serverName)
}

func (a *scanCallbackAdapter) OnScanStarted(job *ScanJob) {
	a.service.saveJob(job)
	a.service.emit().EmitSecurityScanStarted(job.ServerName, job.Scanners, job.ID)
	// Invalidate cached summary so server list shows "scanning"
	a.service.invalidateScanSummaryCache(job.ServerName)
}

func (a *scanCallbackAdapter) OnScannerStarted(job *ScanJob, scannerID string) {
	a.service.saveJob(job)
	a.service.emit().EmitSecurityScanProgress(job.ServerName, scannerID, ScanJobStatusRunning, 0)
}

func (a *scanCallbackAdapter) OnScannerCompleted(job *ScanJob, scannerID string, report *ScanReport) {
	a.service.saveReport(job, report)
	a.service.saveJob(job)
	a.service.emit().EmitSecurityScanProgress(job.ServerName, scannerID, ScanJobStatusCompleted, 100)
}

func (a *scanCallbackAdapter) OnScannerFailed(job *ScanJob, scannerID string, err error) {
	a.service.saveJob(job)
	a.service.emit().EmitSecurityScanFailed(job.ServerName, scannerID, job.ID, err.Error(), job.scannerInputTitleFree(scannerID))
}

func (a *scanCallbackAdapter) OnScanCompleted(job *ScanJob, reports []*ScanReport) {
	a.service.saveJob(job)
	// Invalidate cached summary so next read gets fresh results
	a.service.invalidateScanSummaryCache(job.ServerName)
	// Aggregate findings summary for event
	summary := make(map[string]int)
	for _, r := range reports {
		for _, f := range r.Findings {
			if f.Informational {
				// A passing / not-applicable SARIF result is not a finding to
				// announce or count in telemetry (#2217).
				continue
			}
			summary[f.Severity]++
		}
	}
	// The severity may be scanner-provided text; as a key it is published.
	a.service.emit().EmitSecurityScanCompleted(job.ServerName, bucketSeverityCounts(summary))
	a.service.noteScanDecision(job)
	// Anonymous telemetry (schema v8): one sample per real Pass-1 job, NOT per
	// scanner and NOT for the Pass-2 deep audit.
	if a.countsForTelemetry(job) {
		a.service.emit().EmitSecurityScanTelemetry(true, summary)
	}
	// Cleanup auto-resolved source directory
	if a.cleanup != nil {
		a.cleanup()
	}
	// Auto-start Pass 2 (supply chain audit) in background after Pass 1 completes.
	//
	// Spec 077 US3 (FR-006): Pass 2 is the heavy/deep pass — it calls
	// ResolveFullSource (Docker image pull / container creation / full-source
	// extraction) and runs Docker-based deep scanners. It belongs to the opt-in
	// deep-scan layer, so with deep scan OFF (the default) it must NOT be
	// scheduled at all; the scan is the Pass-1 in-process baseline only.
	// Skip for HTTP/URL servers — they have no filesystem to do supply chain analysis on.
	if a.scanPass == ScanPassSecurityScan && !job.DryRun && !a.informational && a.service.deepScanEnabled() {
		isURLServer := a.serverInfo != nil && (a.serverInfo.Protocol == "http" || a.serverInfo.Protocol == "sse" || a.serverInfo.Protocol == "streamable-http")
		if !isURLServer {
			// The ORIGINATING job's incarnation (review round 1): a late
			// Pass 1 of a removed server must not bind Pass 2 to a
			// same-name replacement.
			go a.service.startPass2(job.ServerName, a.serverInfo, job.Incarnation, job.ID)
		}
	}
}

func (a *scanCallbackAdapter) OnScanFailed(job *ScanJob, err error) {
	a.service.saveJob(job)
	// Invalidate cached summary
	a.service.invalidateScanSummaryCache(job.ServerName)
	// Anonymous telemetry (schema v8): a FAILED job counts once here. The
	// per-scanner OnScannerFailed path must not record — a job with three
	// failing scanners is still one failed scan, and a job that fails some
	// scanners but still completes is a completion, not a failure.
	if a.countsForTelemetry(job) {
		a.service.emit().EmitSecurityScanTelemetry(false, nil)
	}
	// Cleanup auto-resolved source directory
	if a.cleanup != nil {
		a.cleanup()
	}
}

// StartScan triggers a security scan for a server (Pass 1: fast security scan).
// After Pass 1 completes, Pass 2 (supply chain audit) is auto-started in the background.
func (s *Service) StartScan(ctx context.Context, serverName string, dryRun bool, scannerIDs []string, sourceDir string) (*ScanJob, error) {
	if dryRun {
		// Refused before anything is written: a dry run given the source dir of
		// a running scan would replace the tools.json that scan is reading.
		if active := s.engine.GetActiveJob(serverName); active != nil {
			return nil, fmt.Errorf("%w for server %s (job %s)", ErrScanInProgress, serverName, active.ID)
		}
	}
	inc, err := s.scanIncarnation(serverName)
	if err != nil {
		return nil, err
	}
	expectedInc, retry := ctx.Value(admissionRetryKey{}).(int64)
	if retry {
		if inc != expectedInc || s.HasApprovalBaseline(serverName) {
			return nil, fmt.Errorf("first admission no longer applies to %q", serverName)
		}
		if s.engine.GetActiveJob(serverName) != nil {
			return nil, ErrScanInProgress
		}
	}
	req := ScanRequest{
		ServerName:    serverName,
		Incarnation:   inc,
		DryRun:        dryRun,
		ScannerIDs:    scannerIDs,
		SourceDir:     sourceDir,
		ScanPass:      ScanPassSecurityScan,
		IsolationMode: s.resolveIsolationMode(serverName),

		AdmissionRescans: AdmissionRescansFrom(ctx),
	}

	// Build scan context for transparency
	scanCtx := &ScanContext{
		SourceMethod: "none",
	}

	// Get server info for context
	var serverInfo *ServerInfo
	if s.serverInfo != nil {
		if info, err := s.serverInfo.GetServerInfo(serverName); err == nil {
			serverInfo = info
			scanCtx.ServerProtocol = info.Protocol
			scanCtx.ServerCommand = info.Command
		}
	}

	// Cross-server snapshot for the in-process tpa-descriptions scanner so its
	// shadowing.cross_server check can detect impersonation across servers
	// (Spec 076 FR-003). Best-effort: a provider without the capability, or an
	// error, just yields no peers and leaves cross-server shadowing inert.
	if prov, ok := s.serverInfo.(allServerToolsProvider); ok {
		if all, err := prov.GetAllServerTools(); err == nil && len(all) > 0 {
			peers := make(map[string][]map[string]interface{}, len(all))
			for name, tools := range all {
				if name != serverName && len(tools) > 0 {
					peers[name] = titleFreeToolDefinitions(tools)
				}
			}
			if len(peers) > 0 {
				req.PeerTools = peers
			}
		}
	}

	// Auto-resolve source if not explicitly provided.
	//
	// Spec 077 US3 (FR-006): source resolution — Docker container lookup /
	// extraction (source_resolver.go:findServerContainer/extractFromContainer)
	// and the published-package-source fetch fallback — is part of the opt-in
	// deep-scan layer. With deep scan OFF (the default) the only scanner is the
	// deterministic in-process tpa-descriptions baseline, which scans tool
	// DEFINITIONS (exported to a temp dir below), not source files — so any
	// resolved source would be unused anyway. Skip Resolve entirely so no Docker
	// invocation, network egress, or filesystem extraction ever happens by
	// default. An explicitly supplied SourceDir (manual scan) is still honored.
	var resolvedCleanup func()
	if req.SourceDir == "" && serverInfo != nil && s.deepScanEnabled() {
		resolved, err := s.sourceResolver.Resolve(ctx, *serverInfo)
		if err != nil {
			s.logger.Warn("Auto-source resolution failed",
				zap.String("server", serverName),
				zap.Error(err),
			)
		} else {
			req.SourceDir = resolved.SourceDir
			resolvedCleanup = resolved.Cleanup
			scanCtx.SourceMethod = resolved.Method
			scanCtx.SourceMayDiffer = scannedPackageMayDiffer(req.IsolationMode, resolved.Method, serverInfo)
			scanCtx.SourcePath = resolved.SourceDir
			if resolved.ServerURL != "" {
				scanCtx.SourcePath = resolved.ServerURL
			}
			scanCtx.ContainerID = resolved.ContainerID
			scanCtx.ContainerOwner = resolved.ContainerOwner
			// Docker-image servers (`docker run mcp/fetch`): the scan target is the
			// image itself, not a source dir. Carry the reference so image-capable
			// scanners (Trivy) run in image mode, and surface it in the context.
			if resolved.ContainerImage != "" {
				req.ContainerImage = resolved.ContainerImage
				scanCtx.ContainerImage = resolved.ContainerImage
				scanCtx.DockerIsolation = true
				if scanCtx.SourcePath == "" {
					scanCtx.SourcePath = resolved.ContainerImage
				}
			}
			// Determine Docker isolation status
			if resolved.Method == "docker_extract" {
				scanCtx.DockerIsolation = true
			}
			// Collect file list for transparency
			s.sourceResolver.EnrichWithFileList(resolved)
			scanCtx.ScannedFiles = resolved.Files
			scanCtx.TotalFiles = resolved.TotalFiles
			scanCtx.TotalSizeBytes = resolved.TotalSize

			s.logger.Info("Scan source resolved",
				zap.String("server", serverName),
				zap.String("method", resolved.Method),
				zap.String("source_dir", resolved.SourceDir),
				zap.Int("files", resolved.TotalFiles),
				zap.Int64("size_bytes", resolved.TotalSize),
			)
		}
	} else if req.SourceDir != "" {
		scanCtx.SourceMethod = "manual"
		scanCtx.SourcePath = req.SourceDir
		files, total, size := CollectFileList(req.SourceDir)
		scanCtx.ScannedFiles = files
		scanCtx.TotalFiles = total
		scanCtx.TotalSizeBytes = size
	}

	// Export server tool definitions for Cisco scanner (which scans tool descriptions).
	// If the server is disconnected (e.g., quarantined), auto-connect it first so we
	// can retrieve tool definitions. The quarantine state is preserved — tools remain
	// blocked for clients; we only need the definitions for scanning.
	if s.serverInfo != nil {
		// If no source dir was resolved (no Docker container, no working_dir),
		// create a temp dir so Cisco scanner can at least scan tool definitions.
		if req.SourceDir == "" {
			// The temp-dir name is purely cosmetic — os.MkdirTemp's random suffix
			// already guarantees uniqueness. Keep the pattern a constant so no
			// user-controlled server name flows into the path (go/path-injection,
			// MCP-2155) and slash-named servers are trivially safe (MCP-2123).
			tempDir, err := os.MkdirTemp("", "mcpproxy-scan-tools-")
			if err == nil {
				req.SourceDir = tempDir
				// For HTTP/URL and Docker-image servers, preserve the real source
				// method and path — the temp dir is only for tool definitions, not
				// the real scan target (the URL / the image).
				if scanCtx.SourceMethod != "url" && scanCtx.SourceMethod != "container_image" {
					scanCtx.SourceMethod = "tool_definitions_only"
					scanCtx.SourcePath = tempDir
				}
				oldCleanup := resolvedCleanup
				resolvedCleanup = func() {
					os.RemoveAll(tempDir)
					if oldCleanup != nil {
						oldCleanup()
					}
				}
				s.logger.Info("Created temp dir for tool definitions (no source files available)",
					zap.String("server", serverName), zap.String("dir", tempDir))
			}
		}

		if dryRun {
			// Spec 137 FR-010: a dry run reads the stored definitions only.
			// Connecting, restarting or listing could trigger a discovery and
			// with it a contract or title decision.
			e := s.exportStoredDefinitions(serverName, req.SourceDir)
			if e.Err != nil {
				if resolvedCleanup != nil {
					resolvedCleanup()
				}
				return nil, fmt.Errorf("cannot scan server %s: %w", serverName, e.Err)
			}
			e.applyTo(scanCtx)
			req.ToolDefinitions = e.Data
		} else if req.SourceDir != "" {
			// exportInto applies a usable export to the scan context, or
			// reports why nothing may be scanned.
			var liveErr error
			refuseDisabled := func() error {
				if resolvedCleanup != nil {
					resolvedCleanup()
				}
				return fmt.Errorf("cannot scan server %s: %w", serverName, ErrServerDisabled)
			}
			exportInto := func(sc *ScanContext) error {
				if retry && (!s.incarnationIsCurrent(serverName, inc) || !s.serverInfo.IsConnected(serverName)) {
					return fmt.Errorf("original inspection connection unavailable for %q", serverName)
				}
				e := s.exportToolDefinitionsStamped(serverName, req.SourceDir)
				if e.Err != nil {
					return e.Err
				}
				liveErr = e.LiveErr
				e.applyTo(sc)
				// The scan analyses exactly what was exported (Sol r4 P1).
				req.ToolDefinitions = e.Data
				return nil
			}
			// A retry can reuse an inspection connection, but cannot restart
			// a replacement by name or grant a fresh exemption.
			if !retry && !s.serverInfo.IsConnected(serverName) && s.awaitingOAuthLogin(serverName) {
				// GH #1722: a restart would retire the pending login flow, and a
				// server waiting on a person can never connect for the scan.
				s.logger.Info("Server is waiting on an OAuth login; scanning without reconnecting it (a restart would invalidate the login)",
					zap.String("server", serverName))
			} else if !retry && !s.serverInfo.IsConnected(serverName) {
				s.logger.Info("Server is disconnected, attempting to connect for scan",
					zap.String("server", serverName))
				if err := s.serverInfo.EnsureConnected(ctx, serverName); errors.Is(err, ErrServerDisabled) {
					return nil, refuseDisabled()
				} else if err != nil {
					s.logger.Warn("Failed to connect server for tool export (scan will continue without tool definitions)",
						zap.String("server", serverName), zap.Error(err))
				} else {
					// Wait for the server to actually connect (up to 30 seconds)
					s.waitForConnection(serverName, 30*time.Second)
				}
			}
			exportErr := exportInto(scanCtx)

			// If export failed, retry once. Reconnect ONLY when the server is
			// actually disconnected (that path handles quarantined servers
			// needing an inspection exemption). EnsureConnected RESTARTS the
			// server, so calling it on an already-connected server tore down a
			// healthy connection mid-export and turned a recoverable "0 tools"
			// into a misleading "server is disconnected" — the retry churn seen
			// on spec-086 admission scans. A connected server just re-exports.
			if !retry && exportErr == nil && scanCtx.ToolsExported == 0 {
				if s.serverInfo.IsConnected(serverName) {
					s.logger.Info("Tool export returned 0 for a connected server, retrying export without restarting it",
						zap.String("server", serverName))
					exportErr = exportInto(scanCtx)
				} else if s.awaitingOAuthLogin(serverName) {
					s.logger.Info("Tool export returned 0 for a server waiting on an OAuth login; not restarting it (a restart would invalidate the login)",
						zap.String("server", serverName))
				} else {
					s.logger.Info("Tool export returned 0, retrying after EnsureConnected",
						zap.String("server", serverName))
					if err := s.serverInfo.EnsureConnected(ctx, serverName); errors.Is(err, ErrServerDisabled) {
						return nil, refuseDisabled()
					} else if err != nil {
						s.logger.Warn("Retry EnsureConnected failed",
							zap.String("server", serverName), zap.Error(err))
					} else {
						s.waitForConnection(serverName, 30*time.Second)
						exportErr = exportInto(scanCtx)
					}
				}
			}
			if exportErr == nil && liveErr != nil {
				// Fail closed (Sol r3 P1): the live export failed even on the
				// retry and there was no ingested contract to scan, so this
				// pass wrote no tools.json — whatever the source dir holds
				// must not be scanned in its place.
				exportErr = fmt.Errorf("export tool definitions: %w", liveErr)
			}
			if exportErr != nil {
				// Fail closed (RT-06, Sol r2 P1): never scan a source dir
				// whose tools.json this pass did not write.
				if resolvedCleanup != nil {
					resolvedCleanup()
				}
				return nil, fmt.Errorf("cannot scan server %s: %w", serverName, exportErr)
			}
		}
	}

	// A dry run with no stored definitions is recorded as a failed run (see
	// Engine.runSingleScanner), so it never reads as clean.
	if dryRun && scanCtx.ToolsExported == 0 {
		req.ToolDefinitions = nil
		req.ToolDefinitionsUnavailable = true
	}

	// Abort scan if we have no source files AND no tool definitions to scan.
	// This prevents running scanners on an empty directory (wasting time).
	// Covers both:
	//   - "tool_definitions_only": stdio servers with no source dir
	//   - "url": HTTP/SSE servers where source is the URL (no local files)
	noSourceFiles := scanCtx.SourceMethod == "tool_definitions_only" ||
		(scanCtx.SourceMethod == "url" && scanCtx.TotalFiles == 0)
	if noSourceFiles && scanCtx.ToolsExported == 0 && !dryRun {
		// Clean up the empty temp dir
		if resolvedCleanup != nil {
			resolvedCleanup()
		}
		connected := s.serverInfo != nil && s.serverInfo.IsConnected(serverName)
		if connected {
			return nil, fmt.Errorf("cannot scan server %s: no source files available and tool export failed (server is connected but returned 0 tools). Check server logs", serverName)
		}
		return nil, fmt.Errorf("cannot scan server %s: no source files available and server is disconnected (unable to export tool definitions). Connect the server first or configure a working_dir", serverName)
	}

	// Attach context to the scan request so the engine can set it on the job
	req.ScanContext = scanCtx

	callback := &scanCallbackAdapter{
		service:    s,
		cleanup:    resolvedCleanup,
		scanPass:   ScanPassSecurityScan,
		serverInfo: serverInfo,
	}
	job, err := s.engine.StartScan(ctx, req, callback)
	if err != nil {
		// The callback owns resolvedCleanup, but the engine only ever invokes
		// the callback for a scan it ACCEPTED. Every rejection path here —
		// "scan already in progress", scanner resolution failure, no scanners
		// installed — returns before OnScanStarted, so the temp source
		// directory prepared above would be orphaned on disk. Release it on the
		// way out; the automatic baseline paths retry, and the concurrent-scan
		// rejection is exactly what they hit when they race a manual scan.
		if resolvedCleanup != nil {
			resolvedCleanup()
		}
		return nil, err
	}

	// Prune old scans (keep last MaxScansPerServer)
	go s.pruneOldScans(serverName)

	return job, err
}

// startPass2 starts the background supply chain audit (Pass 2) for a server.
// It re-resolves source WITHOUT filtering (full container filesystem including deps)
// and runs only Trivy-compatible scanners for deep CVE analysis.
//
// inc is the incarnation of the Pass 1 job that scheduled it: Pass 2 and its
// failed-source placeholder bind to it, and Pass 2 does not start at all once
// that incarnation is no longer current (Spec 116 FR-014a, review round 1).
// pass1JobID names the Pass-1 job that scheduled this audit ("" when none):
// only that job's not-yet-cleared slot is waited on.
func (s *Service) startPass2(serverName string, serverInfo *ServerInfo, inc int64, pass1JobID string) {
	if !s.incarnationIsCurrent(serverName, inc) {
		s.logger.Info("Pass 2 skipped: the server was removed or replaced since Pass 1 started",
			zap.String("server", serverName), zap.Int64("incarnation", inc))
		return
	}
	s.logger.Info("Starting Pass 2 (supply chain audit) in background",
		zap.String("server", serverName),
	)

	ctx := context.Background()

	req := ScanRequest{
		ServerName:    serverName,
		Incarnation:   inc,
		DryRun:        false,
		ScanPass:      ScanPassSupplyChainAudit,
		IsolationMode: s.resolveIsolationMode(serverName),
	}

	// Build scan context
	scanCtx := &ScanContext{
		SourceMethod: "none",
	}

	// Re-resolve source for Pass 2: include full filesystem (deps, site-packages, etc.)
	var resolvedCleanup func()
	if serverInfo != nil {
		scanCtx.ServerProtocol = serverInfo.Protocol
		scanCtx.ServerCommand = serverInfo.Command

		resolved, err := s.sourceResolver.ResolveFullSource(ctx, *serverInfo)
		if err != nil {
			s.logger.Warn("Pass 2 source resolution failed",
				zap.String("server", serverName),
				zap.Error(err),
			)
			// Fall back to a failed pass 2 job so the UI knows it was attempted
			s.saveFailedPass2Job(serverName, "source resolution failed: "+err.Error(), inc)
			return
		}
		req.SourceDir = resolved.SourceDir
		resolvedCleanup = resolved.Cleanup
		scanCtx.SourceMethod = resolved.Method + "_full"
		scanCtx.SourceMayDiffer = scannedPackageMayDiffer(req.IsolationMode, resolved.Method, serverInfo)
		scanCtx.SourcePath = resolved.SourceDir
		if resolved.ServerURL != "" {
			scanCtx.SourcePath = resolved.ServerURL
		}
		scanCtx.ContainerID = resolved.ContainerID
		scanCtx.ContainerOwner = resolved.ContainerOwner
		// Docker-image servers: scan the image (Trivy image mode reports OS-package
		// and bundled-dependency CVEs). No source dir to enrich or export tools into.
		if resolved.ContainerImage != "" {
			req.ContainerImage = resolved.ContainerImage
			scanCtx.ContainerImage = resolved.ContainerImage
			scanCtx.SourcePath = resolved.ContainerImage
			scanCtx.DockerIsolation = true
		}
		if resolved.Method == "docker_extract" {
			scanCtx.DockerIsolation = true
		}
		s.sourceResolver.EnrichWithFileList(resolved)
		scanCtx.ScannedFiles = resolved.Files
		scanCtx.TotalFiles = resolved.TotalFiles
		scanCtx.TotalSizeBytes = resolved.TotalSize

		// Export tool definitions for Cisco scanner (only when there is a real
		// source dir to write tools.json into — image-only servers have none).
		if s.serverInfo != nil && req.SourceDir != "" {
			e := s.exportToolDefinitionsFull(serverName, req.SourceDir)
			if e.Err == nil && e.LiveErr != nil {
				e.Err = fmt.Errorf("export tool definitions: %w", e.LiveErr)
			}
			if e.Err != nil {
				// The source dir may hold a tools.json this pass did not
				// write, so every scanner that may analyse tool metadata is
				// failed (RT-06). Pass 2's purpose — dependency / image CVE
				// analysis — does not depend on the definitions, so those
				// scanners still run (Sol r4 P2).
				s.logger.Warn("Pass 2: tool definitions could not be exported; running only scanners independent of tool metadata",
					zap.String("server", serverName), zap.Error(e.Err))
				req.ToolDefinitionsUnavailable = true
			} else {
				req.ToolDefinitions = e.Data
			}
		}
	} else {
		s.logger.Warn("No server info available for Pass 2, skipping",
			zap.String("server", serverName),
		)
		return
	}

	req.ScanContext = scanCtx

	callback := &scanCallbackAdapter{
		service:  s,
		cleanup:  resolvedCleanup,
		scanPass: ScanPassSupplyChainAudit,
	}

	// Pass 1's OnScanCompleted (which spawns this goroutine) runs inside
	// executeScan BEFORE its deferred clearActiveJob releases the server's
	// slot, so a quick Pass 2 can find Pass 1's own job still registered and
	// be rejected with ErrScanInProgress, silently dropping the audit. Wait
	// (bounded) for that slot to free instead.
	_, err := s.startScanAfterPass1Slot(ctx, req, callback, pass1JobID)
	if err != nil {
		s.logger.Warn("Failed to start Pass 2 scan",
			zap.String("server", serverName),
			zap.Error(err),
		)
		// The callback only owns the cleanup for an ACCEPTED scan.
		if resolvedCleanup != nil {
			resolvedCleanup()
		}
		s.saveFailedPass2Job(serverName, "supply chain audit could not start: "+err.Error(), inc)
	}
}

// pass2SlotWait bounds how long Pass 2 waits for Pass 1's job to leave the
// engine's active set (a var so tests can shrink it).
var pass2SlotWait = 10 * time.Second

// startScanAfterPass1Slot starts req, retrying while the only thing in the way
// is the originating Pass-1 job (pass1JobID), which has finished its work but
// not yet been cleared. Any other blocker (a user-triggered scan that started
// in between, another Pass 2) is not waited on.
func (s *Service) startScanAfterPass1Slot(ctx context.Context, req ScanRequest, cb ScanCallback, pass1JobID string) (*ScanJob, error) {
	deadline := time.Now().Add(pass2SlotWait)
	for {
		job, err := s.engine.StartScan(ctx, req, cb)
		if err == nil || !errors.Is(err, ErrScanInProgress) {
			return job, err
		}
		if blocker := s.engine.GetActiveJob(req.ServerName); pass1JobID == "" || (blocker != nil && blocker.ID != pass1JobID) {
			return job, err // not our Pass 1: do not wait on it
		}
		if !time.Now().Before(deadline) {
			return job, err
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// saveFailedPass2Job creates a failed ScanJob for Pass 2 so the UI knows it was attempted.
// It is bound to inc, the originating Pass 1 job's incarnation.
func (s *Service) saveFailedPass2Job(serverName, errMsg string, inc int64) {
	job := &ScanJob{
		ID:          fmt.Sprintf("scan-%s-pass2-%d", serverName, time.Now().UnixNano()),
		ServerName:  serverName,
		Status:      ScanJobStatusFailed,
		ScanPass:    ScanPassSupplyChainAudit,
		StartedAt:   time.Now(),
		CompletedAt: time.Now(),
		Error:       errMsg,
		Incarnation: inc,
	}
	s.saveJob(job)
}

// GetScanStatus returns the current scan status for a server.
// Prefers Pass 1 (security scan) which contains the primary scanner execution data.
// Pass 2 (supply chain audit) is only returned if Pass 1 is not available.
func (s *Service) GetScanStatus(ctx context.Context, serverName string) (*ScanJob, error) {
	// Check for active scan first
	if active := s.engine.GetActiveJob(serverName); active != nil {
		return active, nil
	}

	// Prefer Pass 1 — it has the primary security scan results and scanner execution logs.
	// Pass 2 is a background follow-up (supply chain audit) with different scope.
	pass1Job, pass2Job, err := s.findLatestPassJobs(serverName)
	if err != nil {
		return s.storage.GetLatestScanJob(serverName)
	}

	if pass1Job != nil {
		return pass1Job, nil
	}

	if pass2Job != nil {
		return pass2Job, nil
	}

	return s.storage.GetLatestScanJob(serverName)
}

// GetScanStatusByPass returns the scan job for a specific pass (1=security, 2=supply chain).
// If pass is 0 or not found, falls back to GetScanStatus behavior (latest job).
func (s *Service) GetScanStatusByPass(ctx context.Context, serverName string, pass int) (*ScanJob, error) {
	if pass == 0 {
		return s.GetScanStatus(ctx, serverName)
	}

	pass1Job, pass2Job, err := s.findLatestPassJobs(serverName)
	if err != nil {
		return nil, err
	}

	switch pass {
	case ScanPassSecurityScan:
		if pass1Job != nil {
			return pass1Job, nil
		}
	case ScanPassSupplyChainAudit:
		if pass2Job != nil {
			return pass2Job, nil
		}
	}

	// Fall back to latest job
	return s.GetScanStatus(ctx, serverName)
}

// GetScanReport returns the aggregated report for a server, merging both Pass 1 and Pass 2 results.
// A caller that is not an administrator gets the scoped projection.
func (s *Service) GetScanReport(ctx context.Context, serverName string) (*AggregatedReport, error) {
	return s.scanReport(serverName, auth.IsScopedCaller(ctx))
}

func (s *Service) scanReport(serverName string, scoped bool) (*AggregatedReport, error) {
	// Find the latest Pass 1 and Pass 2 jobs
	pass1Job, pass2Job, err := s.findLatestPassJobs(serverName)
	if err != nil {
		return nil, fmt.Errorf("no scan found for server %s: %w", serverName, err)
	}

	// Build report from Pass 1
	var allReports []*ScanReport
	var primaryJob *ScanJob

	if pass1Job != nil {
		primaryJob = pass1Job
		reports, err := s.storage.ListScanReportsByJob(pass1Job.ID)
		if err == nil {
			// Tag findings with scan pass
			for _, r := range reports {
				for i := range r.Findings {
					r.Findings[i].ScanPass = ScanPassSecurityScan
				}
			}
			allReports = append(allReports, reports...)
		}
	}

	// Merge Pass 2 findings if available
	if pass2Job != nil && pass2Job.Status == ScanJobStatusCompleted {
		if primaryJob == nil {
			primaryJob = pass2Job
		}
		reports, err := s.storage.ListScanReportsByJob(pass2Job.ID)
		if err == nil {
			// Tag findings with scan pass
			for _, r := range reports {
				for i := range r.Findings {
					r.Findings[i].ScanPass = ScanPassSupplyChainAudit
				}
			}
			allReports = append(allReports, reports...)
		}
	}

	if primaryJob == nil {
		return nil, fmt.Errorf("no scan found for server %s", serverName)
	}

	// Deduplicate Pass 2 findings that overlap with Pass 1 (e.g., trivy scanning same lockfiles)
	allReports = deduplicatePass2Findings(allReports)

	if scoped {
		allReports = reportsForScopedReader(allReports)
	}

	agg := AggregateReportsWithJobStatus(primaryJob.ID, serverName, allReports, primaryJob)
	if pass2Job != nil && pass2Job.Status == ScanJobStatusCompleted {
		includeScanJobTimestamp(agg, pass2Job)
	}

	// Set pass completion status
	agg.Pass1Complete = pass1Job != nil && pass1Job.Status == ScanJobStatusCompleted
	agg.Pass2Complete = pass2Job != nil && pass2Job.Status == ScanJobStatusCompleted

	// Check if Pass 2 is currently running
	if activeJob := s.engine.GetActiveJob(serverName); activeJob != nil && activeJob.ScanPass == ScanPassSupplyChainAudit {
		agg.Pass2Running = true
	}

	// Attach scan context from primary job
	agg.ScanContext = primaryJob.ScanContext
	agg.ScannerStatuses = primaryJob.ScannerStatuses

	// Spec 077 US3 (FR-008): mirror the opt-in deep-scan availability descriptor
	// onto the report so the report page renders the informational banner. Both
	// passes are considered. Informational only — never changes the verdict;
	// reports enabled=false (+ skipped scanners) while the layer is off.
	agg.DeepScan = s.buildDeepScanDescriptor(pass1Job, pass2Job)

	if scoped {
		agg.withholdJobText()
	}
	return agg, nil
}

// CleanupStaleJobs marks any running/pending scan jobs as failed.
// Called on startup to clean up jobs that were interrupted by a process crash.
func (s *Service) CleanupStaleJobs() {
	// Spec 116 FR-014a (review round 2): the config watcher can remove a
	// server while this runs, so every save goes through the
	// incarnation-conditional writer (saveJob) and a purge between the list
	// and the save is never undone. A legacy job with no incarnation is bound
	// to the server's incarnation read BEFORE the list: if a remove and re-add
	// happened after that read, the conditional write refuses it; if it
	// happened before, the list no longer holds the purged job.
	_, conditional := s.storage.(IncarnationStorage)
	type incView struct {
		inc        int64
		configured bool
	}
	incarnations := map[string]incView{}
	if conditional {
		if names, err := s.storage.ListScanJobs(""); err == nil {
			for _, job := range names {
				if _, seen := incarnations[job.ServerName]; !seen {
					inc, configured := s.currentIncarnation(job.ServerName)
					incarnations[job.ServerName] = incView{inc, configured}
				}
			}
		}
	}
	jobs, err := s.storage.ListScanJobs("")
	if err != nil {
		s.logger.Warn("failed to list scan jobs for stale cleanup", zap.Error(err))
		return
	}

	cleaned := 0
	for _, job := range jobs {
		if job.Status != ScanJobStatusRunning && job.Status != ScanJobStatusPending {
			continue
		}
		job.Status = ScanJobStatusFailed
		job.Error = "interrupted by server restart"
		job.CompletedAt = time.Now()
		if !conditional {
			if err := s.storage.SaveScanJob(job); err != nil {
				s.logger.Warn("failed to clean up stale scan job",
					zap.String("job_id", job.ID),
					zap.Error(err),
				)
			} else {
				cleaned++
			}
			continue
		}
		if job.Incarnation == 0 {
			v, ok := incarnations[job.ServerName]
			if !ok || !v.configured {
				continue // not configured (or appeared after the read): leave it to the purge
			}
			job.Incarnation = v.inc
		}
		written, err := s.storage.(IncarnationStorage).SaveScanJobIfIncarnation(job, job.Incarnation)
		switch {
		case err != nil:
			s.logger.Warn("failed to clean up stale scan job",
				zap.String("job_id", job.ID),
				zap.Error(err),
			)
		case written:
			cleaned++
		}
	}

	if cleaned > 0 {
		s.logger.Info("cleaned up stale scan jobs on startup",
			zap.Int("count", cleaned),
		)
	}
}

// ListScanHistory returns all scan jobs as summaries, enriched with findings count and risk score.
func (s *Service) ListScanHistory(ctx context.Context) ([]ScanJobSummary, error) {
	jobs, err := s.storage.ListScanJobs("")
	if err != nil {
		return nil, fmt.Errorf("failed to list scan jobs: %w", err)
	}

	summaries := make([]ScanJobSummary, 0, len(jobs))
	for _, job := range jobs {
		summary := ScanJobSummary{
			ID:          job.ID,
			ServerName:  job.ServerName,
			Status:      job.Status,
			ScanPass:    job.ScanPass,
			StartedAt:   job.StartedAt,
			CompletedAt: job.CompletedAt,
			Scanners:    job.Scanners,
			DryRun:      job.DryRun,
		}

		// Use findings count from scanner statuses (already on the job — no extra DB reads)
		for _, ss := range job.ScannerStatuses {
			summary.FindingsCount += ss.FindingsCount
		}

		summaries = append(summaries, summary)
	}

	return summaries, nil
}

// GetScanReportByJobID returns an aggregated report for a specific scan job ID.
func (s *Service) GetScanReportByJobID(ctx context.Context, jobID string) (*AggregatedReport, error) {
	job, err := s.storage.GetScanJob(jobID)
	if err != nil {
		return nil, fmt.Errorf("scan job not found: %w", err)
	}

	reports, err := s.storage.ListScanReportsByJob(jobID)
	if err != nil {
		return nil, fmt.Errorf("failed to get reports for job %s: %w", jobID, err)
	}

	// Tag findings with scan pass
	scanPass := ScanPassSecurityScan
	if job.ScanPass == ScanPassSupplyChainAudit {
		scanPass = ScanPassSupplyChainAudit
	}
	for _, r := range reports {
		for i := range r.Findings {
			r.Findings[i].ScanPass = scanPass
		}
	}

	// Projected before each merge, never after it: MergeFindings fills the
	// empty fields of a finding from a duplicate of another scanner.
	scoped := auth.IsScopedCaller(ctx)
	aggregate := func(reports []*ScanReport) *AggregatedReport {
		if scoped {
			reports = reportsForScopedReader(reports)
		}
		return AggregateReportsWithJobStatus(job.ID, job.ServerName, reports, job)
	}
	agg := aggregate(reports)
	agg.Pass1Complete = job.ScanPass == ScanPassSecurityScan && job.Status == ScanJobStatusCompleted
	agg.Pass2Complete = job.ScanPass == ScanPassSupplyChainAudit && job.Status == ScanJobStatusCompleted

	// If this is a Pass 1 job, try to find and merge companion Pass 2 results.
	// The companion is resolved via the lightweight scan-job index, so this does
	// NOT deserialize the full per-server scan history (MCP-2205).
	// A dry run schedules no Pass 2, so one that ran after it, or runs now,
	// belongs to a real scan.
	var companionPass2 *ScanJob
	if !job.DryRun && (job.ScanPass == ScanPassSecurityScan || job.ScanPass == 0) {
		if companionID := s.findCompanionPass2JobID(job); companionID != "" {
			pass2Reports, err := s.storage.ListScanReportsByJob(companionID)
			if err == nil {
				for _, r := range pass2Reports {
					for i := range r.Findings {
						r.Findings[i].ScanPass = ScanPassSupplyChainAudit
					}
				}
				allMerged := append(reports, pass2Reports...)
				allMerged = deduplicatePass2Findings(allMerged)
				agg = aggregate(allMerged)
				agg.Pass1Complete = true
				agg.Pass2Complete = true
			}
			// Load the companion Pass-2 job so its per-scanner statuses feed the
			// deep-scan descriptor (Spec 077 FR-008) — the heavy trivy /
			// supply-chain scanners run in Pass 2.
			if cj, cerr := s.storage.GetScanJob(companionID); cerr == nil {
				companionPass2 = cj
				if cj.Status == ScanJobStatusCompleted {
					includeScanJobTimestamp(agg, cj)
				}
			}
		}

		// Check if Pass 2 is running
		if activeJob := s.engine.GetActiveJob(job.ServerName); activeJob != nil && activeJob.ScanPass == ScanPassSupplyChainAudit {
			agg.Pass2Running = true
		}
	}

	// Attach scan context and scanner execution logs from job
	agg.ScanContext = job.ScanContext
	agg.ScannerStatuses = job.ScannerStatuses

	// Spec 077 US3 (FR-008): mirror the opt-in deep-scan availability descriptor
	// so the report page renders the informational banner. Considers this job and
	// its companion Pass-2 job (when the requested job is a Pass-1 job).
	// Informational only — never changes the verdict; nil (omitted) when deep
	// scan is off.
	agg.DeepScan = s.buildDeepScanDescriptor(job, companionPass2)

	if scoped {
		agg.withholdJobText()
	}
	return agg, nil
}

// findCompanionPass2JobID returns the ID of the Pass-2 (supply-chain audit) job
// that companions the given real Pass-1 job: the earliest completed Pass-2 job
// that started after it and is not a dry run. It reads the lightweight scan-job metadata index rather than
// the full job records, so its cost is independent of scan-output size and the
// report path no longer slows down as a server accrues scan history (MCP-2205).
// Returns "" when no companion exists.
func (s *Service) findCompanionPass2JobID(pass1 *ScanJob) string {
	metas, err := s.storage.ListScanJobMetas(pass1.ServerName)
	if err != nil {
		s.logger.Warn("failed to list scan job metadata for companion lookup",
			zap.String("server", pass1.ServerName),
			zap.Error(err),
		)
		return ""
	}

	var best *ScanJobMeta
	for _, m := range metas {
		if m.ScanPass != ScanPassSupplyChainAudit || m.Status != ScanJobStatusCompleted || m.DryRun {
			continue
		}
		if !m.StartedAt.After(pass1.StartedAt) {
			continue
		}
		if best == nil || m.StartedAt.Before(best.StartedAt) {
			best = m
		}
	}
	if best == nil {
		return ""
	}
	return best.ID
}

// deduplicatePass2Findings removes Pass 2 findings that duplicate Pass 1 findings.
// The dedup key is scanner + rule_id + title (not location, since paths may differ between passes).
func deduplicatePass2Findings(reports []*ScanReport) []*ScanReport {
	// Build a set of Pass 1 finding keys
	pass1Keys := make(map[string]struct{})
	for _, r := range reports {
		for _, f := range r.Findings {
			// A Pass-1 pass result (#2217) must not hide a Pass-2 failure.
			if f.ScanPass == ScanPassSecurityScan && !f.Informational {
				key := f.Scanner + "|" + f.RuleID + "|" + f.Title
				pass1Keys[key] = struct{}{}
			}
		}
	}

	// If no Pass 1 findings, nothing to deduplicate
	if len(pass1Keys) == 0 {
		return reports
	}

	// Filter Pass 2 findings, removing duplicates
	for _, r := range reports {
		filtered := r.Findings[:0]
		for _, f := range r.Findings {
			if f.ScanPass == ScanPassSupplyChainAudit {
				key := f.Scanner + "|" + f.RuleID + "|" + f.Title
				if _, dup := pass1Keys[key]; dup {
					continue // Skip Pass 2 finding that duplicates Pass 1
				}
			}
			filtered = append(filtered, f)
		}
		r.Findings = filtered
	}

	return reports
}

// findLatestPassJobs finds the latest Pass 1 and Pass 2 jobs for a server that
// may decide something about it: dry runs are skipped (LatestDecisionMetas).
// Returns (pass1Job, pass2Job, error). At least one must be non-nil on success.
func (s *Service) findLatestPassJobs(serverName string) (*ScanJob, *ScanJob, error) {
	// Read lightweight metadata rather than full job records so this scales with
	// neither scan-output size nor history depth: we deserialize at most the two
	// jobs we actually return (MCP-2205).
	metas, err := s.storage.ListScanJobMetas(serverName)
	if err != nil {
		// Surface the underlying I/O error so the caller can distinguish
		// transient failures from "no records found".
		return nil, nil, fmt.Errorf("list scan job metadata for %s: %w", serverName, err)
	}
	if len(metas) == 0 {
		return nil, nil, fmt.Errorf("%w: %s", errNoScans, serverName)
	}

	pass1Meta, pass2Meta := LatestDecisionMetas(metas, s.storage.GetScanJob)
	if pass1Meta == nil && pass2Meta == nil {
		return nil, nil, fmt.Errorf("%w: %s", errNoScans, serverName)
	}

	var pass1Job, pass2Job *ScanJob
	if pass1Meta != nil {
		if pass1Job, err = s.storage.GetScanJob(pass1Meta.ID); err != nil {
			return nil, nil, fmt.Errorf("load latest pass-1 job %s: %w", pass1Meta.ID, err)
		}
	}
	if pass2Meta != nil {
		if pass2Job, err = s.storage.GetScanJob(pass2Meta.ID); err != nil {
			return nil, nil, fmt.Errorf("load latest pass-2 job %s: %w", pass2Meta.ID, err)
		}
	}

	return pass1Job, pass2Job, nil
}

// CancelScan cancels a running scan for a server
func (s *Service) CancelScan(ctx context.Context, serverName string) error {
	return s.engine.CancelScan(serverName)
}

// --- Approval Flow ---

// ApproveServer approves a scanned server, storing the integrity baseline
func (s *Service) ApproveServer(ctx context.Context, serverName string, force bool, approvedBy string) error {
	return s.approveServerBlocks(ctx, serverName, force, approvedBy, nil, nil, 0)
}

// ApproveServerReviewed approves a scanned server bound to the review the
// caller showed (Spec 117 PR-2, #1566). expected maps tool name to the review
// fingerprint (current_hash) the operator saw; nil is an unbound (legacy)
// request and an empty map binds to the empty snapshot. blocks are the tools
// to keep disabled. The dangerous-scan gate runs first and keeps its message;
// a stale binding returns *toolreview.StaleToolReviewError unchanged, with
// nothing written and the server still quarantined.
func (s *Service) ApproveServerReviewed(ctx context.Context, serverName string, force bool, approvedBy string, blocks []string, expected map[string]string) error {
	return s.ApproveServerReviewedAt(ctx, serverName, force, approvedBy, blocks, expected, 0)
}

// ApproveServerReviewedAt is ApproveServerReviewed also bound to
// expectedIncarnation, the incarnation of the server the caller reviewed
// (Spec 116 FR-017). The two bindings are independent: a remove and re-add
// since the review fails with server_replaced (the replacement stays
// quarantined), changed definitions with the stale-review error. 0 binds to
// the incarnation current when the call starts.
func (s *Service) ApproveServerReviewedAt(ctx context.Context, serverName string, force bool, approvedBy string, blocks []string, expected map[string]string, expectedIncarnation int64) error {
	return s.approveServerBlocks(ctx, serverName, force, approvedBy, blocks, expected, expectedIncarnation)
}

// ApproveServerReviewedWithTitlesAt is ApproveServerReviewedAt that also
// approves the pending titles of the named tools (Spec 137 FR-012), in the
// same commit. It returns the number of tools whose titles were approved.
func (s *Service) ApproveServerReviewedWithTitlesAt(ctx context.Context, serverName string, force bool, approvedBy string, blocks []string, expected map[string]string, titles []string, expectedIncarnation int64) (int, error) {
	intent := &serverTitleIntent{titles: titles}
	err := s.approveServerBlocks(context.WithValue(ctx, titleIntentKey{}, intent), serverName, force, approvedBy, blocks, expected, expectedIncarnation)
	return intent.approved, err
}

func (s *Service) approveServerBlocks(ctx context.Context, serverName string, force bool, approvedBy string, blocks []string, expected map[string]string, expectedIncarnation int64) error {
	if len(blocks) == 0 {
		return s.approveServer(ctx, serverName, force, approvedBy, nil, expected, expectedIncarnation, nil)
	}
	approvalBlocks, err := toolApprovalBlocks(blocks, approvedBy)
	if err != nil {
		return err
	}
	return s.approveServer(ctx, serverName, force, approvedBy, approvalBlocks, expected, expectedIncarnation, nil)
}

// ApproveServerAt is ApproveServerWithBlocks (toolNames may be empty) bound
// to expectedIncarnation, the incarnation of the server the caller reviewed
// (Spec 116 FR-017). A remove and re-add since then fails it with
// server_replaced and leaves the replacement quarantined. 0 binds to the
// incarnation current when the call starts.
func (s *Service) ApproveServerAt(ctx context.Context, serverName string, force bool, approvedBy string, toolNames []string, expectedIncarnation int64) error {
	return s.approveServerBlocks(ctx, serverName, force, approvedBy, toolNames, nil, expectedIncarnation)
}

// ApproveServerWithBlocks approves a scanned server and atomically records the
// selected tool blocks with the integrity baseline before the server can be
// unquarantined.
func (s *Service) ApproveServerWithBlocks(ctx context.Context, serverName string, force bool, approvedBy string, toolNames []string) error {
	blocks, err := toolApprovalBlocks(toolNames, approvedBy)
	if err != nil {
		return err
	}
	return s.approveServer(ctx, serverName, force, approvedBy, blocks, nil, 0, nil)
}

// toolApprovalBlocks validates and deduplicates block names.
func toolApprovalBlocks(toolNames []string, approvedBy string) ([]ToolApprovalBlock, error) {
	seen := make(map[string]struct{}, len(toolNames))
	blocks := make([]ToolApprovalBlock, 0, len(toolNames))
	for _, name := range toolNames {
		if name == "" {
			return nil, fmt.Errorf("%w: empty tool name", ErrToolApprovalBlockNotFound)
		}
		if _, exists := seen[name]; exists {
			continue
		}
		seen[name] = struct{}{}
		blocks = append(blocks, ToolApprovalBlock{ToolName: name, ApprovedAt: time.Now().UTC(), ApprovedBy: approvedBy})
	}
	return blocks, nil
}

// approveServer is every scanner approval. admission is set for an automatic
// first admission only.
func (s *Service) approveServer(ctx context.Context, serverName string, force bool, approvedBy string, blocks []ToolApprovalBlock, expected map[string]string, expectedIncarnation int64, admission *admissionBinding) error {
	// Spec 116 FR-014: bind the approval to the server identity it reviews.
	binder, bound := s.unquarantiner.(ApprovalIncarnationBinder)
	var inc int64
	if bound {
		var err error
		if inc, err = binder.CaptureApprovalIncarnation(serverName, expectedIncarnation); err != nil {
			return err
		}
	}
	if admission != nil && inc != 0 && admission.job.Incarnation != inc {
		// Only a job that names no server identity gets here (inc is the
		// job's own otherwise).
		return fmt.Errorf("%w: scan %s is not bound to the current server %q", ErrAdmissionOutdated, admission.job.ID, serverName)
	}

	// Get latest scan report
	aggReport, err := s.scanReport(serverName, false)
	if err == nil && aggReport != nil && inc != 0 && !s.reportIsForIncarnation(aggReport, inc) {
		// A scan of an earlier server with this name (FR-014a): it does not
		// describe the server being approved.
		aggReport, err = nil, fmt.Errorf("scan results belong to a removed server")
	}
	if err != nil {
		if !force {
			return fmt.Errorf("no scan results found; run a scan first or use --force")
		}
	}

	// Block approval on blocking findings unless forced. Spec 077 FR-021: the
	// approval gate is PURELY tier-driven, mirroring the server verdict
	// (GetScanSummary) and the Approve modal exactly. isBlockingFinding is the SAME
	// predicate that drives the "dangerous" summary status, so the gate and the
	// verdict can never disagree: a server blocks the gate if and only if its
	// summary reads "dangerous".
	//
	// The former extra `Summary.Critical > 0` guard is intentionally gone (Codex
	// round-4 finding #3). It could reject an unforced approval on a Critical-
	// severity but NON-dangerous finding — e.g. a critical CVE, which the classifier
	// maps to threat_level "warnings" (supply-chain findings inform, they do not
	// gate), or a deep-scan/external finding — even though the very same summary and
	// verdict showed the server as non-dangerous. Gate and verdict then disagreed.
	// Under Spec 077's baseline-only, tier-driven model (FR-021, US3 FR-021 —
	// deep-scan/external findings inform but never gate) ONLY a HARD-tier baseline
	// finding blocks. Legacy/external/deep-scan findings carry no tier and never
	// gate, even at threat_level "dangerous"; they still surface in the summary as
	// warnings/info. isBlockingFinding is that single tier-driven predicate, so
	// the gate and the "dangerous" summary status stay consistent.
	if aggReport != nil && !force {
		blocking := 0
		for _, f := range aggReport.Findings {
			if isBlockingFinding(f) {
				blocking++
			}
		}
		if blocking > 0 {
			return fmt.Errorf("server has %d dangerous (hard-tier) finding(s); resolve them or use --force to approve anyway", blocking)
		}
	}

	// Create integrity baseline
	baseline := &IntegrityBaseline{
		ServerName: serverName,
		ApprovedAt: time.Now(),
		ApprovedBy: approvedBy,
	}

	// Get image digest if available
	if digest, err := s.docker.GetImageDigest(ctx, "mcpproxy-snapshot-"+serverName); err == nil {
		baseline.ImageDigest = digest
	}

	// Store report IDs
	if admission != nil {
		// The baseline names the scan that admitted the server, not the latest.
		reports, err := s.storage.ListScanReportsByJob(admission.job.ID)
		if err != nil {
			return fmt.Errorf("read the reports of scan %s: %w", admission.job.ID, err)
		}
		hasBaselineReport := false
		for _, r := range reports {
			if r.JobID != admission.job.ID || r.ServerName != serverName || r.Incarnation != inc || r.ID == "" {
				return fmt.Errorf("invalid report for admission scan %s", admission.job.ID)
			}
			hasBaselineReport = hasBaselineReport || r.ScannerID == inProcessTPAScannerID
			baseline.ScanReportIDs = append(baseline.ScanReportIDs, r.ID)
		}
		if !hasBaselineReport {
			return fmt.Errorf("missing built-in report for admission scan %s", admission.job.ID)
		}
	} else if aggReport != nil {
		for _, r := range aggReport.Reports {
			baseline.ScanReportIDs = append(baseline.ScanReportIDs, r.ID)
		}
	}

	titleIntent, _ := ctx.Value(titleIntentKey{}).(*serverTitleIntent)
	if titleIntent != nil && len(titleIntent.titles) > 0 {
		_, reviewed := s.unquarantiner.(ReviewedServerApprover)
		if _, ok := s.unquarantiner.(ServerTitleApprovalCommitter); !ok || !reviewed || !bound {
			return fmt.Errorf("title approval is not supported for server %q by this core", serverName)
		}
	}

	save := func() error { return s.storage.SaveIntegrityBaseline(baseline) }
	if len(blocks) > 0 {
		save = func() error { return s.storage.SaveIntegrityBaselineWithBlocks(baseline, blocks) }
	}
	// Spec 146 FR-009: an approval that carries expected_instructions_hash
	// approves the reviewed instructions in the same critical section, and is
	// refused whole when they changed. Without the hash they are untouched.
	if expInstr, ok := ExpectedInstructionsHash(ctx); ok {
		ib, has := s.unquarantiner.(InstructionsApprovalBinder)
		if !has {
			return fmt.Errorf("instructions-bound approval is not supported for server %q by this core", serverName)
		}
		if err := ib.CheckServerApprovalInstructions(serverName, expInstr); err != nil {
			return err
		}
		baseSave := save
		save = func() error {
			if err := ib.CheckServerApprovalInstructions(serverName, expInstr); err != nil {
				return err
			}
			if err := baseSave(); err != nil {
				return err
			}
			return ib.ApproveServerApprovalInstructionsHeld(serverName, expInstr, approvedBy)
		}
	} else if keeper, has := s.unquarantiner.(InstructionsReviewKeeper); has {
		baseSave := save
		save = func() error {
			if err := baseSave(); err != nil {
				return err
			}
			return keeper.KeepInstructionsReviewHeld(serverName)
		}
	}
	if approver, ok := s.unquarantiner.(ReviewedServerApprover); ok {
		return s.approveServerReviewed(ctx, approver, serverName, approvedBy, blocks, expected, save, bound, inc, admission)
	}
	if admission != nil {
		return fmt.Errorf("atomic scan admission unavailable for %q", serverName)
	}
	if expected != nil {
		// Never drop a binding silently: without the reviewed capability the
		// approval could not be checked against the review.
		return fmt.Errorf("review-bound approval is not supported for server %q by this core", serverName)
	}
	var saveErr error
	blockNames := make([]string, 0, len(blocks))
	for _, block := range blocks {
		blockNames = append(blockNames, block.ToolName)
	}
	switch committer := s.unquarantiner.(type) {
	case IncarnationServerApprovalCommitter:
		// Spec 117 PR-1 (FR-023) + Spec 116 FR-014: record the tool baseline
		// decision and commit the baseline (+ blocks) in the runtime's locked
		// section, only while the stored row still carries the reviewed
		// incarnation. A removal purges the baseline, blocks and the marker
		// under the same lock, so either this commit ran first (and was
		// purged) or it sees the replacement and records nothing.
		if bound {
			_, saveErr = committer.CommitServerApprovalAt(serverName, inc, blockNames, nil, approvedBy, save)
		} else {
			_, saveErr = committer.CommitServerApproval(serverName, blockNames, nil, approvedBy, save)
		}
	case ServerApprovalCommitter:
		// Spec 117 PR-1 (FR-023): both branches commit inside the runtime's
		// locked section, which first records the server's tool baseline
		// decision, also for an empty or blind review.
		_, saveErr = committer.CommitServerApproval(serverName, blockNames, nil, approvedBy, save)
	default:
		if locker, ok := s.unquarantiner.(ToolApprovalLocker); ok && len(blocks) > 0 {
			saveErr = locker.WithToolApprovalLock(serverName, save)
		} else {
			saveErr = save()
		}
	}
	if saveErr != nil {
		if errors.Is(saveErr, commitview.ErrServerReplaced) {
			return saveErr
		}
		return fmt.Errorf("failed to save integrity baseline: %w", saveErr)
	}
	if h := s.approvalHooks.afterBaselineBeforeUnquarantine; h != nil {
		h(serverName, inc)
	}
	if len(blocks) > 0 {
		if recorder, ok := s.unquarantiner.(ToolBlockRecorder); ok {
			toolNames := make([]string, 0, len(blocks))
			for _, block := range blocks {
				toolNames = append(toolNames, block.ToolName)
			}
			recorder.RecordToolBlocksForSecurityApproval(serverName, toolNames, approvedBy)
		}
	}

	// Actually unquarantine the server: clear the flag in storage, persist
	// config, trigger a tool (re)index, and emit the same events the normal
	// unquarantine path emits. This is the primary user-visible effect of
	// approval — without it, the server stays quarantined forever and the
	// approval is cosmetic.
	if s.unquarantiner != nil {
		unquarantine := s.unquarantiner.UnquarantineServer
		if bound {
			// One commit that expects the reviewed incarnation (FR-015).
			unquarantine = func(name string) error { return binder.UnquarantineServerAt(name, inc) }
		}
		if err := unquarantine(serverName); err != nil {
			if errors.Is(err, commitview.ErrServerReplaced) {
				s.logger.Info("Scanner approval not applied: the server was removed or replaced since it was reviewed",
					zap.String("server", serverName), zap.Int64("incarnation", inc))
				return &commitview.ServerReplacedError{Name: serverName}
			}
			// Report the error to the caller but keep the baseline we just
			// saved — the caller can retry via the normal unquarantine path.
			s.logger.Error("Failed to unquarantine server after approval",
				zap.String("server", serverName),
				zap.Error(err),
			)
			return fmt.Errorf("failed to unquarantine server %q after saving baseline: %w", serverName, err)
		}
	} else {
		s.logger.Warn("ApproveServer: no unquarantiner configured; server will not be unquarantined automatically",
			zap.String("server", serverName),
		)
	}

	s.logger.Info("Server approved after security scan",
		zap.String("server", serverName),
		zap.String("approved_by", approvedBy),
	)

	return nil
}

// approveServerReviewed is approveServer's Spec 117 PR-2 path: one locked
// commit section (validate, baseline marker, integrity baseline + blocks,
// promotion of the pending tools present, storage/config unquarantine), then
// the block audit events and the unlocked finish.
func (s *Service) approveServerReviewed(ctx context.Context, approver ReviewedServerApprover, serverName, approvedBy string, blocks []ToolApprovalBlock, expected map[string]string, save func() error, bound bool, inc int64, admission *admissionBinding) error {
	blockNames := make([]string, 0, len(blocks))
	for _, block := range blocks {
		blockNames = append(blockNames, block.ToolName)
	}
	var commitErr error
	titleIntent, _ := ctx.Value(titleIntentKey{}).(*serverTitleIntent)
	if admission != nil {
		ac, ok := approver.(ScanAdmissionCommitter)
		if !ok || !bound || titleIntent != nil {
			return fmt.Errorf("atomic scan admission unavailable for %q", serverName)
		}
		commitErr = ac.CommitScanAdmissionAt(serverName, inc, func() (func(), error) {
			return s.holdAdmission(admission)
		}, save)
	} else if tc, ok := approver.(ServerTitleApprovalCommitter); ok && titleIntent != nil && len(titleIntent.titles) > 0 {
		titleIntent.approved, commitErr = tc.CommitServerApprovalTitlesAt(serverName, inc, blockNames, expected, titleIntent.titles, approvedBy, save)
	} else if ic, ok := approver.(IncarnationServerApprovalCommitter); ok && bound {
		// Spec 116 FR-014 + Spec 117 FR-011: the incarnation is checked
		// first, under the approval lock, then the fingerprints.
		_, commitErr = ic.CommitServerApprovalAt(serverName, inc, blockNames, expected, approvedBy, save)
	} else {
		_, commitErr = approver.CommitServerApproval(serverName, blockNames, expected, approvedBy, save)
	}
	if err := commitErr; err != nil {
		if errors.Is(err, commitview.ErrServerReplaced) {
			s.logger.Info("Scanner approval not applied: the server was removed or replaced since it was reviewed",
				zap.String("server", serverName), zap.Int64("incarnation", inc))
			return &commitview.ServerReplacedError{Name: serverName}
		}
		var stale *toolreview.StaleToolReviewError
		if errors.As(err, &stale) {
			return stale
		}
		return fmt.Errorf("failed to save integrity baseline: %w", err)
	}
	if len(blocks) > 0 {
		if recorder, ok := s.unquarantiner.(ToolBlockRecorder); ok {
			recorder.RecordToolBlocksForSecurityApproval(serverName, blockNames, approvedBy)
		}
	}
	finish := approver.FinishServerApproval
	if f, ok := approver.(reviewedServerApprovalFinisher); ok {
		finish = func(name string) error { return f.FinishServerApprovalCtx(ctx, name) }
	}
	if err := finish(serverName); err != nil {
		s.logger.Error("Failed to finish server approval",
			zap.String("server", serverName), zap.Error(err))
		return fmt.Errorf("failed to finish approval of server %q: %w", serverName, err)
	}
	s.logger.Info("Server approved after security scan",
		zap.String("server", serverName),
		zap.String("approved_by", approvedBy),
		zap.Bool("review_bound", expected != nil),
	)
	return nil
}

// reportIsForIncarnation reports whether an aggregated report describes the
// server incarnation inc: its job carries inc, or carries none (a job saved
// before Spec 116 PR2, which can only belong to the current server because a
// removal purges every job of the name). A zero-incarnation job cannot be
// written AFTER a commit (review round 1): StartScan refuses a server the
// committed view does not know, and storage refuses an unbound job or report
// once a config commit exists, so a remove/re-add gap cannot mint one.
func (s *Service) reportIsForIncarnation(agg *AggregatedReport, inc int64) bool {
	if agg == nil || agg.JobID == "" {
		return true
	}
	job, err := s.storage.GetScanJob(agg.JobID)
	if err != nil || job == nil {
		return true
	}
	return job.Incarnation == 0 || job.Incarnation == inc
}

// RejectServer rejects a server, cleaning up all artifacts
func (s *Service) RejectServer(ctx context.Context, serverName string) error {
	// Delete scan reports
	if err := s.storage.DeleteServerScanReports(serverName); err != nil {
		s.logger.Warn("Failed to delete scan reports", zap.String("server", serverName), zap.Error(err))
	}

	// Delete scan jobs
	if err := s.storage.DeleteServerScanJobs(serverName); err != nil {
		s.logger.Warn("Failed to delete scan jobs", zap.String("server", serverName), zap.Error(err))
	}

	// Delete integrity baseline
	if err := s.storage.DeleteIntegrityBaseline(serverName); err != nil {
		s.logger.Warn("Failed to delete integrity baseline", zap.String("server", serverName), zap.Error(err))
	}

	// Remove snapshot image (best effort)
	_ = s.docker.RemoveImage(ctx, "mcpproxy-snapshot-"+serverName)

	s.logger.Info("Server rejected and artifacts cleaned up", zap.String("server", serverName))
	return nil
}

// --- Integrity ---

// HasApprovalBaseline also returns true when absence cannot be established.
// Both automatic scan launch and release must respect a prior approval.
func (s *Service) HasApprovalBaseline(serverName string) bool {
	return s.requireFirstAdmission(serverName) != nil
}

// CheckIntegrity verifies a server's runtime integrity against its baseline
func (s *Service) CheckIntegrity(ctx context.Context, serverName string) (*IntegrityCheckResult, error) {
	baseline, err := s.storage.GetIntegrityBaseline(serverName)
	if err != nil {
		return nil, fmt.Errorf("no integrity baseline for server %s: %w", serverName, err)
	}

	result := &IntegrityCheckResult{
		ServerName: serverName,
		CheckedAt:  time.Now(),
		Passed:     true,
	}

	// Check image digest
	if baseline.ImageDigest != "" {
		currentDigest, err := s.docker.GetImageDigest(ctx, "mcpproxy-snapshot-"+serverName)
		if err != nil {
			result.Passed = false
			result.Violations = append(result.Violations, IntegrityViolation{
				Type:    "digest_check_failed",
				Message: fmt.Sprintf("Failed to get image digest: %v", err),
			})
		} else if currentDigest != baseline.ImageDigest {
			result.Passed = false
			result.Violations = append(result.Violations, IntegrityViolation{
				Type:     "digest_mismatch",
				Message:  "Image digest does not match approved baseline",
				Expected: baseline.ImageDigest,
				Actual:   currentDigest,
			})
			s.emit().EmitSecurityIntegrityAlert(serverName, "digest_mismatch", "re-quarantine")
		}
	}

	return result, nil
}

// --- Overview ---

// GetSecurityOverview returns aggregated security statistics.
// Satisfies the httpapi.SecurityController interface.
func (s *Service) GetSecurityOverview(ctx context.Context) (*SecurityOverview, error) {
	return s.GetOverview(ctx)
}

// GetOverview returns aggregated security statistics
func (s *Service) GetOverview(ctx context.Context) (*SecurityOverview, error) {
	overview := &SecurityOverview{}

	// Count installed scanners. ScannersInstalled is the total number of
	// scanners the proxy holds an install record for; ScannersEnabled is the
	// subset the engine will actually run (status installed or configured). UI
	// uses ScannersEnabled to decide whether to show scan-trigger buttons.
	//
	// Both counts have to include the in-process baseline scanner
	// (tpa-descriptions), which is always installed+enabled and lives in the
	// in-memory registry — nothing persists it to BBolt until a Docker scanner
	// is installed. Counting storage alone reported 0/0 on a fresh install and
	// hid the web UI's "Scan All Servers" button on exactly the installs that
	// have never scanned anything.
	seen := make(map[string]bool)
	scanners, err := s.storage.ListScanners()
	if err == nil {
		overview.ScannersInstalled = len(scanners)
		for _, sc := range scanners {
			seen[sc.ID] = true
			if sc.Status == ScannerStatusInstalled || sc.Status == ScannerStatusConfigured {
				overview.ScannersEnabled++
			}
		}
	}
	// InProcessRunnableIDs resolves the predicate under the registry lock:
	// List() returns the live *ScannerPlugin records that UpdateStatus mutates,
	// so reading Status out here would race with a concurrent install/pull.
	for _, id := range s.registry.InProcessRunnableIDs() {
		if seen[id] {
			continue
		}
		overview.ScannersInstalled++
		overview.ScannersEnabled++
	}

	// Count scan jobs
	jobs, err := s.storage.ListScanJobs("")
	if err == nil {
		overview.TotalScans = len(jobs)
		serversScanned := make(map[string]bool)
		for _, j := range jobs {
			serversScanned[j.ServerName] = true
			if j.Status == ScanJobStatusRunning {
				overview.ActiveScans++
			}
			if overview.LastScanAt.IsZero() || j.StartedAt.After(overview.LastScanAt) {
				overview.LastScanAt = j.StartedAt
			}
		}
		overview.ServersScanned = len(serversScanned)
	}

	// Aggregate findings from all reports
	reports, err := s.storage.ListScanReports("")
	if err == nil {
		for _, r := range reports {
			for i, f := range r.Findings {
				if f.Informational {
					// The scanner said this is not a problem (#2217); the
					// overview counts issues.
					continue
				}
				switch f.Severity {
				case SeverityCritical:
					overview.FindingsBySeverity.Critical++
				case SeverityHigh:
					overview.FindingsBySeverity.High++
				case SeverityMedium:
					overview.FindingsBySeverity.Medium++
				case SeverityLow:
					overview.FindingsBySeverity.Low++
				case SeverityInfo:
					overview.FindingsBySeverity.Info++
				}
				overview.FindingsBySeverity.Total++

				// Classify threat level if not already set (stored findings may lack it)
				if f.ThreatLevel == "" {
					ClassifyThreat(&r.Findings[i])
					f = r.Findings[i]
				}
				switch f.ThreatLevel {
				case ThreatLevelDangerous:
					overview.FindingsBySeverity.Dangerous++
				case ThreatLevelWarning:
					overview.FindingsBySeverity.Warnings++
				case ThreatLevelInfo:
					overview.FindingsBySeverity.InfoLevel++
				}
			}
		}
	}

	// Check Docker availability
	overview.DockerAvailable = s.docker.IsDockerAvailable(ctx)

	// Spec 086 FR-019 / GH #938: report the live TPA signature corpus so an
	// operator can see which signatures are running, where they came from, and
	// how fresh they are — including a failed configured-bundle load.
	bundle := BundleStatus()
	overview.SignatureBundle = &bundle

	return overview, nil
}

// IntegrityCheckResult holds the result of an integrity check
type IntegrityCheckResult struct {
	ServerName string               `json:"server_name"`
	Passed     bool                 `json:"passed"`
	CheckedAt  time.Time            `json:"checked_at"`
	Violations []IntegrityViolation `json:"violations,omitempty"`
}

// IntegrityViolation describes a specific integrity check failure
type IntegrityViolation struct {
	Type     string `json:"type"`
	Message  string `json:"message"`
	Expected string `json:"expected,omitempty"`
	Actual   string `json:"actual,omitempty"`
}

// GetScanSummary returns a compact scan summary for a server (for the server list API).
// Returns nil if no scans have been run for this server.
// Considers both Pass 1 and Pass 2 results when computing status.
// A caller that is not an administrator gets no scanner error text.
func (s *Service) GetScanSummary(ctx context.Context, serverName string) *ScanSummary {
	summary := s.scanSummary(serverName)
	if auth.IsScopedCaller(ctx) {
		return summary.forScopedReader()
	}
	return summary
}

func (s *Service) scanSummary(serverName string) *ScanSummary {
	// The entry must belong to the server's current incarnation: a removed
	// server's entry is dropped by the purge observer only after the commit,
	// and a same-name re-add may already be live (review round 3).
	inc, _ := s.currentIncarnation(serverName)
	// Check cache first (avoids expensive BBolt reads for every server)
	s.summaryCacheMu.RLock()
	if cached, ok := s.summaryCache[serverName]; ok && s.summaryCacheInc[serverName] == inc {
		s.summaryCacheMu.RUnlock()
		return cached
	}
	// Sample the invalidation generation in the same critical section as the
	// miss. Everything below reads BBolt with no lock held, so this is the
	// token that lets cacheScanSummary tell "still current" from "a scan
	// started while I was computing".
	cacheGen := summaryCacheToken{gen: s.summaryCacheGen[serverName], inc: inc}
	s.summaryCacheMu.RUnlock()

	// Check for active scan (Pass 1 takes priority in status display)
	if active := s.engine.GetActiveJob(serverName); active != nil {
		// A dry run says nothing about the server, running or finished.
		if active.ScanPass == ScanPassSecurityScan && !active.DryRun {
			return &ScanSummary{
				RiskScore: 0,
				Status:    "scanning",
			}
		}
		// Pass 2 running in background: show results from Pass 1 if available
	}

	// Find latest Pass 1 and Pass 2 jobs
	pass1Job, pass2Job, err := s.findLatestPassJobs(serverName)
	if err != nil {
		// Spec 047: cache the negative result so untouched servers don't
		// re-trigger the full BoltDB.ListScanJobs scan on every poll.
		// Only cache the explicit "no scans found" sentinel — transient
		// I/O errors must retry on the next call.
		if errors.Is(err, errNoScans) {
			s.cacheScanSummary(serverName, nil, cacheGen)
		}
		return nil
	}

	// Use Pass 1 job as primary for timestamp
	primaryJob := pass1Job
	if primaryJob == nil {
		primaryJob = pass2Job
	}

	summary := &ScanSummary{
		LastScanAt: &primaryJob.StartedAt,
		Status:     "clean",
	}

	// Spec 077 US3 (FR-008): surface the opt-in deep-scan layer as a SEPARATE
	// informational dimension. This never influences Status — a failed or
	// unavailable deep scanner leaves the baseline verdict untouched. Always
	// present; reports enabled=false (+ any enabled-but-skipped Docker
	// scanners) while the layer is off.
	summary.DeepScan = s.buildDeepScanDescriptor(pass1Job, pass2Job)

	// Check if the primary job failed
	if primaryJob.Status == ScanJobStatusFailed {
		summary.Status = "failed"
		s.cacheScanSummary(serverName, summary, cacheGen)
		return summary
	}

	// Compute scanner coverage for the primary (security) scan pass. This drives
	// the "degraded" verdict below: a clean/low risk score is not trustworthy
	// when some scanners never ran (MCP-2401). If no scanner completed at all the
	// scan is a flat failure, not merely degraded.
	if len(primaryJob.ScannerStatuses) > 0 {
		for _, ss := range primaryJob.ScannerStatuses {
			summary.ScannersTotal++
			switch ss.Status {
			case ScanJobStatusCompleted:
				summary.ScannersRun++
			case ScanJobStatusFailed:
				summary.ScannersFailed++
			}
		}
		if summary.ScannersRun == 0 {
			summary.Status = "failed"
			s.cacheScanSummary(serverName, summary, cacheGen)
			return summary
		}
	}

	// Collect reports from both passes
	var allFindings []ScanFinding

	if pass1Job != nil {
		reports, err := s.storage.ListScanReportsByJob(pass1Job.ID)
		if err == nil {
			for _, r := range reports {
				allFindings = append(allFindings, r.Findings...)
			}
		}
	}

	if pass2Job != nil && pass2Job.Status == ScanJobStatusCompleted {
		reports, err := s.storage.ListScanReportsByJob(pass2Job.ID)
		if err == nil {
			for _, r := range reports {
				allFindings = append(allFindings, r.Findings...)
			}
		}
	}

	if len(allFindings) == 0 {
		if primaryJob.Status == ScanJobStatusCompleted {
			// Check if there are actually any reports
			reports, _ := s.storage.ListScanReportsByJob(primaryJob.ID)
			if len(reports) == 0 {
				summary.Status = "failed"
			}
			// Detect empty scans: scanners ran but had no files to analyze.
			// Without this, the server list shows "clean" when nothing was scanned.
			// Valid when: URL scan, tool_definitions_only, or tools were exported.
			if primaryJob.ScanContext != nil && primaryJob.ScanContext.TotalFiles == 0 &&
				primaryJob.ScanContext.SourceMethod != "url" &&
				primaryJob.ScanContext.SourceMethod != "tool_definitions_only" &&
				primaryJob.ScanContext.ToolsExported == 0 {
				summary.Status = "failed"
			}
		}
		s.cacheScanSummary(serverName, summary, cacheGen)
		return summary
	}

	// Re-classify findings that lack threat_level (legacy data)
	ClassifyAllFindings(allFindings)

	summary.RiskScore = CalculateRiskScore(allFindings)

	// Tier-driven, baseline-only bucketing + verdict (Spec 077 FR-014/FR-021).
	// deriveBaselineVerdict is SHARED with AggregateReports so the server-list
	// status and the report-page verdict can never disagree.
	verdict, counts := deriveBaselineVerdict(allFindings)
	summary.FindingCounts = &counts
	summary.Status = verdict

	// Cache for fast subsequent reads
	s.cacheScanSummary(serverName, summary, cacheGen)
	return summary
}

// isBlockingFinding reports whether a finding gates approval / drives a
// "dangerous" verdict under the Spec 077 two-tier model (FR-021, US3 FR-021).
// Blocking is PURELY tier-driven: a finding blocks if and only if it is a
// HARD-tier baseline finding. Only the in-process detect engine (the baseline
// scanner) sets Tier, and it emits Tier=="hard" exactly for the hard-tier
// checks. Every other producer carries no tier:
//
//   - Baseline SOFT findings carry Tier=="soft" — review-only, never block.
//   - Deep-scan / external / legacy findings (Docker scanners, imported SARIF,
//     supply-chain audits) carry no tier. Per US3 FR-021 these INFORM but do
//     NOT gate approval, so they never block regardless of threat_level. This
//     keeps the gate consistent with the baseline-only, tier-driven verdict:
//     a no-tier "dangerous" finding must not silently unquarantine-block a
//     server when the baseline itself is clean.
//
// This is the SAME predicate that drives the "dangerous" summary status
// (GetScanSummary) and the ApproveServer gate, so the two can never disagree.
func isBlockingFinding(f ScanFinding) bool {
	return f.Tier == TierHard
}

// deriveBaselineVerdict buckets findings by the Spec 077 tier-driven model and
// derives the baseline-only verdict (FR-014/FR-021). It is the SINGLE source of
// truth shared by GetScanSummary (server-list status) and AggregateReports
// (report-page verdict), so the two surfaces can never disagree.
//
// Bucketing: only a HARD baseline finding counts as dangerous
// (isBlockingFinding). A baseline soft finding (detect emits ThreatLevelWarning
// for soft-only) counts as a warning. Legacy/external/deep-scan findings carry
// no tier and therefore never count as dangerous (US3 FR-021 — they inform but
// do not gate); they surface at warning/info prominence by threat_level. A
// tierless finding at threat_level "dangerous" is bucketed as a WARNING: it
// informs without gating, and it must not rank BELOW a warning-level finding
// (the old bucketing dropped it into Info — an inversion).
//
// Verdict: derives SOLELY from baseline findings at every level — "dangerous"
// requires ≥1 hard-tier baseline finding, "warnings" requires ≥1 warning-level
// baseline (soft) finding, else "clean". Deep-scan/external/legacy findings are
// reported via FindingCounts and the DeepScan descriptor but never move it.
// Only the in-process detect engine sets Tier, so a non-empty Tier identifies a
// baseline finding.
func deriveBaselineVerdict(findings []ScanFinding) (string, FindingCounts) {
	counts := FindingCounts{Total: len(findings)}
	baselineWarnings := 0
	for _, f := range findings {
		switch {
		case isBlockingFinding(f):
			counts.Dangerous++
		case f.ThreatLevel == ThreatLevelWarning,
			f.Tier == "" && f.ThreatLevel == ThreatLevelDangerous:
			counts.Warning++
		default:
			counts.Info++
		}
		if f.Tier != "" && !isBlockingFinding(f) && f.ThreatLevel == ThreatLevelWarning {
			baselineWarnings++
		}
	}
	switch {
	case counts.Dangerous > 0:
		return "dangerous", counts
	case baselineWarnings > 0:
		return "warnings", counts
	default:
		return "clean", counts // baseline produced nothing above info level
	}
}

// ScanSummary is a compact representation of scan status for the server list.
type ScanSummary struct {
	LastScanAt    *time.Time     `json:"last_scan_at,omitempty"`
	RiskScore     int            `json:"risk_score"`
	Status        string         `json:"status"` // clean, warnings, dangerous, failed, not_scanned, scanning
	FindingCounts *FindingCounts `json:"finding_counts,omitempty"`
	// Scanner coverage for the primary (security) scan pass. Informational only.
	// Spec 077 US3 (FR-008/FR-014): Status is derived SOLELY from baseline
	// findings — a failed Docker deep scanner no longer downgrades a clean
	// verdict to "degraded"; that failure is surfaced via DeepScan instead.
	ScannersRun    int `json:"scanners_run"`
	ScannersFailed int `json:"scanners_failed"`
	ScannersTotal  int `json:"scanners_total"`
	// DeepScan is the opt-in heavy-layer availability descriptor (Spec 077
	// FR-008). It is a SEPARATE informational dimension and MUST NOT influence
	// Status. Always emitted on a computed summary: when deep scan is off (the
	// default) it reports enabled=false plus any enabled-but-skipped Docker
	// scanners, so the skip is observable (audit FIX 3a).
	DeepScan *DeepScanDescriptor `json:"deep_scan,omitempty"`
}

// DeepScanDescriptor reports the informational status of the opt-in "deep scan"
// layer (Docker-based scanners + source extraction) separately from the
// baseline verdict (Spec 077 FR-008, US3). A disabled, unavailable, or failed
// deep scan is surfaced here as a quiet note — it never downgrades an otherwise
// clean baseline to "degraded" and never gates approval (FR-007/FR-021).
//
// Invariant: when Enabled is false, Ran and Available are false and
// ScannersFailed is empty; SkippedScanners is only populated in that disabled
// state. The descriptor itself is ALWAYS emitted (audit FIX 3a), so a
// deep-scan-off scan observably reports enabled=false rather than omitting the
// field.
type DeepScanDescriptor struct {
	// Enabled reflects security.deep_scan.enabled (default false).
	Enabled bool `json:"enabled"`
	// Ran is true when at least one deep scanner executed this scan.
	Ran bool `json:"ran"`
	// Available is false when Docker/source-extraction/prereqs are unavailable.
	Available bool `json:"available"`
	// ScannersFailed lists per-scanner best-effort failures (informational).
	ScannersFailed []DeepScanScannerFailure `json:"scanners_failed,omitempty"`
	// SkippedScanners lists Docker scanners the user enabled that are being
	// skipped because deep scan is off (informational; disabled state only).
	SkippedScanners []string `json:"skipped_scanners,omitempty"`
}

// DeepScanScannerFailure names a single deep scanner that could not run and why.
// It is informational only and never affects the baseline verdict.
type DeepScanScannerFailure struct {
	ID     string `json:"id"`
	Reason string `json:"reason"`
}

// FindingCounts groups findings by user-facing threat level.
type FindingCounts struct {
	Dangerous int `json:"dangerous"`
	Warning   int `json:"warning"`
	Info      int `json:"info"`
	Total     int `json:"total"`
}

// invalidateScanSummaryCache removes a server's cached scan summary,
// forcing the next GetScanSummary call to recompute from storage. It also bumps
// the server's cache generation so any GetScanSummary already mid-flight — it
// read BBolt before this scan existed — cannot store its now-stale result on
// top of this invalidation.
func (s *Service) invalidateScanSummaryCache(serverName string) {
	s.summaryCacheMu.Lock()
	delete(s.summaryCache, serverName)
	delete(s.summaryCacheInc, serverName)
	s.summaryCacheGen[serverName]++
	s.summaryCacheMu.Unlock()
}

// summaryCacheToken is what GetScanSummary samples on a cache miss: the
// server's invalidation generation and the incarnation the summary is
// computed for.
type summaryCacheToken struct {
	gen uint64
	inc int64
}

// cacheScanSummary stores a computed scan summary in the cache. A nil summary
// is stored as a sentinel meaning "we already checked, this server has no
// scans" — used by spec 047 to avoid re-scanning the BBolt scan-job bucket on
// every poll for untouched servers.
//
// tok carries the generation sampled when the caller missed the cache and the
// incarnation the summary was computed for. If the server
// was invalidated since (a scan started, progressed or finished while this
// summary was being computed) the result describes a superseded state, so it is
// dropped rather than published: a resurrected pre-scan summary would report a
// stale "clean" verdict for a server that is being scanned right now, and
// quarantine_security's scan_server/get_scan_report hand that verdict straight
// to an agent.
func (s *Service) cacheScanSummary(serverName string, summary *ScanSummary, tok summaryCacheToken) {
	s.summaryCacheMu.Lock()
	defer s.summaryCacheMu.Unlock()
	if s.summaryCacheGen[serverName] != tok.gen {
		return
	}
	s.summaryCache[serverName] = summary
	s.summaryCacheInc[serverName] = tok.inc
}

// waitForConnection polls IsConnected until the server connects or the timeout expires.
func (s *Service) waitForConnection(serverName string, timeout time.Duration) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if s.serverInfo.IsConnected(serverName) {
			s.logger.Info("Server connected for scan",
				zap.String("server", serverName))
			return
		}
		time.Sleep(500 * time.Millisecond)
	}
	s.logger.Warn("Timed out waiting for server to connect for scan",
		zap.String("server", serverName),
		zap.Duration("timeout", timeout))
}

// toolExport is the outcome of one tool-definition export.
type toolExport struct {
	Count  int
	Names  []string
	Hashes map[string]string
	// Contracts holds the output-aware digest of every analysed contract
	// per tool name (live and divergent ingested), see
	// ScanContext.ToolContractDigests.
	Contracts map[string][]string
	At        time.Time
	// Err is set when the export must not be scanned at all: the tool
	// contracts discovery ingested could not be read (RT-06). A source-backed
	// scan would otherwise read whatever tools.json the source dir already
	// held — a stale or planted clean file — and return a clean verdict, so
	// the caller must abort the scan rather than continue without an export
	// (Sol r2 P1). A tools.json serialization or write failure is reported
	// the same way (Sol r3 P1).
	Err error
	// LiveErr is set when the live tools/list export failed and no ingested
	// contract was available to scan instead; nothing was written. The caller
	// may retry, but must not scan the source dir if it persists (Sol r3 P1).
	LiveErr error
	// Data is the exact tools.json document written, handed to the scan as
	// its immutable snapshot (ScanRequest.ToolDefinitions, Sol r4 P1).
	Data []byte
}

// applyTo records the export on the scan context.
func (e toolExport) applyTo(sc *ScanContext) {
	sc.ToolsExported, sc.ToolNames, sc.ToolHashes, sc.ToolsExportedAt = e.Count, e.Names, e.Hashes, e.At
	sc.ToolContractDigests = e.Contracts
}

// exportToolDefinitionsStamped runs exportToolDefinitions and also records the
// instant just before the definitions were read. Taking the stamp first means a
// definition change racing the read is judged not covered rather than covered.
func (s *Service) exportToolDefinitionsStamped(serverName, sourceDir string) toolExport {
	at := time.Now().UTC()
	e := s.exportToolDefinitionsFull(serverName, sourceDir)
	e.At = at
	return e
}

// exportToolDefinitions writes a tools.json file to the source directory
// so the Cisco MCP Scanner can analyze tool descriptions for poisoning attacks.
// Returns the number of tools exported and their sorted, de-duplicated names,
// so a scan records which definitions it actually saw.
func (s *Service) exportToolDefinitions(serverName, sourceDir string) (int, []string) {
	e := s.exportToolDefinitionsFull(serverName, sourceDir)
	return e.Count, e.Names
}

// exportToolDefinitionsFull is exportToolDefinitions plus the per-tool
// definition digests of what was written, so a scan can later be matched to
// the exact definitions it analysed.
func (s *Service) exportToolDefinitionsFull(serverName, sourceDir string) toolExport {
	live, liveErr := s.serverInfo.GetServerTools(serverName)
	if liveErr != nil {
		s.logger.Warn("Could not export live tool definitions for scanning",
			zap.String("server", serverName), zap.Error(liveErr))
		live = nil
	}

	// The contracts discovery ingested are read independently of the live
	// export (Sol r3 P1): an empty or failed live tools/list must not hide a
	// stored contract from the scan. Names/hashes describe the LIVE export
	// (what the scan coverage is matched against) when there is one;
	// diverging ingested contracts are scanned in addition.
	scanned, err := s.withDivergentIngestedContracts(serverName, live)
	if err != nil {
		// Fail closed (Sol r1 P2): without the ingested contracts the scan
		// would see only what the server chose to answer this time — the
		// RT-06 bypass. Export nothing so the scan errors out instead of
		// producing a verdict that could support admission.
		s.logger.Warn("Could not read the tool contracts discovery ingested; refusing to export a live-only tool list for scanning",
			zap.String("server", serverName), zap.Error(err))
		return toolExport{Err: fmt.Errorf("read the tool contracts discovery ingested for %s: %w", serverName, err)}
	}
	if liveErr != nil && len(scanned) == 0 {
		// Nothing to scan and the live export failed: leave the source dir
		// alone and let the caller retry or fail closed (Sol r3 P1).
		return toolExport{LiveErr: liveErr}
	}

	covered := live
	if len(covered) == 0 {
		// The live export is empty or failed but discovery ingested
		// contracts: those are what this scan analyses, so they are what it
		// covers (never an empty name list with a non-zero count, which would
		// read as a legacy whole-server coverage claim).
		covered = scanned
	}

	return s.writeToolExport(serverName, sourceDir, covered, scanned)
}

// exportStoredDefinitions is the export of a dry run: the current definition of
// every stored tool record, with no upstream call. A server with none, or a
// provider that cannot list them, gives an empty export.
func (s *Service) exportStoredDefinitions(serverName, sourceDir string) toolExport {
	at := time.Now().UTC()
	provider, ok := s.serverInfo.(currentToolContractsProvider)
	if !ok || sourceDir == "" {
		return toolExport{}
	}
	stored, err := provider.GetCurrentToolContracts(serverName)
	if err != nil {
		return toolExport{Err: fmt.Errorf("read the stored tool definitions of %s: %w", serverName, err)}
	}
	if len(stored) == 0 {
		return toolExport{}
	}
	e := s.writeToolExport(serverName, sourceDir, stored, stored)
	e.At = at
	return e
}

// writeToolExport writes scanned as the source dir's tools.json and describes
// the export; covered are the tools the scan's coverage is matched against.
func (s *Service) writeToolExport(serverName, sourceDir string, covered, scanned []map[string]interface{}) toolExport {
	// Always (re)write tools.json — also for an empty list — so a stale or
	// planted file already in a source dir is never what gets scanned
	// (Sol r3 P1). A write failure is fatal for the same reason.
	toolsData := map[string]interface{}{
		"tools": titleFreeToolDefinitions(scanned),
	}
	data, err := json.MarshalIndent(toolsData, "", "  ")
	if err != nil {
		return toolExport{Err: fmt.Errorf("serialize tool definitions for %s: %w", serverName, err)}
	}

	toolsPath := filepath.Join(sourceDir, "tools.json")
	if err := os.WriteFile(toolsPath, data, 0644); err != nil {
		s.logger.Warn("Failed to write tools.json for scanning",
			zap.String("server", serverName), zap.Error(err))
		return toolExport{Err: fmt.Errorf("write tool definitions for %s: %w", serverName, err)}
	}
	if len(covered) == 0 {
		return toolExport{Data: data}
	}
	s.logger.Info("Exported tool definitions for scanning",
		zap.String("server", serverName),
		zap.Int("tools", len(covered)),
		zap.Int("scanned_contracts", len(scanned)),
		zap.String("path", toolsPath),
	)
	return toolExport{
		Count: len(covered), Names: toolDefinitionNames(covered), Hashes: toolDefinitionHashes(covered),
		// Every analysed contract — not only the live list — is covered
		// (Sol r7 P2): an ingested contract the live response omitted or
		// answered differently was scanned too, so its findings apply.
		Contracts: ToolContractDigests(scanned),
		Data:      data,
	}
}

// ToolContractDigests maps each exported tool name to the sorted,
// de-duplicated hash.ToolContractDigest of every definition exported under
// that name.
func ToolContractDigests(tools []map[string]interface{}) map[string][]string {
	digests := make(map[string][]string, len(tools))
	for _, tool := range tools {
		name, _ := tool["name"].(string)
		if name == "" {
			continue
		}
		description, _ := tool["description"].(string)
		digest := hash.ToolContractDigest(description, normalizedScanJSON(tool["inputSchema"]), normalizedScanJSON(tool["outputSchema"]))
		if !slices.Contains(digests[name], digest) {
			digests[name] = append(digests[name], digest)
		}
	}
	if len(digests) == 0 {
		return nil
	}
	for name := range digests {
		sort.Strings(digests[name])
	}
	return digests
}

// withDivergentIngestedContracts returns the live export plus every contract
// discovery ingested for the server that the live export does not reproduce
// (same name, description and normalized input schema) — RT-06. Divergence
// means the server answered the scan's tools/list differently from the list
// the proxy approved or recorded, so the ingested contract is scanned too and
// the divergence is logged. A provider without the capability leaves the
// export unchanged; a lookup error is returned so the caller fails closed.
func (s *Service) withDivergentIngestedContracts(serverName string, live []map[string]interface{}) ([]map[string]interface{}, error) {
	provider, ok := s.serverInfo.(ingestedToolContractsProvider)
	if !ok {
		return live, nil
	}
	ingested, err := provider.GetIngestedToolContracts(serverName)
	if err != nil {
		return nil, fmt.Errorf("read ingested tool contracts for %s: %w", serverName, err)
	}
	if len(ingested) == 0 {
		return live, nil
	}
	seen := make(map[string]struct{}, len(live)+len(ingested))
	for _, tool := range live {
		seen[scanContractKey(tool)] = struct{}{}
	}
	out := live
	var divergent []string
	for _, tool := range ingested {
		key := scanContractKey(tool)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		if len(out) == len(live) {
			out = append(make([]map[string]interface{}, 0, len(live)+len(ingested)), live...)
		}
		out = append(out, tool)
		name, _ := tool["name"].(string)
		divergent = append(divergent, name)
	}
	if len(divergent) > 0 {
		sort.Strings(divergent)
		s.logger.Warn("Scan export diverges from the tool contracts discovery ingested; scanning the ingested contracts too",
			zap.String("server", serverName),
			zap.Strings("tools", divergent))
	}
	return out, nil
}

// scanSafetyHints is hash.SafetyHints of an exported annotation set.
func scanSafetyHints(annotations interface{}) string {
	if annotations == nil {
		return ""
	}
	var a config.ToolAnnotations
	raw, err := json.Marshal(annotations)
	if err != nil || json.Unmarshal(raw, &a) != nil {
		return ""
	}
	return hash.SafetyHints(a.ReadOnlyHint, a.DestructiveHint, a.IdempotentHint, a.OpenWorldHint)
}

// scanContractKey identifies a tool contract by name, description, safety hints and
// normalized input and output schemas — an output-schema-only divergence is
// a divergence too (Sol r1 P1), since the detector scans output schemas.
func scanContractKey(tool map[string]interface{}) string {
	name, _ := tool["name"].(string)
	description, _ := tool["description"].(string)
	return name + "\x00" + hash.ToolDefinitionDigest(description, normalizedScanJSON(tool["inputSchema"])) +
		"\x00" + normalizedScanJSON(tool["outputSchema"]) + "\x00" + scanSafetyHints(tool["annotations"])
}

// normalizedScanJSON renders an exported schema value as normalized JSON ("" when absent).
func normalizedScanJSON(value interface{}) string {
	switch v := value.(type) {
	case nil:
		return ""
	case string:
		return hash.NormalizeJSON(v)
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return ""
	}
	return hash.NormalizeJSON(string(raw))
}

// toolDefinitionHashes maps each exported tool name to the digest of its
// description and input schema (hash.ToolDefinitionDigest). A duplicate name
// keeps the first definition, matching what the scan reads first.
func toolDefinitionHashes(tools []map[string]interface{}) map[string]string {
	hashes := make(map[string]string, len(tools))
	for _, tool := range tools {
		name, _ := tool["name"].(string)
		if name == "" {
			continue
		}
		if _, dup := hashes[name]; dup {
			continue
		}
		description, _ := tool["description"].(string)
		schemaJSON := ""
		if schema := tool["inputSchema"]; schema != nil {
			if raw, err := json.Marshal(schema); err == nil {
				schemaJSON = string(raw)
			}
		}
		hashes[name] = hash.ToolDefinitionDigest(description, schemaJSON)
	}
	if len(hashes) == 0 {
		return nil
	}
	return hashes
}

// toolDefinitionNames returns the sorted, de-duplicated non-empty "name"
// values of exported tool definitions.
func toolDefinitionNames(tools []map[string]interface{}) []string {
	seen := make(map[string]struct{}, len(tools))
	names := make([]string, 0, len(tools))
	for _, tool := range tools {
		name, _ := tool["name"].(string)
		if name == "" {
			continue
		}
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// pruneOldScans removes old scan jobs and reports beyond MaxScansPerServer
func (s *Service) pruneOldScans(serverName string) {
	jobs, err := s.storage.ListScanJobs(serverName)
	if err != nil || len(jobs) <= MaxScansPerServer {
		return
	}

	// Sort by start time descending (newest first)
	sort.Slice(jobs, func(i, j int) bool {
		return jobs[i].StartedAt.After(jobs[j].StartedAt)
	})

	// Dry runs never push out the scan the server's verdict rests on (Spec 137
	// FR-010): the newest real job of each pass is kept.
	keep := make(map[string]bool, 2)
	seenPass := make(map[bool]bool, 2)
	for _, job := range jobs {
		deep := job.ScanPass == ScanPassSupplyChainAudit
		if !job.DryRun && !seenPass[deep] {
			seenPass[deep], keep[job.ID] = true, true
		}
	}

	// Delete the oldest jobs beyond the limit
	excess := len(jobs) - MaxScansPerServer
	for i := len(jobs) - 1; i >= 0 && excess > 0; i-- {
		if keep[jobs[i].ID] {
			continue
		}
		excess--
		// Delete associated reports
		reports, _ := s.storage.ListScanReportsByJob(jobs[i].ID)
		for _, r := range reports {
			_ = s.storage.DeleteScanReport(r.ID)
		}
		_ = s.storage.DeleteScanJob(jobs[i].ID)
	}

	s.logger.Debug("Pruned old scans",
		zap.String("server", serverName),
		zap.Int("deleted", len(jobs)-MaxScansPerServer),
		zap.Int("kept", MaxScansPerServer),
	)
}

// --- Batch Scan (Scan All) ---

// ScanAll starts scanning all eligible servers using the worker pool.
// Disabled servers are skipped with a reason.
func (s *Service) ScanAll(ctx context.Context, servers []ServerStatus, scannerIDs []string) (*QueueProgress, error) {
	scanFunc := func(ctx context.Context, serverName string) (*ScanJob, error) {
		return s.StartScan(ctx, serverName, false, scannerIDs, "")
	}
	return s.queue.StartScanAll(servers, scanFunc)
}

// GetQueueProgress returns the current batch scan progress
func (s *Service) GetQueueProgress() *QueueProgress {
	return s.queue.GetProgress()
}

// CancelAllScans cancels the current batch scan
func (s *Service) CancelAllScans() error {
	return s.queue.CancelAll()
}

// IsQueueRunning returns true if a batch scan is in progress
func (s *Service) IsQueueRunning() bool {
	return s.queue.IsRunning()
}

// GetScanJobSummary is the terminal ScanSummary of ONE specific job, read by
// its ID: the status and findings of that job alone, never the server-wide
// latest summary, which another scan of the same server (a manual scan, an
// admission scan) may have displaced or still be running. Nil when the job does
// not exist, belongs to another server or to an incarnation other than the
// server's current one, or has not reached a terminal state. A failed or
// cancelled job, or one without any usable scanner report, reports "failed".
func (s *Service) GetScanJobSummary(_ context.Context, serverName, jobID string) *ScanSummary {
	if jobID == "" {
		return nil
	}
	job, err := s.storage.GetScanJob(jobID)
	if err != nil || job == nil || job.ServerName != serverName {
		return nil
	}
	if !s.incarnationIsCurrent(serverName, job.Incarnation) {
		return nil
	}
	started := job.StartedAt
	summary := &ScanSummary{LastScanAt: &started, Status: "clean"}
	switch job.Status {
	case ScanJobStatusCompleted:
	case ScanJobStatusFailed, ScanJobStatusCancelled:
		summary.Status = "failed"
		return summary
	default:
		return nil
	}
	for _, ss := range job.ScannerStatuses {
		summary.ScannersTotal++
		switch ss.Status {
		case ScanJobStatusCompleted:
			summary.ScannersRun++
		case ScanJobStatusFailed:
			summary.ScannersFailed++
		}
	}
	if summary.ScannersTotal > 0 && summary.ScannersRun == 0 {
		summary.Status = "failed"
		return summary
	}
	reports, err := s.storage.ListScanReportsByJob(job.ID)
	if err != nil || len(reports) == 0 {
		summary.Status = "failed"
		return summary
	}
	var findings []ScanFinding
	for _, r := range reports {
		findings = append(findings, r.Findings...)
	}
	if len(findings) == 0 {
		return summary
	}
	ClassifyAllFindings(findings)
	summary.RiskScore = CalculateRiskScore(findings)
	verdict, counts := deriveBaselineVerdict(findings)
	summary.FindingCounts = &counts
	summary.Status = verdict
	return summary
}
