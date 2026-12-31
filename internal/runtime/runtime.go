package runtime

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/cache"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/clientaddr"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/clientidentity"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/commitview"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/connect"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/diagnostics"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/experiments"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/health"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/index"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/management"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/oauth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/registries"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/reqcontext"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime/configsvc"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime/stateview"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime/supervisor"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/secret"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/security"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/security/scanner"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/server/tokens"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/services"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/shellwrap"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/shutdown"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/stringutil"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/telemetry"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/tokenseal"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/toolsig"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/truncate"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/updatecheck"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/core"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/limiter"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/managed"
	upstreamtypes "github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/types"
)

// Status captures high-level state for API consumers.
type Status struct {
	Phase         Phase                  `json:"phase"`
	Message       string                 `json:"message"`
	UpstreamStats map[string]interface{} `json:"upstream_stats"`
	ToolsIndexed  int                    `json:"tools_indexed"`
	LastUpdated   time.Time              `json:"last_updated"`
}

// Runtime owns the non-HTTP lifecycle for the proxy process.
type Runtime struct {
	// Deprecated: Use configSvc.Current() instead. Will be removed in Phase 5.
	cfg     *config.Config
	cfgPath string
	logger  *zap.Logger

	// ConfigService provides lock-free snapshot-based config reads
	configSvc *configsvc.Service

	mu      sync.RWMutex
	running bool

	// lastToolCount is the most recent SUCCESSFUL index document count, used by
	// GetToolCount when the index cannot answer. See the note there: the
	// upstream tool-count cache is not a usable fallback, so a stale-but-true
	// value beats falling through to a structural zero.
	lastToolCount atomic.Int64

	// desiredCfg is the configuration as it stands ON DISK — what the next
	// start will use. It differs from r.cfg only while a restart-gated field
	// (listen, routing_mode, data_dir, api_key, tls, the HTTP deadlines) has
	// been saved but deliberately not adopted in memory.
	//
	// It exists because every read-modify-write caller — PATCH /api/v1/config,
	// the Settings page, the tray, any REST client — has to merge its change
	// onto SOMETHING, and merging onto the live config silently reverted the
	// pending value on the next save: the operator switched to Direct, then
	// changed any other setting, and their routing choice vanished with no
	// warning. Guarded by r.mu.
	desiredCfg *config.Config

	// servedRoutingMode is the mode /mcp actually bound at startup
	// (server.go → GetMCPServerForMode). Recorded rather than derived: the
	// file-watcher reload path adopts a hand-edited routing_mode into r.cfg,
	// after which reading the mode from the config would name a surface /mcp
	// is not serving. Empty until the server binds (stdio/tests). Guarded by
	// r.mu.
	servedRoutingMode string

	// configCommitMu serializes whole config-commit operations against each
	// other. ApplyConfig (API path) and ReloadConfiguration (disk-reload path,
	// incl. the fsnotify watcher) each update TWO stores that must stay in
	// sync — configSvc (snapshot/subscribers) and the legacy r.cfg/live
	// components — but they do so under r.mu in different orders and release
	// r.mu between the two stores. Without a wider lock, a watcher reload of
	// config A can interleave with an API apply of B and leave r.cfg=A while
	// configSvc=B persistently (PR #857 review). This mutex is held across the
	// entire load→validate→commit sequence in both paths so they can never
	// interleave. Lock ordering: acquire configCommitMu OUTSIDE r.mu — never
	// take configCommitMu while holding r.mu. configSvc updates only notify
	// subscribers over buffered channels (no synchronous re-entry into the
	// runtime), so there is no callback deadlock.
	configCommitMu sync.Mutex

	// Spec 116 test probes and seams (commit_testhooks.go).
	commitWaitState
	// Spec 116 commit bookkeeping (commit.go).
	commitState
	// purgeObserverState: Spec 116 PR2 purge observers (commit_purge.go).
	purgeObserverState
	// toolDefinitionsObserverState: Spec 118 observers of a post-baseline
	// tool-inventory change (tool_definitions_observer.go).
	toolDefinitionsObserverState

	// Config-watcher self-write suppression (config_watcher.go): marshaled
	// bytes of the configs mcpproxy itself recently saved to disk. Needed on
	// top of the snapshot comparison because a restart-required ApplyConfig
	// saves the new config to disk while intentionally leaving memory on the
	// old one (requires_restart contract) — the snapshot alone can't identify
	// that write as ours. A bounded set rather than a single slot: back-to-back
	// ApplyConfig saves must not evict each other's still-pending markers
	// before the watcher debounce fires (PR #857 round-7 race).
	selfWriteMu      sync.Mutex
	recentSelfWrites []selfWriteEntry

	// fileBudgetSeen is the context budget last seen in the config file while
	// the environment overrides it (noteFileBudget).
	fileBudgetSeen atomic.Pointer[int]

	// preFixReported holds the servers the "predate the config-load admission
	// gate" advisory has already named in this process, so the gate passes at
	// startup and on every later publish do not repeat it.
	preFixMu       sync.Mutex
	preFixReported map[string]struct{}

	// bootKnownServers is the set of servers config.db held the first time
	// the admission gate read it in this process (RC-UPG-001). Only those can
	// carry a stale record from an older release; a server added while this
	// process runs is saved to config.db before its config is published, so
	// the gate must not read it as "known but never approved".
	bootKnownOnce    sync.Once
	bootKnownServers map[string]struct{}

	statusMu sync.RWMutex
	status   Status
	statusCh chan Status

	phaseMachine *phaseMachine

	eventMu   sync.RWMutex
	eventSubs map[chan Event]struct{}
	// internalEventSubs receive detector-only fields used by ActivityService.
	// Ordinary subscribers, including SSE, receive a sanitized copy.
	internalEventSubs map[chan Event]struct{}

	storageManager  *storage.Manager
	indexManager    *index.Manager
	upstreamManager *upstream.Manager
	cacheManager    *cache.Manager
	// popularityProvider is the Spec 110 catalog popularity signal's
	// bbolt-backed GitHub-stars provider, installed process-wide via
	// registries.SetPopularityProvider unconditionally at startup — the
	// FR-011 kill switch is read INSIDE the provider constructor, so this is
	// never nil, it just starts no workers when disabled. io.Closer so this
	// file never needs to name the unexported provider type.
	popularityProvider io.Closer
	// promptsRefresh debounces upstream prompts/list_changed notifications into a
	// single RefreshPrompts fan-out (F13). Nil until lifecycle registration.
	promptsRefresh *promptsRefreshDebouncer
	// resourcesRefresh debounces upstream resources/list_changed (Spec 139
	// FR-025); built on first use.
	resourcesRefresh     *promptsRefreshDebouncer
	resourcesRefreshOnce sync.Once
	// resourcesRefresher is the MCP layer's coalesced rebuild request
	// (SetResourcesRefresher); nil until the MCP layer is built.
	resourcesRefresher atomic.Pointer[func()]
	// truncator is swapped on config hot-reload (tool_response_limit) while the
	// MCP serving path reads it via Truncator(). An atomic.Pointer makes the
	// swap/read race-free (#861) and independent of r.mu, so the accessor stays
	// lock-free on the hot path and composes with the config commit serialization.
	truncator      atomic.Pointer[truncate.Truncator]
	sigCache       *toolsig.Cache                  // Spec 085 FR-008: single process-wide signature cache (indexing warms, MCP reads)
	secretResolver atomic.Pointer[secret.Resolver] // swapped on secret_file_dirs hot reload
	tokenizer      tokens.Tokenizer

	// tokenSavingsCache holds the last tokenized savings estimate and
	// tokenSavingsKey the inputs it was computed from (CalculateTokenSavings).
	tokenSavingsMu    sync.Mutex
	tokenSavingsCache *tokens.TokenSavingsMetrics
	tokenSavingsKey   string
	refreshManager    *oauth.RefreshManager // Proactive OAuth token refresh
	updateChecker     *updatecheck.Checker  // Background version checking
	telemetryService  *telemetry.Service    // Anonymous usage telemetry (Spec 036)
	// starterClassifier decides starter-ness of a (server, incarnation) for the
	// schema-17 completion counters (Spec 126 FR-037). nil: the default, which
	// answers false. See upstream_outcome.go.
	starterClassifier atomic.Pointer[starterClassifierHolder]
	// successScopeReached caches the success_scope_ever ordinal this process
	// has persisted, so RecordUpstreamOutcome skips the store once reached.
	successScopeReached atomic.Uint32

	// bundleRefresher is the TPA bundle refresh scheduler (Spec 087 / Spec 101
	// US3 B19), registered by the server and started in
	// StartBackgroundInitialization. Close stops and joins it before
	// storageManager.StopAsync. Guarded by r.mu.
	bundleRefresher bundleRefresherLifecycle
	// closeOrderHook, when non-nil, is called with a step name at the ordered
	// points of Close ("bundle_refresher_stopped", "storage_stop_async") so a
	// test can assert the shutdown order. Test seam only.
	closeOrderHook func(step string)

	// Spec 080 (US3): pre-churn snapshot. prechurnStore owns the BBolt
	// shutdown marker + last_error_code record; previousShutdown is the
	// outcome of the PREVIOUS process instance, derived exactly once in New
	// when the marker is armed (FR-010/FR-011) and handed to the telemetry
	// service in SetTelemetry.
	prechurnStore    telemetry.PreChurnStore
	previousShutdown string
	// managementService is the unified lifecycle/diagnostics service. It is
	// installed after New (SetManagementService) because the service is built
	// on top of the Runtime, not because the type has to be erased: the
	// management package does not import runtime, so the field carries the
	// real interface and every consumer gets a compile-time contract. It is an
	// atomic.Pointer because the servers.changed coalescer and the attention
	// subscriber start in New and read it from their own goroutines, while the
	// server installs it later on the startup goroutine (a plain field raced
	// under -race once a publish landed before SetManagementService). Read it
	// through GetManagementService.
	managementService atomic.Pointer[management.Service]
	activityService   *ActivityService // Activity logging service

	// rejectionMetric counts a concurrency shed SYNCHRONOUSLY at the rejection
	// site (spec 093 FR-013). Installed by the observability bridge. It is
	// deliberately not driven off the event bus: the bus drops events when a
	// subscriber falls behind, and a rejection burst — the one moment the
	// counter matters — is exactly when that happens.
	rejectionMetric atomic.Pointer[RejectionMetricSink]

	// requestSessionFacts resolves the work session, owning user and run name
	// of a request from its context (Spec 124). Installed by the server, which
	// owns the request-level resolution; used by rows the runtime writes
	// itself.
	requestSessionFacts atomic.Pointer[RequestSessionFacts]

	// workSessions derives a unit of USER WORK from the churn of transport
	// sessions underneath it (Spec 082).
	workSessions     *WorkSessionTracker
	workSessionsOnce sync.Once

	// Spec 047: coalesces servers.changed bursts and embeds the server list +
	// stats payload so SSE subscribers can update without a follow-up
	// GET /api/v1/servers.
	coalescer *serversChangedCoalescer

	// Spec 077 US4 (MCP-2207): debounces the per-scanner security-scan
	// lifecycle storm into one settled event per server per scan.
	scanNotify *scanNotifyDebouncer

	// Spec 109 FR-001: the one needs-attention list every surface reads.
	// Recomputes (debounced) on servers.changed and on a threshold timer for
	// time-based items (FR-002).
	attention *attentionSubscriber

	// Phase 6: Supervisor for state reconciliation (lock-free reads via StateView)
	supervisor *supervisor.Supervisor

	// skills is the Spec 125 skills catalog state (skills_catalog.go).
	skills skillsCatalogState

	// instructions is the Spec 146 capture state (upstream instructions).
	instructions instructionsState

	// Tool discovery deduplication: tracks servers with in-progress reactive discovery
	// Key: serverName, Value: struct{} (presence indicates discovery in progress)
	discoveryInProgress sync.Map
	// discoveryRerunPending records a discovery trigger (connect or
	// tools/list_changed) that arrived while a discovery for the same server
	// was in flight; the in-flight owner runs one follow-up for it instead of
	// the trigger being dropped (Sol r3 P2). Key: serverName.
	discoveryRerunPending sync.Map
	// coalescedDiscoveryContinuationDelay overrides the delay before a
	// deferred coalesced-discovery continuation runs (tests only; zero means
	// defaultCoalescedDiscoveryContinuationDelay). Set before any discovery.
	coalescedDiscoveryContinuationDelay time.Duration
	// coalescedDiscoveryContinuationGate, when non-nil, replaces the delay:
	// a deferred continuation waits until the channel is closed (tests only,
	// so assertions about the capped owner cannot race the continuation).
	coalescedDiscoveryContinuationGate chan struct{}
	// notificationDiscoverHook replaces DiscoverAndIndexToolsForServer for
	// notification-triggered discovery runs (tests only).
	notificationDiscoverHook func(ctx context.Context, serverName string) error
	// connectDiscoverHook replaces DiscoverAndIndexToolsForServer for
	// connect-owned discovery runs (onServerConnectedDiscovery). Tests only.
	connectDiscoverHook func(ctx context.Context, serverName string) error

	// toolApprovalLocks serializes every read-modify-write of one server's
	// tool-approval records (UX-02): discovery passes (checkToolApprovals),
	// operator approve/block/toggle, server-approval baseline promotion, the
	// quarantine flip and the scanner's baseline+blocks write. Key: server
	// name, value: *toolApprovalServerLock (the mutex plus the Spec 117
	// PR-3 capture-order state it guards). See lockToolApprovals.
	toolApprovalLocks sync.Map

	// titleGate is the process-local observation and suppression state of
	// tool titles (Spec 137 FR-008, FR-010b). Zero value is ready.
	titleGate titleGateState

	// toolApprovalReadHook, when set (tests only), runs inside
	// checkToolApprovals right after each approval record is read, so tests
	// can pause a pass mid-flight and drive interleavings deterministically.
	toolApprovalReadHook func(serverName, toolName string)

	// Last-good tool snapshots per server used to avoid transient tool loss during
	// global discovery races/restarts.
	lastGoodToolsMu sync.RWMutex
	lastGoodTools   map[string][]*config.ToolMetadata
	// lastCaptureAt (guarded by lastGoodToolsMu) records when each server's
	// toolset was last captured, for the review payload's fresh-capture proof.
	lastCaptureAt map[string]time.Time
	// lastGoodPurgeSeq (guarded by lastGoodToolsMu) counts the removal purges
	// of each server's last-good snapshot (Spec 116 PR2 review round 3). A
	// local reindex reads it together with the snapshot and re-checks it under
	// the approval lock — the lock the purge runs under — so a snapshot
	// selected before a remove and re-add is never applied to the replacement.
	lastGoodPurgeSeq map[string]uint64
	// lastGoodGen (guarded by lastGoodToolsMu) is the Spec 116 commit
	// generation of the instance each last-good snapshot was listed from
	// (PR3, FR-021b). A local reindex hands it to the final D15 check, so a
	// snapshot from an instance an endpoint change superseded is never
	// reapplied; the caller re-lists the current instance instead.
	lastGoodGen map[string]int64
	// lastGoodCapture (guarded by lastGoodToolsMu) is the capture each
	// last-good snapshot came from (Spec 117 PR-3, FR-037): a snapshot is
	// replaced only by a newer-or-equal capture, and operator reconciliation
	// re-applies it only while that capture is still current.
	lastGoodCapture map[string]managed.InventoryCapture
	// pruneAfterSnapshot is a test hook run after the prune snapshot.
	pruneAfterSnapshot func(toolName string)
	// captureSnapLocks holds a reference-counted *sync.RWMutex per server
	// (lockCaptureSnap / rlockCaptureSnap), guarded by captureSnapLocksMu.
	// Entries are removed once no holder or waiter remains so removed or
	// transient servers do not leak map entries. It makes "records persisted +
	// pruned + stamp published" one unit for readers: a capture holds the
	// server's write lock for all of it, a review holds its read lock while it
	// reads records and live state. The lock is per server so one server's long
	// pass never blocks another's.
	captureSnapLocksMu sync.Mutex
	captureSnapLocks   map[string]*captureSnapLockEntry
	// inflightInventories (guarded by inflightInventoryMu) holds, per server,
	// the peer-context projection of the inventory a discovery pass is
	// applying right now (registerInflightInventory). A pass publishes its
	// tools to the StateView only at its end, and with per-server capture
	// locks two servers' passes overlap; collectPeerToolMetadata overlays
	// these entries so the TPA shadowing/clone check of one pass sees a peer's
	// not-yet-published tools. Each pass registers before its approval scan
	// and unregisters when applyInventoryGuarded returns (after its publish),
	// so of two overlapping passes at least the later-scanning one sees the
	// other's new tools: a same-name near-duplicate added on two servers at
	// once is held on the second, as it was when every pass was serialized.
	// inflightInventoryMu is a leaf lock: nothing else is taken under it.
	inflightInventoryMu sync.Mutex
	inflightInventories map[string]*inflightInventory
	// sigReconcileMu serializes reconcileSignatureCache (index enumeration
	// through RetainHashes) with warmSignatureCache. Without it a reconcile
	// that enumerated the index before another server's pass indexed and
	// warmed hash H would evict H afterwards, and nothing re-warms it until
	// that server's next pass. Lock order: a server's approval lock (warm runs
	// under it) -> sigReconcileMu -> the index manager's and cache's own
	// locks; nothing taken under sigReconcileMu calls back into the runtime.
	sigReconcileMu sync.Mutex
	// reviewAfterRecords is a test hook run after GetServerReview lists records.
	reviewAfterRecords func()
	// captureAfterPrune is a test hook run after a capture persisted and
	// pruned records, before it publishes the stamp.
	captureAfterPrune func()
	// discoveryAfterPublish is a test hook run after normal discovery published
	// live state but before approval records are updated.
	discoveryAfterPublish func()
	// localReindexAfterSnapshot is a test hook run by the local-snapshot
	// reindex paths right after they selected their snapshot (lock held).
	localReindexAfterSnapshot func()
	// replayAfterOriginalRead is a test hook run by ReplayToolCall right after
	// it read the original call record (Spec 116 PR2 review round 5).
	replayAfterOriginalRead func()

	// legacyStampBeforeWrite is a test-only interleaving seam for
	// stampRemainingLegacyToolApprovals (Spec 105 FR-009, astra r1 P4): when
	// set, it runs between the sweep's listing of a server's unstamped
	// pre-105 records and the stamp write, so a test can land an operator
	// write in that window and assert it survives. Nil in production.
	legacyStampBeforeWrite func()

	// quarantinedCaptureBeforePersist is a test-only interleaving seam for the
	// inspection capture's final current-connection validation. It lets the
	// regression suite replace a client after tools/list but before any approval
	// record is written. Nil in production.
	quarantinedCaptureBeforePersist func()
	// quarantinedCaptureDuringPersist runs inside the manager/client
	// linearization region immediately before review records are stored. It is
	// test-only and nil in production.
	quarantinedCaptureDuringPersist func()
	// skipQuarantinedContractVerify turns off the connect/list_changed-time
	// contract verification of quarantined servers (RT-05). Test-only, for
	// suites that count a quarantined upstream's tools/list calls and must
	// see only the explicit inspection capture's. Set before
	// StartBackgroundInitialization; false in production.
	skipQuarantinedContractVerify bool

	// consultStampBeforeWrite is the same kind of seam for
	// stampConsultedLegacySibling (astra r2 C1): when set, it runs between
	// the consult's read of the collapsed sibling record and its stamp
	// write. Nil in production.
	consultStampBeforeWrite func()

	// Profiles v2 (Spec 057, T1): tracks the last-synced effective server set per
	// profile so a config reload can rebuild only the profiles whose membership
	// actually changed and drop profiles removed from config. Guards the
	// per-profile Bleve index reconciliation (internal/runtime/profile_index.go).
	profileIndexMu    sync.Mutex
	profileMembership map[string][]string

	// Tracks servers whose per-profile purge failed so a subsequent orphan
	// cleanup sweep retries purging leftover profile copies even after the
	// server's shared-index documents have already been deleted (issue #2498).
	pendingProfilePurgesMu sync.Mutex
	pendingProfilePurges   map[string]struct{}

	// Schema v3 (telemetry): time-cached Docker daemon availability. The
	// probe has a 2s `docker info` cost, so we don't want to run it on every
	// heartbeat — but we also can't memoize it for the whole process lifetime:
	// users often install or launch Docker Desktop after mcpproxy starts, and
	// we want the next heartbeat to pick up the change. Cache semantics:
	//   - Fresh positive result reused for up to 15 minutes.
	//   - Fresh negative result reused for only 5 minutes so a late Docker
	//     launch flips `server_docker_available_bool` promptly.
	// A transition between states is logged at info level; steady-state
	// probes stay silent to keep logs clean.
	dockerProbeMu     sync.Mutex
	dockerProbeResult bool
	dockerProbedAt    time.Time
	dockerProbeKnown  bool

	// FR-008a binding guard: the injected evaluator and the mutex that
	// serializes guard-check + write for every guarded path (binding_guard.go).
	bindingGuardMu sync.RWMutex
	bindingGuard   BindingGuard
	bindingWriteMu bindingWriteLock
	// policy is the Spec 149 policy store (policy_store.go).
	policy *policyStore
	// policyWork joins the policy store's background work (the boot mirror
	// write, a deferred fold, a watcher reload) in Close.
	policyWork policyWorkGroup
	// pinStoreOverride replaces the storage manager as the target of a token
	// pin rewrite (UpdateConfig); tests inject failures through it.
	pinStoreOverride ProfilePinStore
	// clientsService is Spec 108's single client-credential service.
	clientsService *ClientsService
	// credentialsService is Spec 115's issuance/revocation facade over both
	// credential kinds; it shares bindingWriteMu with clientsService.
	credentialsService *CredentialsService
	// adminAudit is the late-bound Spec 133 admin_action writer, shared by
	// the services that report committed administrative effects.
	adminAudit *adminAuditHolder
	// oauthLoginService is Spec 132's browser-login service; it shares
	// bindingWriteMu with the two services above.
	oauthLoginService *OAuthLoginService
	// remoteOAuthService is Spec 145's remote browser login (same locks).
	remoteOAuthService *RemoteOAuthService
	// profilesService is Spec 108-f's single profiles service; the evaluator
	// and session hook are installed by the server.
	profilesService *ProfilesService
	// services runs the configured helper processes (config "services").
	services           *services.Supervisor
	profileEvaluatorMu sync.RWMutex
	profileEvaluator   ProfileEvaluator
	profileSessionHook ProfileSessionHook

	// oauthTokenKey is the key config.db's oauth_tokens values are sealed
	// with (Spec 123), resolved once in New before storage is opened and kept
	// for the life of the process (the field is restart-gated). nil = off.
	// oauthKeySource is what doctor reports about it; it holds no path.
	oauthTokenKey  *tokenseal.Key
	oauthKeySource config.KeySource

	appCtx    context.Context
	appCancel context.CancelFunc
	// lifetimeCtx is the runtime's original application context. Close
	// cancels it and, unlike appCtx (which Close replaces with
	// context.Background()), it is never replaced, so work scheduled or
	// started after shutdown still observes the cancellation (Sol r5 P2).
	lifetimeCtx context.Context
}

// runtimeNewStageHook is a test seam (nil in production) that runtime.New
// calls with the open storage just before it constructs the component a
// stage names (Spec 123 T040: the boot sweep runs before either).
var runtimeNewStageHook func(stage string, sm *storage.Manager)

const (
	runtimeStageUpstreamManager = "upstream_manager"
	runtimeStageRefreshManager  = "refresh_manager"
	// runtimeStageOAuthBootSweep fires just before the Spec 123 boot sweep
	// seals plaintext oauth_tokens rows.
	runtimeStageOAuthBootSweep = "oauth_boot_sweep"
)

// New creates a runtime helper for the given config and prepares core managers.
func New(cfg *config.Config, cfgPath string, logger *zap.Logger) (*Runtime, error) {
	if cfg == nil {
		return nil, fmt.Errorf("config cannot be nil")
	}

	config.SetLoadWarningRecorder(func(message, key, value string) {
		logger.Warn(message, zap.String("key", key), zap.String("value", value))
	})
	for _, w := range config.DrainLoadWarnings() {
		logger.Warn(w.Message, zap.String("key", w.Key), zap.String("value", w.Value))
	}
	warnUpstreamFileRefsOutsideAllowList(logger, cfg)

	// Spec 123 FR-020/FR-022: resolve the OAuth token key once, before
	// config.db is opened. An unresolvable or malformed key stops here with a
	// *config.StartupError (exit 4) and no byte of the database written.
	oauthTokenKey, oauthKeySource, err := config.ResolveOAuthTokenKey(cfg)
	if err != nil {
		return nil, err
	}

	storageManager, err := storage.NewManager(cfg.DataDir, logger.Sugar(), storage.WithOAuthTokenKey(oauthTokenKey))
	if err != nil {
		return nil, fmt.Errorf("failed to initialize storage manager: %w", err)
	}

	// Spec 080 (US3, FR-010): derive the previous instance's shutdown outcome
	// and immediately re-arm the marker. This is the FIRST DB operation after
	// storage.NewManager succeeds — before stale-session cleanup or any other
	// DB work — so a crash/hang anywhere later in startup still reads as a
	// crash next time (crash loops stay visible). Single-writer safety is the
	// BBolt file lock itself: a second instance fails storage.NewManager with
	// DatabaseLockedError (exit code 3) and never reaches this code (FR-013).
	prechurnStore := telemetry.NewPreChurnStore()
	previousShutdown := telemetry.PreviousShutdownUnknown
	if db := storageManager.GetDB(); db != nil {
		if prev, err := prechurnStore.ArmShutdownMarker(db); err != nil {
			logger.Warn("Failed to arm shutdown marker; previous_shutdown will be omitted", zap.Error(err))
		} else {
			previousShutdown = prev
		}
	}

	// Spec 123 FR-016: the boot sweep. With a key configured, every plaintext
	// oauth_tokens row is sealed in one transaction here, directly after the
	// shutdown marker is armed (so a crash or hang in the sweep still reads
	// as a crash next time) and before any component that reads or writes
	// OAuth rows (the upstream manager, the refresh manager, background
	// initialization) exists, so nothing is in flight. Sealed and undecryptable rows are left
	// as they are, and so is a plaintext row that cannot be sealed for a
	// per-row reason (logged). A transaction-level failure leaves every row as
	// it was and refuses startup.
	if oauthTokenKey != nil {
		if hook := runtimeNewStageHook; hook != nil {
			hook(runtimeStageOAuthBootSweep, storageManager)
		}
		sealed, sweepErr := storageManager.SealPlaintextOAuthTokens(context.Background())
		if sweepErr != nil {
			// Refuse to start: encryption is configured, so no OAuth consumer
			// may run over rows that are still plaintext. The transaction
			// rolled back, leaving every row as it was; fix the cause (disk
			// space, permissions, a corrupt file) and start again.
			logger.Error("OAuth token boot sweep failed; refusing to start",
				zap.String("key_id", oauthTokenKey.ID()), zap.Error(sweepErr))
			_ = storageManager.Close()
			return nil, fmt.Errorf("failed to encrypt stored OAuth tokens at startup: %w", sweepErr)
		}
		logger.Info("OAuth token encryption enabled",
			zap.String("key_id", oauthTokenKey.ID()), zap.Int("sealed_plaintext_rows", sealed))
	}

	// Spec 126 FR-033: record the install anchor right after the shutdown
	// marker (Spec 080 FR-010 keeps that the first DB operation) and the
	// Spec 123 OAuth boot sweep, and before every other startup write, before
	// telemetry is wired (SetTelemetry reads the anchor once, for day_two and
	// window_age) and before the HTTP server and MCP initialisation. Emptiness
	// was decided when the store opened, so those earlier writes cannot change
	// it; an early write only shrinks the window in which a crash would leave
	// a new store without an anchor. Whatever the telemetry opt-out setting.
	ensureInstallAnchor(storageManager, logger)

	// One-time: turn Skills over MCP on for an existing install whose config
	// holds the "enable_skills": false that v0.74/v0.75 wrote on every save.
	// Before anything reads the setting (config service, MCP surfaces, skills
	// catalog). A known previous shutdown outcome means a core ran on this
	// config.db before.
	migrateSkillsDefaultOnce(storageManager, cfg, cfgPath, previousShutdown != telemetry.PreviousShutdownUnknown, logger)

	// Close any stale sessions from previous runs
	if err := storageManager.CloseAllActiveSessions(); err != nil {
		logger.Warn("Failed to close stale sessions on startup", zap.Error(err))
	}

	indexManager, err := index.NewManager(cfg.DataDir, logger)
	if err != nil {
		_ = storageManager.Close()
		return nil, fmt.Errorf("failed to initialize index manager: %w", err)
	}

	// Initialize secret resolver (upstream scope: server entries + guards).
	secretResolver := config.BuildSecretResolver(cfg, cfgPath, secret.ScopeUpstream)

	if hook := runtimeNewStageHook; hook != nil {
		hook(runtimeStageUpstreamManager, storageManager)
	}
	upstreamManager := upstream.NewManager(logger, cfg, storageManager.GetBoltDB(), secretResolver, storageManager)
	// Spec 116 PR2b (review R6.1): no instance is built for a committed view
	// the stored row has already moved past.
	upstreamManager.SetCommittedViewChecker(storageManager.CheckCommittedView)
	if cfg.Logging != nil {
		upstreamManager.SetLogConfig(cfg.Logging)
	}

	cacheManager, err := cache.NewManager(storageManager.GetDB(), logger)
	if err != nil {
		_ = indexManager.Close()
		_ = storageManager.Close()
		return nil, fmt.Errorf("failed to initialize cache manager: %w", err)
	}

	// Spec 110 (catalog popularity signal): a bbolt-backed GitHub-stars
	// provider, installed process-wide so BuildCatalogHit/SearchAll (catalog
	// search, CLI, MCP search_servers with registry omitted) can show real
	// popularity. FR-011's kill switch (MCPPROXY_CATALOG_POPULARITY=false) is
	// read inside the constructor, so this is unconditional — a disabled
	// provider still answers Lookup from whatever is already cached, it just
	// starts no fetch workers.
	popularityProvider := registries.NewGitHubStarsProvider(registries.PopularityOptions{
		DB:     storageManager.GetDB(),
		Logger: logger,
	})
	registries.SetPopularityProvider(popularityProvider)

	truncator := truncate.NewTruncator(cfg.ToolResponseLimit)

	// Initialize tokenizer (defaults to enabled with cl100k_base)
	tokenizerEnabled := true
	tokenizerEncoding := "cl100k_base"
	if cfg.Tokenizer != nil {
		tokenizerEnabled = cfg.Tokenizer.Enabled
		if cfg.Tokenizer.Encoding != "" {
			tokenizerEncoding = cfg.Tokenizer.Encoding
		}
	}

	tokenizer, err := tokens.NewTokenizer(tokenizerEncoding, logger.Sugar(), tokenizerEnabled)
	if err != nil {
		logger.Warn("Failed to initialize tokenizer, disabling token counting", zap.Error(err))
		// Create a disabled tokenizer as fallback
		tokenizer, _ = tokens.NewTokenizer(tokenizerEncoding, logger.Sugar(), false)
	}

	appCtx, appCancel := context.WithCancel(context.Background())

	// Spec 149 slice 2: the policy file is the source of truth for profiles
	// and bindings. Loaded (or migrated) before the config service publishes
	// cfg, whose Spec 108 keys become the projection of the policy in force.
	policyStore := bootstrapPolicy(storageManager, cfg, cfgPath, logger)

	// Initialize ConfigService for lock-free snapshot-based reads
	configSvc := configsvc.NewService(cfg, cfgPath, logger)

	// Phase 7.3: Initialize Supervisor with ActorPoolSimple (delegates to UpstreamManager)
	actorPool := supervisor.NewActorPoolSimple(upstreamManager, logger)
	supervisorInstance := supervisor.New(configSvc, actorPool, logger)
	// GH #1722: a quarantined server's inspection exemption must not expire
	// underneath a login the operator is completing for it: OAuth, or a sign-in
	// page the server asked for (expiry would disconnect it and drop the page).
	supervisorInstance.SetInspectionExemptionHold(func(name string) bool {
		return oauth.IsManualFlowActive(name) || managed.URLSignInInProgress(name)
	})

	// Initialize OAuth refresh manager for proactive token refresh
	// Uses storageManager as the token store and global coordinator for flow coordination
	if hook := runtimeNewStageHook; hook != nil {
		hook(runtimeStageRefreshManager, storageManager)
	}
	refreshManager := oauth.NewRefreshManager(
		storageManager,
		oauth.GetGlobalCoordinator(),
		nil, // Use default config (80% threshold, 3 max retries)
		logger,
	)

	// Initialize activity service for logging tool calls and events
	activityService := NewActivityService(storageManager, logger)

	// Initialize sensitive data detector if configured (Spec 026)
	if cfg.SensitiveDataDetection != nil && cfg.SensitiveDataDetection.IsEnabled() {
		detector := security.NewDetector(cfg.SensitiveDataDetection)
		activityService.SetDetector(detector)
		logger.Info("Sensitive data detection enabled",
			zap.Bool("scan_requests", cfg.SensitiveDataDetection.ScanRequests),
			zap.Bool("scan_responses", cfg.SensitiveDataDetection.ScanResponses))
	}

	// Wire observability usage persistence cadence from config (Spec 069 A2).
	if cfg.Observability != nil && cfg.Observability.UsagePersistInterval.Duration() > 0 {
		activityService.SetUsagePersistInterval(cfg.Observability.UsagePersistInterval.Duration())
	}

	// Per-record size caps are applied UNCONDITIONALLY, outside the retention
	// guard below. They used to ride on that `if`, which only ever fired
	// because `cfg.ActivityMaxSizeMB >= 0` is trivially true for a plain int —
	// so making that field a tri-state pointer (#1175) would have silently
	// disabled the 64KB cap #1174 shipped, for every config that omits the
	// key. The caps are not retention; they do not belong behind its guard.
	activityService.SetMaxResponseSize(cfg.ActivityMaxResponseSize)
	storageManager.SetToolCallLimits(cfg.ToolCallMaxResponseSize, cfg.ToolCallMaxRecordsPerServer)

	// Wire activity retention config from config file
	if cfg.ActivityRetentionDays > 0 || cfg.ActivityMaxRecords > 0 || cfg.ActivityCleanupIntervalMin > 0 || cfg.EffectiveActivityMaxSizeMB() >= 0 {
		maxAge := time.Duration(cfg.EffectiveActivityRetentionDays()) * 24 * time.Hour
		checkInterval := time.Duration(cfg.ActivityCleanupIntervalMin) * time.Minute
		// ActivityMaxSizeMB: 0 disables the size cap, so pass the explicit byte
		// value (>= 0 is applied; -1 would mean "unchanged").
		maxSizeBytes := int64(cfg.EffectiveActivityMaxSizeMB()) * 1024 * 1024
		activityService.SetRetentionConfig(maxAge, cfg.EffectiveActivityMaxRecords(), checkInterval, maxSizeBytes)
		activityService.SetSessionWindow(time.Duration(cfg.EffectiveSessionRetentionDays()) * 24 * time.Hour)
		logger.Info("Activity retention config applied",
			zap.Int("max_response_size", cfg.ActivityMaxResponseSize),
			zap.Int("retention_days", cfg.EffectiveActivityRetentionDays()),
			zap.Int("max_records", cfg.EffectiveActivityMaxRecords()),
			zap.Int("max_size_mb", cfg.EffectiveActivityMaxSizeMB()),
			zap.Int("cleanup_interval_min", cfg.ActivityCleanupIntervalMin))
	}

	// Auto-clean deprecated config fields (backup created at .bak before modification).
	if removed, err := config.CleanDeprecatedFields(cfgPath); err != nil {
		logger.Warn("Failed to auto-clean deprecated config fields", zap.Error(err))
	} else if len(removed) > 0 {
		logger.Info("Auto-cleaned deprecated config fields",
			zap.String("backup", cfgPath+".bak"),
			zap.Int("fields_removed", len(removed)))
		for _, df := range removed {
			logger.Info("Removed deprecated field",
				zap.String("field", df.JSONKey),
				zap.String("reason", df.Message),
				zap.String("replacement", df.Replacement))
		}
	}

	rt := &Runtime{
		adminAudit:     &adminAuditHolder{},
		oauthTokenKey:  oauthTokenKey,
		oauthKeySource: oauthKeySource,
		cfg:            cfg,
		// Boot: memory and disk agree by definition.
		desiredCfg:         cfg,
		cfgPath:            cfgPath,
		logger:             logger,
		configSvc:          configSvc,
		policy:             policyStore,
		storageManager:     storageManager,
		indexManager:       indexManager,
		upstreamManager:    upstreamManager,
		cacheManager:       cacheManager,
		popularityProvider: popularityProvider,
		sigCache:           toolsig.NewCache(),
		tokenizer:          tokenizer,
		refreshManager:     refreshManager,
		activityService:    activityService,
		supervisor:         supervisorInstance,
		prechurnStore:      prechurnStore,
		previousShutdown:   previousShutdown,
		appCtx:             appCtx,
		appCancel:          appCancel,
		lifetimeCtx:        appCtx,
		status: Status{
			Phase:       PhaseInitializing,
			Message:     "Runtime is initializing...",
			LastUpdated: time.Now(),
		},
		statusCh:          make(chan Status, 10),
		eventSubs:         make(map[chan Event]struct{}),
		internalEventSubs: make(map[chan Event]struct{}),
		phaseMachine:      newPhaseMachine(PhaseInitializing),
		lastGoodTools:     make(map[string][]*config.ToolMetadata),
		profileMembership: make(map[string][]string),
	}
	rt.secretResolver.Store(secretResolver)
	rt.truncator.Store(truncator)

	// Spec 108 FR-026: the one clients service behind every client-credential
	// operation. It shares bindingWriteMu with the guarded config apply so a
	// binding write and a config write can never combine into a bypassable
	// state (plan D3).
	rt.clientsService = NewClientsService(ClientsServiceDeps{
		Store: storageManager,
		HMACKey: func() ([]byte, error) {
			return auth.GetOrCreateHMACKey(rt.Config().DataDir)
		},
		Config:   rt.Config,
		Guard:    rt.BindingGuard,
		Activity: storageManager.SaveActivity,
		Publish:  rt.publishEvent,
		Mu:       &rt.bindingWriteMu,
		Logger:   logger,

		adminAudit: rt.adminAudit,
	})

	// Spec 139 FR-017: wired before any server can connect, so every
	// handshake that announces skills is recorded before it is published,
	// whatever the skills switch.
	upstreamManager.SetSkillsAnnouncedHook(rt.markSkillsAnnounced)
	// Spec 146 FR-001: every successful handshake's instructions are captured.
	upstreamManager.SetInstructionsHook(rt.onUpstreamInstructions)

	// Spec 115: one issuance and revocation path for client credentials and
	// agent tokens (MCP, REST, CLI). Same mutex as the clients service.
	rt.credentialsService = NewCredentialsService(CredentialsServiceDeps{
		adminAudit: rt.adminAudit,
		Tokens:     storageManager,
		Clients:    rt.clientsService,
		HMACKey: func() ([]byte, error) {
			return auth.GetOrCreateHMACKey(rt.Config().DataDir)
		},
		Config:   rt.Config,
		Guard:    rt.BindingGuard,
		Activity: storageManager.SaveActivity,
		Publish:  rt.publishEvent,
		Mu:       &rt.bindingWriteMu,
		Logger:   logger,
	})

	// Spec 132: the browser-login service. Same mutex as the two services
	// above (the one lock order is documented on OAuthLoginService); revoking
	// or forgetting a client cancels that client's pending sign-in requests
	// through it.
	rt.oauthLoginService = NewOAuthLoginService(OAuthLoginDeps{
		Store: storageManager,
		Presence: func() map[string]time.Time {
			if st, err := rt.GetOnboardingState(); err == nil && st != nil {
				return st.ClientLastSeen
			}
			return nil
		},
		HMACKey: func() ([]byte, error) {
			return auth.GetOrCreateHMACKey(rt.Config().DataDir)
		},
		Config:           rt.Config,
		Guard:            rt.BindingGuard,
		Activity:         storageManager.SaveActivity,
		Publish:          rt.publishEvent,
		Mu:               &rt.bindingWriteMu,
		Logger:           logger,
		ConfigCommitLock: &rt.configCommitMu,
	})
	rt.oauthLoginService.policyBind = rt.ApplyPolicyBinding
	rt.oauthLoginService.adminAudit = rt.adminAudit
	rt.remoteOAuthService = NewRemoteOAuthService(RemoteOAuthDeps{
		Store: storageManager,
		HMACKey: func() ([]byte, error) {
			return auth.GetOrCreateHMACKey(rt.Config().DataDir)
		},
		Config:           rt.Config,
		Activity:         storageManager.SaveActivity,
		Publish:          rt.publishEvent,
		Mu:               &rt.bindingWriteMu,
		Logger:           logger,
		ConfigCommitLock: &rt.configCommitMu,
	})
	rt.clientsService.SetLoginCanceler(func(clientID string) { rt.oauthLoginService.CancelForClient(clientID) })
	rt.credentialsService.SetOAuthLogin(rt.oauthLoginService)
	rt.repairOAuthBindings()

	rt.profilesService = newProfilesService(rt)
	rt.initServices(cfg)

	// Spec 047: drainer goroutine that publishes coalesced servers.changed
	// events. Lifetime is tied to appCtx so it shuts down with the runtime.
	rt.coalescer = newServersChangedCoalescer(rt, 50*time.Millisecond)
	rt.coalescer.start(appCtx)

	// Spec 077 US4 (MCP-2207): collapse the per-scanner scan-notification storm
	// into one settled event per server. 750ms bridges the rapid lifecycle
	// signals of a reconnect storm without noticeably delaying the result.
	rt.scanNotify = newScanNotifyDebouncer(rt, 750*time.Millisecond)

	// Spec 109 FR-001: one needs-attention list computed from the same
	// servers.changed rows the coalescer above builds. 200ms trails the
	// coalescer's own 50ms window so a burst settles into one recompute.
	rt.attention = newAttentionSubscriber(rt, 200*time.Millisecond)
	rt.attention.start(appCtx)

	// Spec 146 D5: served-copy re-checks on bundle and inventory changes.
	rt.startInstructionsWatchers(appCtx)

	// Spec 093 FR-012/FR-013: origin-independent shed seam. Installed here (not
	// in the MCP dispatch layer) so code_execution and activity replay are
	// covered by construction.
	rt.installRejectionObserver()
	rt.installUpstreamEventObserver()

	// Spec 149: credential doors keep the document's bindings in step with
	// the stores before the binding-write lock is released.
	// The startup sync and mirror write run after the boot reconcile
	// (policyAfterBoot).
	rt.bindingWriteMu.beforeUnlock = rt.syncPolicyBindingsLocked

	return rt, nil
}

// Attention returns the current needs-attention list (Spec 109 FR-001): one
// function, served verbatim by GET /api/v1/attention (filtered per caller by
// internal/httpapi), the CLI `attention`/`status`/`doctor` commands, and the
// same snapshot the SSE attention.changed event is derived from. Safe to call
// concurrently with the background recompute (atomic snapshot read).
func (r *Runtime) Attention() []contracts.AttentionItem {
	if r.attention == nil {
		return nil
	}
	return r.attention.Items()
}

// OAuthTokenKeyID returns the id of the key oauth_tokens values are sealed
// with, or "" when encryption is off (Spec 123). It never exposes the key.
func (r *Runtime) OAuthTokenKeyID() string {
	return r.oauthTokenKey.ID()
}

// OAuthTokenKeySource reports where the running key came from, as resolved
// once at startup. It holds no path or key material.
func (r *Runtime) OAuthTokenKeySource() config.KeySource {
	return r.oauthKeySource
}

// OAuthTokenStorageState reads what the doctor section about the stored OAuth
// rows needs (Spec 123 FR-030): the public key id and key-source metadata
// resolved at startup, the classification of every oauth_tokens row, the
// compaction-advised marker and whether a config.db.bak sits in the data
// directory. It returns no key material and no path.
func (r *Runtime) OAuthTokenStorageState() (management.OAuthTokenStorageState, error) {
	st := management.OAuthTokenStorageState{
		KeyID:     r.oauthTokenKey.ID(),
		KeySource: r.oauthKeySource,
	}
	sm := r.StorageManager()
	if sm == nil {
		return st, fmt.Errorf("storage not initialized")
	}
	rows, err := sm.ListOAuthTokenRows()
	if err != nil {
		return st, err
	}
	st.Rows = rows
	if st.CompactAdvised, err = sm.OAuthCompactAdvised(); err != nil {
		return st, err
	}
	if snap := r.ConfigSnapshot(); snap != nil && snap.Config != nil && snap.Config.DataDir != "" {
		if _, statErr := os.Stat(filepath.Join(snap.Config.DataDir, "config.db.bak")); statErr == nil {
			st.BackupPresent = true
		}
	}
	return st, nil
}

// Config returns the underlying configuration pointer.
// Deprecated: Use ConfigSnapshot() for lock-free reads. This method exists for backward compatibility.
func (r *Runtime) Config() *config.Config {
	// Use ConfigService for lock-free read
	if r.configSvc != nil {
		snapshot := r.configSvc.Current()
		return snapshot.Config
	}

	// Fallback to legacy locked access
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.cfg
}

// ConfigSnapshot returns an immutable configuration snapshot.
// This is the preferred way to read configuration - it's lock-free and non-blocking.
func (r *Runtime) ConfigSnapshot() *configsvc.Snapshot {
	if r.configSvc != nil {
		return r.configSvc.Current()
	}
	// Fallback if service not initialized
	r.mu.RLock()
	defer r.mu.RUnlock()
	return &configsvc.Snapshot{
		Config:    r.cfg,
		Path:      r.cfgPath,
		Version:   0,
		Timestamp: time.Now(),
	}
}

// ConfigService returns the configuration service for advanced access patterns.
func (r *Runtime) ConfigService() *configsvc.Service {
	return r.configSvc
}

// Supervisor returns the supervisor instance for lock-free state reads via StateView.
// Phase 6: Provides access to fast server status without storage queries.
func (r *Runtime) Supervisor() *supervisor.Supervisor {
	return r.supervisor
}

// ConfigPath returns the tracked config path.
func (r *Runtime) ConfigPath() string {
	if r.configSvc != nil {
		return r.configSvc.Current().Path
	}

	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.cfgPath
}

// setDesiredLocked records a newly committed configuration as the desired one,
// keeping whatever restart-gated value is still waiting for a restart.
//
// Every commit path has to call this, not just ApplyConfig: UpdateConfig and
// SaveConfiguration replace or mutate the live config and write it to disk too,
// and desiredCfg is the merge base for every read-modify-write of the
// configuration (PATCH /api/v1/config, the raw editor, the tray). A desired copy
// frozen at the last ApplyConfig would make the next PATCH re-persist a document
// that has lost whatever those paths added — registries are the sharpest case,
// since they live only in the config file and nothing splices them back from
// config.db.
//
// Caller must hold r.mu.
func (r *Runtime) setDesiredLocked(cfg *config.Config) {
	if cfg == nil {
		return
	}
	if r.desiredCfg == nil {
		r.desiredCfg = cfg
		return
	}
	// pinRestartGated(live, desired) == desired with live's restart-gated
	// fields, which is exactly "take every hot field just committed, keep what
	// is pending".
	r.desiredCfg = pinRestartGated(r.desiredCfg, cfg)
}

// pendingAwareDiskConfig returns running with the restart-gated fields that are
// pending on disk restored, or nil when nothing is pending and the caller can
// write `running` as-is.
//
// SaveConfiguration rewrites the whole file from the running configuration, so
// without this a server enable/disable silently reverts a routing-mode switch
// the API is still reporting as pending.
func (r *Runtime) pendingAwareDiskConfig(running *config.Config) *config.Config {
	if running == nil {
		return nil
	}
	r.mu.RLock()
	desired := r.desiredCfg
	r.mu.RUnlock()
	if desired == nil {
		return nil
	}
	// pinRestartGated(live, desired) == desired with live's restart-gated
	// fields; here the roles are reversed — take `running` and restore the
	// PENDING restart-gated values from the desired config.
	withPending := pinRestartGated(desired, running)
	if DetectConfigChanges(running, withPending).RequiresRestart {
		return withPending
	}
	// Nothing restart-gated differs; let the normal save path run.
	return nil
}

// UpdateConfig replaces the runtime configuration with cfg, through a config
// commit (Spec 116): storage, the config file (when a path is known) and the
// published snapshot all move together. cfg must be a configuration the caller
// owns and submits in this call (D14); a copy of an earlier Config() read is
// a stale replacement — use Commit with a CommitTx operation instead.
//
// UpdateConfig schedules no manager work, as before Spec 116: the supervisor
// reconciles the manager to the new desired configuration. No production
// writer uses it any more (each one commits its own operation, which schedules
// its connect workers); a second actor here would race the supervisor's
// reconnect of the same server and leave the replacement instance
// disconnected or replaced by a config without a transport.
func (r *Runtime) UpdateConfig(cfg *config.Config, cfgPath string) {
	if cfg == nil {
		return
	}
	if _, err := r.Commit("runtime_update", func(tx *CommitTx) error {
		if cfgPath != "" {
			tx.setPath(cfgPath)
		}
		tx.noWorkers()
		tx.ReplaceConfig(cfg)
		return nil
	}); err != nil {
		r.logger.Error("Failed to commit configuration update", zap.Error(err))
	}
}

// UpdateListenAddress mutates the in-memory listen address used by the runtime.
func (r *Runtime) UpdateListenAddress(addr string) error {
	if addr == "" {
		return fmt.Errorf("listen address cannot be empty")
	}

	if !strings.Contains(addr, ":") {
		return fmt.Errorf("listen address %q must include a port", addr)
	}

	if _, _, err := net.SplitHostPort(addr); err != nil {
		return fmt.Errorf("invalid listen address %q: %w", addr, err)
	}

	// One config commit (Spec 116): configSvc and r.cfg move together and the
	// change is serialized with every other writer.
	_, err := r.Commit("update_listen", func(tx *CommitTx) error {
		return tx.MutateGlobal(func(cfg *config.Config) error {
			cfg.Listen = addr
			return nil
		})
	})
	return err
}

// UpdateTelemetry applies fn to the telemetry block through one config commit
// (#1592). fn edits a private copy (a fresh block when none is configured) and
// reports whether it changed anything; false makes the call a no-op. Routing
// the startup outcome and first-run notice flag through the commit keeps the
// live config and the file consistent, so a concurrent disk-writing commit
// cannot drop them.
func (r *Runtime) UpdateTelemetry(reason string, fn func(tc *config.TelemetryConfig) bool) error {
	_, err := r.Commit(reason, func(tx *CommitTx) error {
		return tx.MutateGlobal(func(cfg *config.Config) error {
			tc := cfg.Telemetry
			if tc == nil {
				tc = &config.TelemetryConfig{}
			}
			if fn(tc) {
				cfg.Telemetry = tc
			}
			return nil
		})
	})
	return err
}

// SetRunning records whether the server HTTP layer is active.
func (r *Runtime) SetRunning(running bool) {
	r.mu.Lock()
	r.running = running
	r.mu.Unlock()
}

// IsRunning reports the last known running state.
func (r *Runtime) IsRunning() bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.running
}

// UpdateStatus mutates the status object and notifies subscribers.
func (r *Runtime) UpdateStatus(phase Phase, message string, stats map[string]interface{}, toolsIndexed int) {
	r.statusMu.Lock()
	r.status.Phase = phase
	r.status.Message = message
	r.status.LastUpdated = time.Now()
	r.status.UpstreamStats = stats
	r.status.ToolsIndexed = toolsIndexed
	snapshot := r.status
	r.statusMu.Unlock()

	if r.phaseMachine != nil {
		// Ensure phase machine mirrors the externally provided phase even if this skips validation
		r.phaseMachine.Set(phase)
	}

	select {
	case r.statusCh <- snapshot:
	default:
	}

	if r.logger != nil {
		r.logger.Info("Status updated", zap.String("phase", string(phase)), zap.String("message", message))
	}
}

// UpdatePhase gathers runtime metrics and broadcasts a status update.
func (r *Runtime) UpdatePhase(phase Phase, message string) {
	var (
		stats map[string]interface{}
		tools int
	)

	if r.upstreamManager != nil {
		stats = r.upstreamManager.GetStats()
		tools = extractToolCount(stats)
	}

	if r.phaseMachine != nil {
		if !r.phaseMachine.Transition(phase) {
			if r.logger != nil {
				current := r.phaseMachine.Current()
				r.logger.Warn("Rejected runtime phase transition",
					zap.String("from", string(current)),
					zap.String("to", string(phase)))
			}
			phase = r.phaseMachine.Current()
		}
	}

	r.UpdateStatus(phase, message, stats, tools)
}

// UpdatePhaseMessage refreshes the status message without moving to a new phase.
func (r *Runtime) UpdatePhaseMessage(message string) {
	var (
		stats map[string]interface{}
		tools int
	)

	if r.upstreamManager != nil {
		stats = r.upstreamManager.GetStats()
		tools = extractToolCount(stats)
	}

	phase := r.CurrentPhase()
	r.UpdateStatus(phase, message, stats, tools)
}

// StatusSnapshot returns the latest status as a map for API responses.
// The serverRunning parameter should come from the authoritative server running state.
func (r *Runtime) StatusSnapshot(serverRunning bool) map[string]interface{} {
	r.statusMu.RLock()
	status := r.status
	r.statusMu.RUnlock()

	r.mu.RLock()
	listen := ""
	if r.cfg != nil {
		listen = r.cfg.Listen
	}
	r.mu.RUnlock()

	return map[string]interface{}{
		"running":        serverRunning,
		"listen_addr":    listen,
		"phase":          status.Phase,
		"message":        status.Message,
		"upstream_stats": status.UpstreamStats,
		"tools_indexed":  status.ToolsIndexed,
		"last_updated":   status.LastUpdated,
	}
}

// StatusChannel exposes the status updates stream.
func (r *Runtime) StatusChannel() <-chan Status {
	return r.statusCh
}

// CurrentStatus returns a copy of the underlying status struct.
func (r *Runtime) CurrentStatus() Status {
	r.statusMu.RLock()
	defer r.statusMu.RUnlock()
	return r.status
}

// CurrentPhase returns the current lifecycle phase.
func (r *Runtime) CurrentPhase() Phase {
	if r.phaseMachine != nil {
		return r.phaseMachine.Current()
	}

	r.statusMu.RLock()
	defer r.statusMu.RUnlock()
	return r.status.Phase
}

// Logger returns the runtime logger.
func (r *Runtime) Logger() *zap.Logger {
	return r.logger
}

// StorageManager exposes the storage manager.
func (r *Runtime) StorageManager() *storage.Manager {
	return r.storageManager
}

// IndexManager exposes the index manager.
func (r *Runtime) IndexManager() *index.Manager {
	return r.indexManager
}

// UpstreamManager exposes the upstream manager.
func (r *Runtime) UpstreamManager() *upstream.Manager {
	return r.upstreamManager
}

// CacheManager exposes the cache manager.
func (r *Runtime) CacheManager() *cache.Manager {
	return r.cacheManager
}

// Truncator exposes the current tool-response truncator. It is safe to call
// concurrently with a config hot-reload that swaps the truncator (#861): the
// field is an atomic.Pointer, so the read never tears against the swap. Callers
// on the serving path MUST call this at use time rather than caching the
// returned pointer, so a hot-reloaded tool_response_limit takes effect.
func (r *Runtime) Truncator() *truncate.Truncator {
	return r.truncator.Load()
}

// SignatureCache exposes the process-wide compact-signature cache (Spec 085
// FR-008). Exactly one instance exists: the indexing path warms it and the
// MCP request path (via NewMCPProxyServer) reads it. Never construct a second
// cache — warming a cache the request path does not hold is a silent no-op.
func (r *Runtime) SignatureCache() *toolsig.Cache {
	return r.sigCache
}

// ActivityService exposes the activity service for testing.
func (r *Runtime) ActivityService() *ActivityService {
	return r.activityService
}

// AppContext returns the long-lived runtime context.
func (r *Runtime) AppContext() context.Context {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.appCtx
}

// lifetimeContext returns the runtime context that Close cancels and never
// replaces. A Runtime built without New falls back to AppContext.
func (r *Runtime) lifetimeContext() context.Context {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.lifetimeCtx != nil {
		return r.lifetimeCtx
	}
	return r.appCtx
}

// Close releases runtime resources.
func (r *Runtime) Close() error {
	// Spec 146: instructions workers (captures, served-copy checks) are
	// stopped and joined first, while the activity consumer still runs, so a
	// decision they commit keeps its activity row.
	r.instructions.shutdown()
	// Spec 149: no policy write (config mirror, revision) lands after Close.
	r.policyWork.closeAndWait()

	r.mu.Lock()
	if r.appCancel != nil {
		r.appCancel()
		r.appCancel = nil
		r.appCtx = context.Background()
	}
	r.mu.Unlock()

	var errs []error

	// Stop OAuth refresh manager first to prevent refresh attempts during shutdown
	if r.refreshManager != nil {
		r.refreshManager.Stop()
		if r.logger != nil {
			r.logger.Info("OAuth refresh manager stopped")
		}
	}

	// Phase 6: Stop Supervisor first to stop reconciliation
	if r.supervisor != nil {
		r.supervisor.Stop()
		if r.logger != nil {
			r.logger.Info("Supervisor stopped")
		}
	}

	// Services stop alongside the servers (shutdown.Services <= shutdown.Upstreams).
	servicesClosed := make(chan struct{})
	go func() {
		defer close(servicesClosed)
		r.closeServices()
	}()

	if r.upstreamManager != nil {
		// Use ShutdownAll instead of DisconnectAll to ensure proper container cleanup
		// ShutdownAll handles both graceful disconnection and Docker container cleanup
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), shutdown.Upstreams)
		defer shutdownCancel()

		if err := r.upstreamManager.ShutdownAll(shutdownCtx); err != nil {
			errs = append(errs, fmt.Errorf("shutdown upstream servers: %w", err))
			if r.logger != nil {
				r.logger.Error("Failed to shutdown upstream servers", zap.Error(err))
			}
		}

		// Verify all containers stopped with retry loop (15 attempts = 15 seconds).
		// Only when Docker isolation could have launched containers — otherwise
		// the `docker ps` probe + this loop are pure waste (and add ~17s per
		// Close in test processes, which made internal/runtime exceed CI's
		// -race timeout). No isolation ⇒ no managed containers ⇒ nothing to verify.
		if r.upstreamManager.UsesDockerIsolation() && r.upstreamManager.HasDockerContainers() {
			r.verifyContainerCleanup(shutdownCtx)
		}
	}

	<-servicesClosed

	if r.cacheManager != nil {
		r.cacheManager.Close()
	}

	// Spec 110: stop the popularity provider's background fetch workers.
	// Safe even if it was never installed (nil) or already closed.
	if r.popularityProvider != nil {
		_ = r.popularityProvider.Close()
	}

	// Spec 080 (FR-010, review round 4): the ActivityService owns BBolt
	// writers — activity records, retention pruning, usage-snapshot flushes,
	// async sensitive-data detection. The appCancel at the top of Close
	// triggered its flush-on-shutdown; await that flush AND all its worker
	// goroutines here, BEFORE the async-op drain and the shutdown-marker
	// resolve below, so no activity write can land after the marker claims
	// the shutdown was clean (or after the DB closes). This writer-vs-close
	// race pre-dates Spec 080 (Stop existed but was never called); the marker
	// invariant makes it observable, so it is closed here. Stop returns
	// immediately when Start never ran and is itself idempotent.
	if r.activityService != nil {
		r.activityService.Stop()
	}

	// Spec 080 (FR-010, review round 6): the telemetry heartbeat loop is a
	// BBolt writer too — v7's buildHeartbeat records funnel activity
	// (funnelStore.RecordActivity) and the first tick clears the
	// installer-pending activation flag. The appCancel above stops the loop
	// between ticks and aborts an in-flight HTTP send promptly (the request
	// carries the loop context), but an in-flight tick must be JOINED, not
	// just cancelled — otherwise its BBolt write could land after the marker
	// below claims "clean", or against a closed DB. Stop blocks until the
	// loop (including any in-flight buildHeartbeat/sendHeartbeat, bounded by
	// the HTTP client's 10s timeout) has exited; it returns immediately when
	// Start never ran, is idempotent on double Close, and — like
	// ActivityService.Stop above — terminally stops the service so a Start
	// goroutine not yet scheduled (lifecycle.go launches it via `go`) becomes
	// a no-op instead of writing after this point.
	//
	// Stop also performs the graceful-shutdown heartbeat flush — one bounded
	// (4s) final send of the counters recorded since the last accepted
	// heartbeat, which would otherwise die with the process. It runs after the
	// loop is joined, so it is the only sender at that moment, and it happens
	// HERE — while the BBolt handle is still open and before the marker
	// resolves below — because its buildHeartbeat writes funnel activity.
	if r.telemetryService != nil {
		r.telemetryService.Stop()
	}

	// Spec 087 / Spec 101 US3 (B19): the TPA bundle refresher writes BBolt
	// state (the activation transaction) and LKG files from its own goroutine,
	// so it is stopped AND joined here, before the storage manager starts to
	// stop. appCancel above already ended its context; Stop cancels an
	// in-flight HTTP fetch and returns once the loop goroutine exited. The
	// scanner slot is cleared only while it still points at this runtime's
	// instance, so RefreshBundle falls back to ReloadBundle afterwards without
	// evicting a replacement installed by someone else.
	r.stopBundleRefresher()

	// Spec 125: background skill refreshes write BBolt state (staged file
	// rows, records) from their own goroutines, so they are joined here,
	// before the storage manager starts to stop. appCancel above ended their
	// context; no new one starts once this returns.
	r.skills.close()

	// The index closes AFTER the telemetry flush above, not before it. That
	// flush builds one last heartbeat, and tool_count is read from this index
	// (GetToolCount). Closing first made GetDocumentCount fail, which sent the
	// final heartbeat down the upstream-cache fallback — and by this point the
	// upstream clients are disconnected, so it would have reported tool_count=0
	// for an install with a full index. Nothing between the old position and
	// here touches the index: cacheManager.Close, activityService.Stop and
	// telemetryService.Stop are all BBolt/HTTP work.
	if r.indexManager != nil {
		if err := r.indexManager.Close(); err != nil {
			errs = append(errs, fmt.Errorf("close index manager: %w", err))
		}
	}

	// Spec 080 (US3, FR-010): resolve the shutdown marker to "clean" at the
	// LAST point the DB is still open — i.e. after the async storage manager
	// has stopped AND drained its queue (those queued operations perform BBolt
	// writes; StopAsync below runs that drain), immediately before the BBolt
	// handle closes. Every branch above — including the container-cleanup
	// verification, whose early exits live inside verifyContainerCleanup —
	// reaches this point, so a graceful Close always resolves; conversely a
	// hang/SIGKILL/panic ANYWHERE earlier in shutdown — including mid-drain —
	// leaves the marker armed and the next instance honestly reports
	// previous_shutdown="crash". Idempotent on double Close (StopAsync no-ops,
	// and storageManager.Close's internal async stop no-ops after StopAsync);
	// on an already-closed DB the marker write fails harmlessly (logged at
	// debug) and the marker is left untouched.
	if r.storageManager != nil {
		// (1) Stop + drain queued async DB operations — the last DB writes
		// other than the marker resolve itself.
		r.notifyCloseStep("storage_stop_async")
		r.storageManager.StopAsync()

		// (2) Resolve the marker to clean, now that no other DB work remains.
		if r.prechurnStore != nil {
			if db := r.storageManager.GetDB(); db != nil {
				if err := r.prechurnStore.ResolveCleanShutdown(db); err != nil {
					if r.logger != nil {
						r.logger.Debug("Failed to resolve shutdown marker to clean", zap.Error(err))
					}
				}
			}
		}

		// (3) Close the BBolt handle; the async stop inside Close is a no-op,
		// so no DB work intervenes between the marker resolve and db.Close.
		if err := r.storageManager.Close(); err != nil {
			errs = append(errs, fmt.Errorf("close storage manager: %w", err))
		}
	}

	// Close ConfigService and its subscribers
	if r.configSvc != nil {
		r.configSvc.Close()
	}

	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	return nil
}

// verifyContainerCleanup polls until all Docker-isolation containers are gone,
// force-cleaning as a last resort on timeout. Extracted from Close so that its
// early exits (context timeout, all-clean) return HERE instead of returning
// from Close — every Close path must still reach the shutdown-marker resolve
// and the cache/index/storage/configSvc close sequence (Spec 080 FR-010;
// previously these branches leaked all four and skipped the marker).
func (r *Runtime) verifyContainerCleanup(ctx context.Context) {
	if r.logger != nil {
		r.logger.Warn("Docker containers still running after shutdown, verifying cleanup...")
	}

	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()

	for attempt := 0; attempt < 15; attempt++ {
		select {
		case <-ctx.Done():
			if r.logger != nil {
				r.logger.Error("Cleanup verification timeout")
			}
			// Force cleanup as last resort
			r.upstreamManager.ForceCleanupAllContainers()
			return
		case <-ticker.C:
			if !r.upstreamManager.HasDockerContainers() {
				if r.logger != nil {
					r.logger.Info("All containers cleaned up successfully", zap.Int("attempts", attempt+1))
				}
				return
			}
			if r.logger != nil {
				r.logger.Debug("Waiting for container cleanup...", zap.Int("attempt", attempt+1))
			}
		}
	}

	// Timeout reached - force cleanup
	if r.logger != nil {
		r.logger.Error("Some containers failed to stop gracefully - forcing cleanup")
	}
	r.upstreamManager.ForceCleanupAllContainers()

	// Give force cleanup a moment to complete
	time.Sleep(2 * time.Second)

	if r.upstreamManager.HasDockerContainers() {
		if r.logger != nil {
			r.logger.Error("WARNING: Some containers may still be running after force cleanup")
		}
	} else {
		if r.logger != nil {
			r.logger.Info("Force cleanup succeeded - all containers removed")
		}
	}
}

func extractToolCount(stats map[string]interface{}) int {
	if stats == nil {
		return 0
	}

	if totalTools, ok := stats["total_tools"].(int); ok {
		return totalTools
	}

	servers, ok := stats["servers"].(map[string]interface{})
	if !ok {
		return 0
	}

	result := 0
	for _, value := range servers {
		serverStats, ok := value.(map[string]interface{})
		if !ok {
			continue
		}
		if count, ok := serverStats["tool_count"].(int); ok {
			result += count
		}
	}
	return result
}

// GetSecretResolver returns the secret resolver instance
func (r *Runtime) GetSecretResolver() *secret.Resolver {
	return r.secretResolver.Load()
}

// NotifySecretsChanged notifies the runtime that secrets have changed and restarts affected servers.
// This method should be called by the HTTP API when secrets are added, updated, or deleted.
func (r *Runtime) NotifySecretsChanged(ctx context.Context, operation, secretName string) error {
	r.logger.Info("Secrets changed, finding affected servers",
		zap.String("operation", operation),
		zap.String("secret_name", secretName))

	// Emit the secrets.changed event
	r.emitSecretsChanged(operation, secretName, map[string]any{})

	// Get current config to find servers that use this secret
	cfg := r.Config()
	if cfg == nil {
		return fmt.Errorf("config not available")
	}

	// Find all servers that reference this secret, in any field that is
	// resolved when the connection is created: env, args, working dir, and
	// for remote servers the URL, headers and OAuth settings (release QA F9:
	// a header reference was never restarted).
	secretRef := fmt.Sprintf("${keyring:%s}", secretName)
	var affectedServers []string

	for _, server := range cfg.Servers {
		// A restart enables a disabled server (RestartServerCtx), and a
		// secret change is no reason to undo the operator's disable.
		if !server.Enabled {
			continue
		}
		if serverReferencesSecret(server, secretRef) {
			affectedServers = append(affectedServers, server.Name)
		}
	}

	if len(affectedServers) == 0 {
		r.logger.Info("No servers affected by secret change",
			zap.String("secret_name", secretName))
		return nil
	}

	r.logger.Info("Restarting servers affected by secret change",
		zap.String("secret_name", secretName),
		zap.Strings("servers", affectedServers))

	// Restart affected servers in the background. The caller's identity rides
	// along (issue #1698: a restart that enables a disabled server records who
	// changed the secret); the request's cancellation does not, since the
	// restarts outlive the request.
	restartCtx := context.WithoutCancel(ctx)
	go func() {
		for _, serverName := range affectedServers {
			r.logger.Info("Restarting server due to secret change",
				zap.String("server", serverName),
				zap.String("secret_name", secretName))

			if err := r.RestartServerCtx(restartCtx, serverName); err != nil {
				r.logger.Error("Failed to restart server after secret change",
					zap.String("server", serverName),
					zap.String("secret_name", secretName),
					zap.Error(err))
			}
		}
	}()

	return nil
}

// GetCurrentConfig returns the current configuration. It may be nil only
// before the config is installed; New rejects a nil config outright.
func (r *Runtime) GetCurrentConfig() *config.Config {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.cfg
}

// convertTokenMetrics converts storage.TokenMetrics to contracts.TokenMetrics
func convertTokenMetrics(m *storage.TokenMetrics) *contracts.TokenMetrics {
	if m == nil {
		return nil
	}
	return &contracts.TokenMetrics{
		InputTokens:     m.InputTokens,
		OutputTokens:    m.OutputTokens,
		TotalTokens:     m.TotalTokens,
		Model:           m.Model,
		Encoding:        m.Encoding,
		EstimatedCost:   m.EstimatedCost,
		TruncatedTokens: m.TruncatedTokens,
		WasTruncated:    m.WasTruncated,
	}
}

// convertToolAnnotations converts config.ToolAnnotations to contracts.ToolAnnotation
func convertToolAnnotations(a *config.ToolAnnotations) *contracts.ToolAnnotation {
	if a == nil {
		return nil
	}
	return &contracts.ToolAnnotation{
		Title:           a.Title,
		ReadOnlyHint:    a.ReadOnlyHint,
		DestructiveHint: a.DestructiveHint,
		IdempotentHint:  a.IdempotentHint,
		OpenWorldHint:   a.OpenWorldHint,
	}
}

// GetToolCalls retrieves tool call history with pagination.
//
// scope restricts the result to a set of server names (nil = unrestricted,
// #1166 follow-up). It is applied BEFORE pagination so `total`, the page and
// the offset all describe the same record set — a post-filter in the handler
// would shrink the page while the total kept counting the hidden records, which
// is both a broken pager and an exact oracle for what was hidden.
func (r *Runtime) GetToolCalls(limit, offset int, scope storage.ToolCallScope) ([]*contracts.ToolCallRecord, int, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	// Get all server identities to aggregate tool calls
	identities, err := r.storageManager.ListServerIdentities()
	if err != nil {
		return nil, 0, fmt.Errorf("failed to list server identities: %w", err)
	}

	// Collect tool calls from all servers
	var allCalls []*storage.ToolCallRecord
	for _, identity := range identities {
		calls, err := r.storageManager.GetServerToolCalls(identity.ID, 1000) // Get up to 1000 per server
		if err != nil {
			r.logger.Sugar().Warnw("Failed to get tool calls for server",
				"server_id", identity.ID,
				"error", err)
			continue
		}
		allCalls = append(allCalls, calls...)
	}

	// Also fetch code_execution calls (built-in tool, not in server_identities)
	codeExecCalls, err := r.storageManager.GetServerToolCalls("code_execution", 1000)
	if err != nil {
		r.logger.Sugar().Warnw("Failed to get code_execution tool calls", "error", err)
	} else {
		allCalls = append(allCalls, codeExecCalls...)
	}

	// Entitlement filter, before the sort and before pagination.
	if scope != nil {
		visible := make([]*storage.ToolCallRecord, 0, len(allCalls))
		for _, call := range allCalls {
			if call != nil && scope.Allows(call.ServerName) {
				visible = append(visible, call)
			}
		}
		allCalls = visible
	}

	// Sort by timestamp (most recent first)
	sort.Slice(allCalls, func(i, j int) bool {
		return allCalls[i].Timestamp.After(allCalls[j].Timestamp)
	})

	total := len(allCalls)

	// Apply pagination
	start := offset
	if start > total {
		start = total
	}
	end := start + limit
	if end > total {
		end = total
	}

	pagedCalls := allCalls[start:end]

	// Convert to contract types
	contractCalls := make([]*contracts.ToolCallRecord, len(pagedCalls))
	for i, call := range pagedCalls {
		contractCalls[i] = &contracts.ToolCallRecord{
			ID:                 call.ID,
			ServerID:           call.ServerID,
			ServerName:         call.ServerName,
			ToolName:           call.ToolName,
			Arguments:          call.Arguments,
			Response:           call.Response,
			Error:              call.Error,
			Duration:           call.Duration,
			Timestamp:          call.Timestamp,
			ConfigPath:         call.ConfigPath,
			RequestID:          call.RequestID,
			Metrics:            convertTokenMetrics(call.Metrics),
			ParentCallID:       call.ParentCallID,
			ExecutionType:      call.ExecutionType,
			MCPSessionID:       call.MCPSessionID,
			MCPClientName:      call.MCPClientName,
			MCPClientVersion:   call.MCPClientVersion,
			Annotations:        convertToolAnnotations(call.Annotations),
			ResponseTruncated:  call.ResponseTruncated,
			ResponseBytes:      call.ResponseBytes,
			ArgumentsTruncated: call.ArgumentsTruncated,
		}
	}

	return contractCalls, total, nil
}

// GetToolCallByID retrieves a single tool call by ID
func (r *Runtime) GetToolCallByID(id string) (*contracts.ToolCallRecord, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	// Search through all server tool calls
	identities, err := r.storageManager.ListServerIdentities()
	if err != nil {
		return nil, fmt.Errorf("failed to list server identities: %w", err)
	}

	for _, identity := range identities {
		calls, err := r.storageManager.GetServerToolCalls(identity.ID, 1000)
		if err != nil {
			continue
		}

		for _, call := range calls {
			if call.ID == id {
				return &contracts.ToolCallRecord{
					ID:                 call.ID,
					ServerID:           call.ServerID,
					ServerName:         call.ServerName,
					ToolName:           call.ToolName,
					Arguments:          call.Arguments,
					Response:           call.Response,
					Error:              call.Error,
					Duration:           call.Duration,
					Timestamp:          call.Timestamp,
					ConfigPath:         call.ConfigPath,
					RequestID:          call.RequestID,
					Metrics:            convertTokenMetrics(call.Metrics),
					ParentCallID:       call.ParentCallID,
					ExecutionType:      call.ExecutionType,
					MCPSessionID:       call.MCPSessionID,
					MCPClientName:      call.MCPClientName,
					MCPClientVersion:   call.MCPClientVersion,
					Annotations:        convertToolAnnotations(call.Annotations),
					ResponseTruncated:  call.ResponseTruncated,
					ResponseBytes:      call.ResponseBytes,
					ArgumentsTruncated: call.ArgumentsTruncated,
				}, nil
			}
		}
	}

	return nil, fmt.Errorf("tool call not found: %s", id)
}

// GetServerToolCalls retrieves tool call history for a specific server
func (r *Runtime) GetServerToolCalls(serverName string, limit int) ([]*contracts.ToolCallRecord, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	// Get server config to find its identity
	serverConfig, err := r.storageManager.GetUpstreamServer(serverName)
	if err != nil {
		return nil, fmt.Errorf("server not found: %w", err)
	}

	serverID := storage.GenerateServerID(serverConfig)

	// Get tool calls for this server
	calls, err := r.storageManager.GetServerToolCalls(serverID, limit)
	if err != nil {
		return nil, fmt.Errorf("failed to get server tool calls: %w", err)
	}

	// Convert to contract types
	contractCalls := make([]*contracts.ToolCallRecord, len(calls))
	for i, call := range calls {
		contractCalls[i] = &contracts.ToolCallRecord{
			ID:                 call.ID,
			ServerID:           call.ServerID,
			ServerName:         call.ServerName,
			ToolName:           call.ToolName,
			Arguments:          call.Arguments,
			Response:           call.Response,
			Error:              call.Error,
			Duration:           call.Duration,
			Timestamp:          call.Timestamp,
			ConfigPath:         call.ConfigPath,
			RequestID:          call.RequestID,
			Metrics:            convertTokenMetrics(call.Metrics),
			ParentCallID:       call.ParentCallID,
			ExecutionType:      call.ExecutionType,
			MCPSessionID:       call.MCPSessionID,
			MCPClientName:      call.MCPClientName,
			MCPClientVersion:   call.MCPClientVersion,
			Annotations:        convertToolAnnotations(call.Annotations),
			ResponseTruncated:  call.ResponseTruncated,
			ResponseBytes:      call.ResponseBytes,
			ArgumentsTruncated: call.ArgumentsTruncated,
		}
	}

	return contractCalls, nil
}

// ReplayToolCall replays a tool call with modified arguments.
//
// ctx is the CALLER's context (the HTTP request's). It governs the whole
// replay, including the wait for a concurrency slot: a client that disconnects
// mid-queue releases the slot immediately instead of leaving a call queued for
// a caller that is gone (FR-005).
func (r *Runtime) ReplayToolCall(ctx context.Context, id string, arguments map[string]interface{}) (*contracts.ToolCallRecord, error) {
	return r.ReplayToolCallWithOptions(ctx, id, arguments, ReplayOptions{})
}

// ReplayOptions tunes how ReplayToolCallWithOptions dispatches.
type ReplayOptions struct {
	// PinEpoch pins the dispatch to the connection generation Epoch, the one a
	// caller's gate certified the tool identity against (Spec 105 FR-009): the
	// managed client refuses, with zero transport calls, if the generation moved
	// before the call reaches the transport. False dispatches unpinned.
	PinEpoch bool
	Epoch    int64
}

// ReplayToolCallWithOptions is ReplayToolCall with dispatch options. A
// dispatch the managed client refused BEFORE the transport (a generation
// change on a pinned call, a failed dispatch re-check) is returned as an error
// and not recorded: nothing reached the upstream, so there is no call to
// record.
func (r *Runtime) ReplayToolCallWithOptions(ctx context.Context, id string, arguments map[string]interface{}, opts ReplayOptions) (*contracts.ToolCallRecord, error) {
	// Spec 093 FR-008: snapshot the collaborators under the lock and release it
	// before anything that can block. Replay dispatches through the same
	// admission seam as every other origin, so holding r.mu across the call
	// would let one queued replay stall ApplyConfig and every other writer for
	// the whole queue-plus-execution duration.
	r.mu.RLock()
	storageManager := r.storageManager
	upstreamManager := r.upstreamManager
	cfgPath := r.cfgPath
	r.mu.RUnlock()

	if storageManager == nil || upstreamManager == nil {
		return nil, fmt.Errorf("runtime is not ready to replay tool calls")
	}

	// Get the original tool call using the same pattern as GetToolCallByID
	var originalCall *storage.ToolCallRecord
	identities, err := storageManager.ListServerIdentities()
	if err != nil {
		return nil, fmt.Errorf("failed to list server identities: %w", err)
	}

	for _, identity := range identities {
		calls, err := storageManager.GetServerToolCalls(identity.ID, 1000)
		if err != nil {
			continue
		}

		for _, call := range calls {
			if call.ID == id {
				originalCall = call
				break
			}
		}
		if originalCall != nil {
			break
		}
	}

	if originalCall == nil {
		return nil, fmt.Errorf("tool call not found: %s", id)
	}
	if hook := r.replayAfterOriginalRead; hook != nil {
		hook()
	}

	// Use modified arguments if provided, otherwise use original.
	//
	// Refuse to reuse arguments that storage shortened (#1176). The stored
	// value is then a {truncated, original_bytes, preview} placeholder, and
	// re-dispatching THAT would call the upstream tool with nonsense — which
	// for a call_tool_write or destructive replay reaches a real system. The
	// caller can still replay by supplying the arguments explicitly.
	callArgs := arguments
	if callArgs == nil {
		if originalCall.ArgumentsTruncated {
			return nil, fmt.Errorf(
				"cannot replay tool call %s: its stored arguments were shortened to stay within tool_call_max_response_size, "+
					"so they are a placeholder rather than the original input; supply arguments explicitly to replay it", id)
		}
		callArgs = originalCall.Arguments
	}

	// Spec 116 FR-014c (review round 1): bind the history write to the
	// server's incarnation, captured BEFORE the client is resolved. A removal
	// or same-name replacement completing in between then makes the write
	// drop instead of recording the old client's call under the replacement;
	// a server with no committed identity is not replayed at all.
	callInc, incOK := r.ServerIncarnation(originalCall.ServerName)
	if !incOK && r.approvalBindingEnforced() {
		return nil, fmt.Errorf("server not found: %s", originalCall.ServerName)
	}
	// Review round 5: the original call was read BEFORE the incarnation was
	// captured, so a removal and same-name re-add in between leaves callInc
	// naming the replacement while originalCall still names the removed
	// server's identity. The removal commit purged that identity together with
	// its history, so its absence now means the call belongs to a server that
	// no longer exists: the replay is refused before it dispatches anything to
	// the replacement. A removal after this point changes the row's
	// incarnation away from callInc, and the write below re-checks the
	// identity in its own transaction (RecordReplayedToolCallIfIncarnation).
	//
	// Review round 6: the identity id is a configuration hash that excludes
	// the incarnation, so a same-config replacement registers the SAME
	// identity and the identity check alone passes. The original call record
	// itself is the proof: the removal purged it with the history bucket and
	// nothing recreates it, so the replay is refused unless the record is
	// still there. The write re-checks both in its transaction.
	if originalCall.ServerID != "" {
		if identity, idErr := storageManager.GetServerIdentityByID(originalCall.ServerID); idErr != nil || identity == nil || identity.ServerName != originalCall.ServerName {
			return nil, fmt.Errorf("tool call not found: %s", id)
		}
		if present, exErr := storageManager.ToolCallRecordExists(originalCall.ServerID, originalCall.ID); exErr != nil || !present {
			return nil, fmt.Errorf("tool call not found: %s", id)
		}
	}

	// Get the upstream client
	client, ok := upstreamManager.GetClient(originalCall.ServerName)
	if !ok || client == nil {
		return nil, fmt.Errorf("server not found: %s", originalCall.ServerName)
	}

	// Call the tool with modified arguments.
	//
	// Spec 093 FR-005: NO execution-timeout context is created here. Replay used
	// to wrap the call in a CallToolTimeout context before dispatch, which meant
	// time spent waiting in a concurrency-limiter queue was subtracted from the
	// call's execution budget — a replay that queued for 20s would get 20s less
	// upstream time than the same call made from an agent. The execution timeout
	// is applied by core.Client.CallTool AFTER admission, so passing the caller's
	// context gives replay the same post-admission budget as every other origin.
	// Cancellation still works: the caller's context governs the queue wait, and
	// the deeper timeout governs execution.
	if ctx == nil {
		ctx = context.Background()
	}
	// Spec 093 FR-012/P3: replay never crossed an external surface, so its sheds
	// are attributed to the internal origin rather than to whichever surface
	// asked for the replay.
	ctx = reqcontext.WithRequestSource(ctx, reqcontext.SourceInternal)

	startTime := time.Now()
	var (
		result  interface{}
		callErr error
	)
	if opts.PinEpoch {
		result, callErr = client.CallToolOnEpoch(ctx, originalCall.ToolName, callArgs, opts.Epoch)
	} else {
		result, callErr = client.CallTool(ctx, originalCall.ToolName, callArgs)
	}
	duration := time.Since(startTime)
	if callErr != nil && (errors.Is(callErr, managed.ErrConnectionGenerationChanged) || errors.Is(callErr, managed.ErrDispatchRecheckRefused)) {
		return nil, callErr
	}

	// Create new tool call record
	newCall := &storage.ToolCallRecord{
		ID:         fmt.Sprintf("%d-%s", time.Now().UnixNano(), originalCall.ToolName),
		ServerID:   originalCall.ServerID,
		ServerName: originalCall.ServerName,
		ToolName:   originalCall.ToolName,
		Arguments:  callArgs,
		Duration:   duration.Nanoseconds(),
		Timestamp:  time.Now(),
		ConfigPath: cfgPath,
	}

	if callErr != nil {
		newCall.Error = callErr.Error()
	} else {
		newCall.Response = result
	}

	// Store the new tool call
	if _, err := storageManager.RecordReplayedToolCallIfIncarnation(newCall, callInc, originalCall.ID); err != nil {
		r.logger.Warn("Failed to record replayed tool call", zap.Error(err))
	}

	// Spec 093 FR-011: a shed is backpressure, not a completed replay. Flattening
	// it into the record's Error field and returning nil made the REST endpoint
	// answer 200 success:true for a call that never ran; the typed identity is
	// returned instead so the handler can map it to 429 + Retry-After. Other
	// upstream errors keep the existing "replay ran, the tool failed" contract.
	if callErr != nil {
		var limitErr *limiter.LimitError
		if errors.As(callErr, &limitErr) && limitErr.Shed() {
			return nil, callErr
		}
	}

	// Convert to contract type
	return &contracts.ToolCallRecord{
		ID:                 newCall.ID,
		ServerID:           newCall.ServerID,
		ServerName:         newCall.ServerName,
		ToolName:           newCall.ToolName,
		Arguments:          newCall.Arguments,
		Response:           newCall.Response,
		Error:              newCall.Error,
		Duration:           newCall.Duration,
		Timestamp:          newCall.Timestamp,
		ConfigPath:         newCall.ConfigPath,
		RequestID:          newCall.RequestID,
		Annotations:        convertToolAnnotations(newCall.Annotations),
		ResponseTruncated:  newCall.ResponseTruncated,
		ResponseBytes:      newCall.ResponseBytes,
		ArgumentsTruncated: newCall.ArgumentsTruncated,
	}, nil
}

// GetToolCallsBySession returns tool calls filtered by session ID.
//
// scope restricts the result to a set of server names (nil = unrestricted). It
// is pushed down into storage so it lands in the same pass that computes
// `total` (#1166 follow-up).
func (r *Runtime) GetToolCallsBySession(sessionID string, limit, offset int, scope storage.ToolCallScope) ([]*contracts.ToolCallRecord, int, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	storageRecords, total, err := r.storageManager.GetToolCallsBySession(sessionID, limit, offset, scope)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to get tool calls by session: %w", err)
	}

	// Convert storage records to contract types
	records := make([]*contracts.ToolCallRecord, 0, len(storageRecords))
	for _, rec := range storageRecords {
		records = append(records, &contracts.ToolCallRecord{
			ID:                 rec.ID,
			ServerID:           rec.ServerID,
			ServerName:         rec.ServerName,
			ToolName:           rec.ToolName,
			Arguments:          rec.Arguments,
			Response:           rec.Response,
			Error:              rec.Error,
			Duration:           rec.Duration,
			Timestamp:          rec.Timestamp,
			ConfigPath:         rec.ConfigPath,
			RequestID:          rec.RequestID,
			Metrics:            convertTokenMetrics(rec.Metrics),
			ParentCallID:       rec.ParentCallID,
			ExecutionType:      rec.ExecutionType,
			MCPSessionID:       rec.MCPSessionID,
			MCPClientName:      rec.MCPClientName,
			MCPClientVersion:   rec.MCPClientVersion,
			Annotations:        convertToolAnnotations(rec.Annotations),
			ResponseTruncated:  rec.ResponseTruncated,
			ResponseBytes:      rec.ResponseBytes,
			ArgumentsTruncated: rec.ArgumentsTruncated,
		})
	}

	return records, total, nil
}

// GetRecentSessions returns recent MCP sessions.
//
// f.Status filters on the session status ("active" / "closed"); f.Profile,
// f.ClientID and f.TokenName are the Spec 108 scope filters ("-" = unattributed).
// The filters and the last-activity ordering are pushed down into storage, so
// they are applied before truncation to f.Limit.
func (r *Runtime) GetRecentSessions(f storage.SessionFilter) ([]*contracts.MCPSession, int, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	storageRecords, total, err := r.storageManager.GetRecentSessionsFiltered(f)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to get recent sessions: %w", err)
	}

	// Convert storage records to contract types
	sessions := make([]*contracts.MCPSession, 0, len(storageRecords))
	for _, rec := range storageRecords {
		sessions = append(sessions, &contracts.MCPSession{
			ID:            rec.ID,
			ClientName:    rec.ClientName,
			ClientVersion: rec.ClientVersion,
			Status:        rec.Status,
			StartTime:     rec.StartTime,
			EndTime:       rec.EndTime,
			LastActivity:  rec.LastActivity,
			ToolCallCount: rec.ToolCallCount,
			TotalTokens:   rec.TotalTokens,
			HasRoots:      rec.HasRoots,
			HasSampling:   rec.HasSampling,
			Experimental:  rec.Experimental,
			WorkspaceName: rec.WorkspaceName,
			WorkSessionID: rec.WorkSessionID,
			ClientID:      rec.ClientID,
			TokenName:     rec.TokenName,
			Profile:       rec.Profile,
			ProfileSource: rec.ProfileSource,
			From:          rec.From,
		})
	}

	// Storage already returns this order (and applies it before truncating, so
	// re-sorting here can never recover a dropped record). Kept as a cheap
	// belt-and-braces over an already-short page, and because it pins the
	// tie-break to session ID rather than leaving it to storage's key order.
	sort.SliceStable(sessions, func(i, j int) bool {
		if !sessions[i].LastActivity.Equal(sessions[j].LastActivity) {
			return sessions[i].LastActivity.After(sessions[j].LastActivity)
		}
		return sessions[i].ID < sessions[j].ID
	})

	return sessions, total, nil
}

// GetSessionByID returns a session by its ID
func (r *Runtime) GetSessionByID(sessionID string) (*contracts.MCPSession, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	rec, err := r.storageManager.GetSessionByID(sessionID)
	if err != nil {
		return nil, fmt.Errorf("failed to get session: %w", err)
	}

	return &contracts.MCPSession{
		ID:            rec.ID,
		ClientName:    rec.ClientName,
		ClientVersion: rec.ClientVersion,
		Status:        rec.Status,
		StartTime:     rec.StartTime,
		EndTime:       rec.EndTime,
		LastActivity:  rec.LastActivity,
		ToolCallCount: rec.ToolCallCount,
		TotalTokens:   rec.TotalTokens,
		HasRoots:      rec.HasRoots,
		HasSampling:   rec.HasSampling,
		Experimental:  rec.Experimental,
		WorkspaceName: rec.WorkspaceName,
		WorkSessionID: rec.WorkSessionID,
		ClientID:      rec.ClientID,
		TokenName:     rec.TokenName,
		Profile:       rec.Profile,
		ProfileSource: rec.ProfileSource,
		From:          rec.From,
	}, nil
}

// ValidateConfig validates a configuration without applying it
func (r *Runtime) ValidateConfig(cfg *config.Config) ([]config.ValidationError, error) {
	if cfg == nil {
		return nil, fmt.Errorf("config cannot be nil")
	}

	// Perform detailed validation
	return cfg.ValidateDetailed(), nil
}

// ApplyConfig applies a new configuration with hot-reload support.
//
// Spec 116: the whole apply is one config commit. The reconcile of storage and
// the upstream manager against the new server set runs inside it, so when this
// returns the live config, storage and the file agree, and no asynchronous
// reconcile holding a copy of this config can overwrite a later writer (#1558).
func (r *Runtime) ApplyConfig(newCfg *config.Config, cfgPath string) (*ConfigApplyResult, error) {
	if newCfg == nil {
		return &ConfigApplyResult{
			Success: false,
		}, fmt.Errorf("config cannot be nil")
	}

	// Migrate an unrecognized per-server trust_mode to the fail-closed tier
	// BEFORE validating, exactly as config.LoadFromFile does (GH #938). A
	// full-config apply usually round-trips whatever is already on disk, so a
	// bogus value a PREVIOUS release persisted would otherwise reject every
	// subsequent apply — including ones that have nothing to do with trust
	// tiers. The per-server write seams (POST/PATCH /api/v1/servers,
	// upstream_servers, --trust-mode) still reject a bad value outright, which
	// is where an operator is actually typing one.
	for _, n := range config.NormalizeTrustModes(newCfg) {
		r.logger.Warn("Unrecognized trust_mode in applied config; treating it as manual",
			zap.String("server", n.Server),
			zap.String("trust_mode", n.Original))
	}

	// Validate the new configuration first. It needs no lock: the caller owns
	// newCfg until it is committed.
	validationErrors := newCfg.ValidateDetailed()
	if len(validationErrors) > 0 {
		// Carry the structured errors back on the RESULT, not only inside the
		// error string (#1084). A caller cannot tell "the operator sent a bad
		// value" from "the server failed to persist" by string-matching, so the
		// REST handlers used to report every apply failure as 500 — including
		// a plainly invalid enum value, which is a 400.
		return &ConfigApplyResult{
			Success:          false,
			ValidationErrors: validationErrors,
		}, fmt.Errorf("configuration validation failed: %v", validationErrors[0].Error())
	}

	var result *ConfigApplyResult
	var fnErr error
	_, err := r.Commit("api_apply_config", func(tx *CommitTx) error {
		result, fnErr = r.applyConfigInTx(tx, newCfg, cfgPath)
		return fnErr
	})
	if err != nil {
		if fnErr == nil || result == nil {
			// The apply was valid but could not be committed (disk or storage
			// failure): nothing was published.
			result = &ConfigApplyResult{Success: false}
		}
		return result, err
	}
	return result, nil
}

// applyConfigWith is ApplyConfig for a read-modify-write of the DESIRED
// configuration: build receives a private copy of the desired config read
// INSIDE the commit lock and returns the config to apply (Spec 116 D14). A
// funnel that read the desired config before the lock and applied a copy of
// it would revert every commit that landed in between — a removed server would
// come back, a quarantine would be lowered (#1558, #1559).
//
// The destination is resolved the same way, inside the lock (review round 6):
// the funnel saves to whatever file the committed config currently lives in.
// A path read before the lock and handed in as an explicit destination would,
// after a concurrent ApplyConfig moved the file from A to B, write and
// republish A — silently reverting the move.
func (r *Runtime) applyConfigWith(build func(desired *config.Config) (*config.Config, error)) (*ConfigApplyResult, error) {
	var result *ConfigApplyResult
	var fnErr error
	_, err := r.Commit("api_apply_config", func(tx *CommitTx) error {
		cfgPath := r.funnelConfigPath()
		desired, derr := r.GetDesiredConfig()
		if derr != nil {
			fnErr = derr
			return derr
		}
		newCfg, berr := build(desired)
		if berr != nil {
			fnErr = berr
			return berr
		}
		for _, n := range config.NormalizeTrustModes(newCfg) {
			r.logger.Warn("Unrecognized trust_mode in applied config; treating it as manual",
				zap.String("server", n.Server),
				zap.String("trust_mode", n.Original))
		}
		if errs := newCfg.ValidateDetailed(); len(errs) > 0 {
			result = &ConfigApplyResult{Success: false, ValidationErrors: errs}
			fnErr = fmt.Errorf("configuration validation failed: %v", errs[0].Error())
			return fnErr
		}
		result, fnErr = r.applyConfigInTx(tx, newCfg, cfgPath)
		return fnErr
	})
	if err != nil {
		if fnErr == nil {
			result = &ConfigApplyResult{Success: false}
		}
		return result, err
	}
	return result, nil
}

// applyConfigInTx is ApplyConfig's commit body. It runs with configCommitMu
// held and only stages the change on tx; the commit pipeline writes the disk,
// storage and the snapshot.
func (r *Runtime) applyConfigInTx(tx *CommitTx, newCfg *config.Config, cfgPath string) (*ConfigApplyResult, error) {
	// Normalize the submitted config the same way LoadFromFile does before we
	// diff/save it (Spec 077 US3): fold the deprecated security.scanner_* keys
	// into security.deep_scan. The /api/v1/config/apply path bypasses
	// LoadFromFile, so without this an API apply carrying the deprecated keys
	// would re-serialize them instead of the unified deep_scan surface (SC-007).
	// Idempotent + nil-safe.
	config.MigrateDeepScanConfig(newCfg)

	// Issue #937 (review P1): gate BEFORE the diff and BEFORE the disk write.
	// The restart-required branch writes the file without publishing, so the
	// gate must run here as well as in the commit's own admission step: a
	// `PUT /api/v1/config` that adds a first-seen server must never reach disk
	// unquarantined. Gating here also means the diff reports the value that is
	// actually persisted. The gate returns a copy, so the caller's config is
	// untouched.
	newCfg = r.gateConfigForAdmission(newCfg)

	r.mu.RLock()
	live := r.cfg
	baseCfg := r.desiredCfg
	curPath := r.cfgPath
	r.mu.RUnlock()

	// Detect changes against the DESIRED config — what the caller edited — not
	// against the running one. The two differ only while a restart-gated field
	// is pending, and diffing against the running config there reported that
	// pending field as a fresh restart-required change on every subsequent
	// save: flipping a hot setting while a routing-mode switch waited for a
	// restart answered "restart required" for a change that was already live.
	if baseCfg == nil {
		baseCfg = live
	}
	result := DetectConfigChanges(baseCfg, newCfg)
	if !result.Success {
		return result, fmt.Errorf("failed to detect config changes")
	}

	// Save configuration to disk BEFORE checking if restart is required: config
	// changes that require a restart are persisted and take effect on the next
	// startup. The commit writes it in its disk step, with the self-write
	// marker armed first (config_watcher.go) and dropped if the save fails.
	//
	// The overridden fields this apply MOVED relative to its merge base are
	// the caller's edits and are persisted as they are — whatever they moved
	// to, including a serve flag's own value; a round trip of a value the
	// base already held keeps restoring the file value. The override records
	// stay: a concurrent save of the still-live config must keep restoring
	// the file value (config.PersistableConfigWithEdits).
	savePath := cfgPath
	if savePath == "" {
		savePath = curPath
	}
	tx.setDisk(&commitDiskPlan{cfg: newCfg, mergeBase: baseCfg, path: savePath})
	// A different destination becomes the commit's path (review round 5): step
	// 8 publishes it with the snapshot and r.cfgPath follows, on every branch —
	// hot, unchanged and restart-required-only — so ConfigPath, Save and
	// Reload all use the file this apply wrote. Staging it only in the disk
	// plan left the old path published, and a later reload of the old file
	// reverted the apply.
	if cfgPath != "" {
		tx.setPath(cfgPath)
	}

	// Disk is now the desired configuration, whether or not this process can
	// adopt all of it. Recorded on BOTH branches (the commit sets it once the
	// write and the storage step succeeded): a caller that read-modify-writes
	// the config has to merge onto this, not onto the live one, or the next
	// save silently reverts whatever is waiting for a restart.
	tx.setDesired(newCfg)

	// A write that puts a restart-gated field BACK to the value this process is
	// already running needs no restart, however much it changes the file — it is
	// how an operator cancels a pending switch. Diffing against the desired
	// config (right, for reporting what changed) cannot see that on its own, so
	// ask the running config directly before promising a restart.
	if result.RequiresRestart {
		if liveDiff := DetectConfigChanges(live, newCfg); liveDiff.Success && !liveDiff.RequiresRestart {
			result.RequiresRestart = false
			result.RestartReason = ""
		}
	}

	// The running config can NEVER adopt a restart-gated field: /mcp is bound to
	// its routing mode on an http.ServeMux pattern, the listener is bound, the
	// DB is open, the auth middleware and TLS chain are built. Pin those to the
	// live values and carry every hot field of the same write through.
	//
	// This matters on both branches. On the restart branch it stops the write
	// from being discarded wholesale — switching to Direct and enabling deferred
	// schemas in one operation used to leave deferred schemas off, behind a
	// "restart required" toast that did not say so. On the hot branch it stops a
	// caller that (correctly) merged its change onto the DESIRED config from
	// smuggling the still-pending value into memory.
	hotCfg := pinRestartGated(live, newCfg)

	// What this process can actually adopt, always computed against the running
	// config — never against the desired one `result` was diffed from, which can
	// hold a value that was never live. Restart-gated fields are equal by
	// construction here, so it can never come back RequiresRestart and can never
	// hit one of the detector's early returns.
	hotResult := DetectConfigChanges(live, hotCfg)
	if result.RequiresRestart {
		r.logger.Warn("Configuration changes require restart",
			zap.String("reason", result.RestartReason),
			zap.Strings("changed_fields", result.ChangedFields))

		if !hotResult.Success || len(hotResult.ChangedFields) == 0 {
			// Nothing else in this write can apply now: the commit writes the
			// file and publishes nothing.
			return result, nil
		}

		r.logger.Info("Applying the hot-reloadable half of a restart-required change",
			zap.Strings("hot_fields", hotResult.ChangedFields))
		// The hot half IS live when this returns; the restart flag and reason
		// stay set for the half that is not.
		result.AppliedImmediately = true
	}
	// Merge on every path, not only the restart one. The caller-facing diff is
	// taken against the desired config, so when a pending value is being
	// reverted (cancelling a switch) it lists only that field — and the
	// downstream side effects below key off ChangedFields, so the hot half of
	// the same write would skip its server reload and update-check re-gate.
	if hotResult.Success {
		result.ChangedFields = mergeChangedFields(result.ChangedFields, hotResult.ChangedFields)
	}

	// The hot config replaces the live one. The commit reconciles storage and
	// the manager against it before publishing (FR-005), so there is no
	// asynchronous reconcile any more.
	tx.ReplaceConfig(hotCfg)

	r.logger.Info("Applying configuration hot-reload",
		zap.Strings("changed_fields", result.ChangedFields))

	changedFields := append([]string(nil), result.ChangedFields...)
	serversChanged := contains(changedFields, "mcpServers")
	tx.publishHook(func(oldCfg, newCfg *config.Config) {
		// The path is published by step 8 (tx.setPath above). Apply live per-component side effects (logging, truncator,
		// observability cadence) — shared with the disk-reload path
		// (ReloadConfiguration) so the two config paths cannot drift.
		r.applyComponentConfigLocked(oldCfg, newCfg)
		// Apply update-check settings (Spec 079 FR-012 — hot-reloadable).
		if contains(changedFields, "update_check") {
			r.applyUpdateCheckConfig(newCfg)
		}
	})
	tx.afterCommit(func(res *CommitResult) {
		r.logger.Info("Configuration hot-reload completed successfully",
			zap.Strings("changed_fields", changedFields))

		// Issue #1458: a profile edit is live the moment the apply returns, so
		// its per-profile search index must be too, not after the next
		// discovery pass.
		if profileIndexInputsChanged(changedFields) {
			r.reconcileProfileIndexes()
		}

		r.emitConfigReloaded(r.ConfigPath())
		if serversChanged {
			r.emitServersChanged("config hot-reload", map[string]any{
				"changed_fields": changedFields,
			})
			// Re-index tools once the reconnects scheduled by the commit had a
			// moment to settle, as the asynchronous reconcile used to.
			if ctx := r.AppContext(); ctx != nil {
				go func() {
					select {
					case <-time.After(500 * time.Millisecond):
					case <-ctx.Done():
						return
					}
					if err := r.DiscoverAndIndexTools(ctx); err != nil {
						r.logger.Error("Failed to re-index tools after config apply", zap.Error(err))
					}
				}()
			}
		}
	})
	return result, nil
}

// GetConfig returns a copy of the current configuration
func (r *Runtime) GetConfig() (*config.Config, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	if r.cfg == nil {
		return nil, fmt.Errorf("config not initialized")
	}

	// Return a deep copy to prevent external modifications
	// For now, we return the same reference (caller should not modify)
	// TODO: Implement deep copy if needed
	return r.cfg, nil
}

// GetDesiredConfig returns the configuration as persisted on disk — what the
// next start will use. Identical to GetConfig() unless a restart-gated field is
// pending; callers that read-modify-write the configuration MUST merge onto this
// one, or they silently revert whatever is waiting for a restart.
//
// Shares the same aliasing caveat as GetConfig: the caller must not mutate the
// returned value in place.
func (r *Runtime) GetDesiredConfig() (*config.Config, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	src := r.desiredCfg
	if src == nil {
		src = r.cfg
	}
	if src == nil {
		return nil, fmt.Errorf("config not initialized")
	}

	// A copy, unlike GetConfig: every caller of this accessor exists to EDIT the
	// result and apply it back, and handing out the pointer would let them
	// mutate the pending configuration in place — the change would then be
	// invisible to the change detector and adopted with no diff at all.
	data, err := json.Marshal(src)
	if err != nil {
		return nil, fmt.Errorf("failed to copy desired config: %w", err)
	}
	var out config.Config
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, fmt.Errorf("failed to copy desired config: %w", err)
	}
	return &out, nil
}

// SetServedRoutingMode records the routing mode /mcp bound at startup. Called
// once, from the server as it registers the handler.
func (r *Runtime) SetServedRoutingMode(mode string) {
	r.mu.Lock()
	r.servedRoutingMode = mode
	r.mu.Unlock()
}

// ServedRoutingMode returns the mode /mcp is actually serving, or "" before the
// server has bound one.
func (r *Runtime) ServedRoutingMode() string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.servedRoutingMode
}

// Tokenizer returns the tokenizer instance.
func (r *Runtime) Tokenizer() tokens.Tokenizer {
	return r.tokenizer
}

// CalculateTokenSavings calculates token savings from using MCPProxy
func (r *Runtime) CalculateTokenSavings() (*contracts.ServerTokenMetrics, error) {
	if r.tokenizer == nil {
		return nil, fmt.Errorf("tokenizer not available")
	}

	// Get default model from config
	model := "gpt-4"
	if r.cfg.Tokenizer != nil && r.cfg.Tokenizer.DefaultModel != "" {
		model = r.cfg.Tokenizer.DefaultModel
	}

	topK := r.cfg.ToolsLimit
	if topK == 0 {
		topK = 15 // Default
	}

	// The tool lists come from the supervisor's StateView, the copy discovery
	// keeps current, not from a live tools/list on every upstream. The Web UI
	// and the tray poll GET /api/v1/activity/usage every half minute, so the
	// live calls cost one upstream round trip per server per poll (about a
	// thousand an hour for a dozen servers), and on a busy machine the poll
	// took seconds to minutes. Tokenizing every tool definition is the other
	// expensive part, so its result is kept until a server's tool definitions,
	// the model or topK change.
	serverInfos, fingerprint := r.tokenSavingsInputs()
	cacheKey := fmt.Sprintf("%s|%d|%s", model, topK, fingerprint)

	r.tokenSavingsMu.Lock()
	cached := r.tokenSavingsCache
	cachedKey := r.tokenSavingsKey
	r.tokenSavingsMu.Unlock()

	var savingsMetrics *tokens.TokenSavingsMetrics
	if cached != nil && cachedKey == cacheKey {
		savingsMetrics = cached
	} else {
		savingsCalc := tokens.NewSavingsCalculator(r.tokenizer, r.logger.Sugar(), model)
		computed, err := savingsCalc.CalculateProxySavings(serverInfos, topK)
		if err != nil {
			return nil, fmt.Errorf("failed to calculate savings: %w", err)
		}
		savingsMetrics = computed
		r.tokenSavingsMu.Lock()
		r.tokenSavingsCache = computed
		r.tokenSavingsKey = cacheKey
		r.tokenSavingsMu.Unlock()
	}

	// Convert to contracts type
	result := &contracts.ServerTokenMetrics{
		TotalServerToolListSize: savingsMetrics.TotalServerToolListSize,
		AverageQueryResultSize:  savingsMetrics.AverageQueryResultSize,
		SavedTokens:             savingsMetrics.SavedTokens,
		SavedTokensPercentage:   savingsMetrics.SavedTokensPercentage,
		PerServerToolListSizes:  copyIntMap(savingsMetrics.PerServerToolListSizes),
	}

	// Spec 109-k / audit finding F-Token: once a real retrieve_tools call has
	// completed, report its real observed average size instead of the
	// synthetic per-topK simulation above, and say so via Estimated.
	realAvgBytes, haveReal := r.realRetrieveToolsAvgRespBytes()
	resolvedSize, estimated := resolveAverageQueryResultSize(result.AverageQueryResultSize, realAvgBytes, haveReal)
	result.AverageQueryResultSize = resolvedSize
	result.Estimated = estimated
	if result.TotalServerToolListSize > 0 {
		saved := result.TotalServerToolListSize - resolvedSize
		if saved < 0 {
			saved = 0
		}
		result.SavedTokens = saved
		result.SavedTokensPercentage = float64(saved) / float64(result.TotalServerToolListSize) * 100.0
	}

	return result, nil
}

// tokenSavingsInputs builds the per-server tool lists for the token savings
// estimate from the StateView (connected servers whose discovery has
// completed), plus a fingerprint that changes whenever one of those tool sets
// does.
//
// The estimate therefore describes the tool set mcpproxy holds and serves,
// the same one GET /servers/{id}/tools lists. Two consequences differ from a
// live tools/list: a quarantined server contributes nothing (its tools are
// not published to the view and no client can reach them), and a tool set
// that discovery deliberately retained after a lenient empty result stays
// counted until an authoritative refresh replaces it.
//
// The fingerprint is a digest of exactly what the estimate tokenizes (server
// name, tool name, description, input schema). A discovery epoch plus a tool
// count would not do: the epoch is the connection token, so a
// tools/list_changed re-discovery on the same connection keeps it, and an
// edited description or schema keeps the count too. Hashing the definitions
// costs far less than tokenizing them.
func (r *Runtime) tokenSavingsInputs() ([]tokens.ServerToolInfo, string) {
	sup := r.Supervisor()
	if sup == nil || sup.StateView() == nil {
		return nil, ""
	}
	// The committed snapshot is read before the view, as GetServerTools does
	// (Spec 116 PR2): the view lags a removal commit, so a row may belong to a
	// server that no longer exists, or to the predecessor of a same-name
	// replacement. Neither is counted.
	committed := r.committedSnapshot()
	snapshot := sup.StateView().Snapshot()
	names := make([]string, 0, len(snapshot.Servers))
	for name, status := range snapshot.Servers {
		if status == nil || !status.Connected || !status.ToolsDiscovered {
			continue
		}
		if committed.absent(name) {
			continue
		}
		if inc, ok := r.ServerIncarnation(name); ok && status.Incarnation != inc {
			continue
		}
		names = append(names, name)
	}
	sort.Strings(names)

	digest := sha256.New()
	// Every field is length-prefixed so adjacent fields cannot run together.
	writeField := func(b []byte) {
		var size [8]byte
		binary.BigEndian.PutUint64(size[:], uint64(len(b)))
		digest.Write(size[:])
		digest.Write(b)
	}
	infos := make([]tokens.ServerToolInfo, 0, len(names))
	for _, name := range names {
		status := snapshot.Servers[name]
		writeField([]byte(name))
		writeField([]byte(strconv.Itoa(len(status.Tools))))
		toolInfos := make([]tokens.ToolInfo, 0, len(status.Tools))
		for _, tool := range status.Tools {
			inputSchema := tool.InputSchema
			if inputSchema == nil {
				inputSchema = map[string]interface{}{}
			}
			writeField([]byte(tool.Name))
			writeField([]byte(tool.Description))
			// encoding/json sorts map keys, so the same schema always yields
			// the same bytes. A schema that cannot be encoded falls back to a
			// marker; it cannot be tokenized as JSON either.
			schemaJSON, err := json.Marshal(inputSchema)
			if err != nil {
				schemaJSON = []byte("unencodable")
			}
			writeField(schemaJSON)
			toolInfos = append(toolInfos, tokens.ToolInfo{
				Name:        tool.Name,
				Description: tool.Description,
				InputSchema: inputSchema,
			})
		}
		infos = append(infos, tokens.ServerToolInfo{
			ServerName: name,
			ToolCount:  len(status.Tools),
			Tools:      toolInfos,
		})
	}
	return infos, hex.EncodeToString(digest.Sum(nil))
}

func copyIntMap(m map[string]int) map[string]int {
	if m == nil {
		return nil
	}
	out := make(map[string]int, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// contains checks if a string slice contains a specific string
func contains(slice []string, item string) bool {
	for _, s := range slice {
		if s == item {
			return true
		}
	}
	return false
}

// ListRegistries returns the list of available MCP server registries (Phase 7).
//
// It routes through the SAME merged source (built-in defaults + user-configured
// registries, keyed by ID) that search/add use via SetRegistriesFromConfig, so
// `mcpproxy registry list` / the Web UI never omit a built-in that is still
// searchable/addable and never show the legacy hard-coded Smithery entry instead
// of the shipped defaults (FR-006 / MCP-800 finding 2).
func (r *Runtime) ListRegistries() ([]interface{}, error) {
	r.mu.RLock()
	cfg := r.cfg
	r.mu.RUnlock()

	// Rebuild the effective catalog (defaults merged with custom) — same call the
	// search/add paths make — then read it back.
	registries.SetRegistriesFromConfig(cfg)
	merged := registries.ListRegistries()

	result := make([]interface{}, 0, len(merged))
	for i := range merged {
		reg := &merged[i]
		result = append(result, map[string]interface{}{
			"id":          reg.ID,
			"name":        reg.Name,
			"description": reg.Description,
			// Issue #1148, round 8: a custom registry source is
			// operator-configured, so its URL can carry a query credential
			// exactly as an upstream URL can. Same shared rule.
			"url":         oauth.LiveRedaction.URLValue(reg.URL),
			"servers_url": oauth.LiveRedaction.URLValue(reg.ServersURL),
			"tags":        reg.Tags,
			"protocol":    reg.Protocol,
			"count":       reg.Count,
			// MCP-866: provenance/trust so every surface can flag third-party
			// sources. "trusted" is the convenience boolean the UI reads to decide
			// whether to show the one-time third-party-registry warning.
			"provenance": reg.Provenance,
			"trusted":    reg.IsTrusted(),
		})
	}

	return result, nil
}

// registryServersCachePrefix is the stable cache-key prefix for a registry's
// cached server lists. A single RefreshRegistryCache drops every tag/query/limit
// variant under it (FR-007).
func registryServersCachePrefix(registryID string) string {
	return fmt.Sprintf("registry-servers:%s:", registryID)
}

// registryServersCacheKey keys a specific (registry, tag, query, limit) search.
func registryServersCacheKey(registryID, tag, query string, limit int) string {
	return fmt.Sprintf("%s%s:%s:%d", registryServersCachePrefix(registryID), tag, query, limit)
}

// SearchRegistryServers searches for servers in a specific registry (Phase 7).
// Results are cached per (registry, tag, query, limit) via the cache manager;
// a cached list is served while flagging its freshness (FR-007), and the
// returned *contracts.RegistryCacheInfo carries the age/stale indicator. A
// registry that requires an unconfigured API key surfaces as a wrapped
// registries.ErrRegistryKeyMissing so the caller can mark it unavailable
// without failing the overall search (FR-008).
func (r *Runtime) SearchRegistryServers(registryID, tag, query string, limit int) ([]interface{}, *contracts.RegistryCacheInfo, error) {
	r.mu.RLock()
	cfg := r.cfg
	r.mu.RUnlock()

	r.logger.Info("Registry search requested",
		zap.String("registry_id", registryID),
		zap.String("query", query),
		zap.String("tag", tag),
		zap.Int("limit", limit))

	// Initialize registries from config
	registries.SetRegistriesFromConfig(cfg)

	cacheKey := registryServersCacheKey(registryID, tag, query, limit)

	// Serve a cached server list when present, flagging its age/freshness.
	if r.cacheManager != nil {
		if rec, ok := r.cacheManager.Peek(cacheKey); ok {
			var cached []interface{}
			if err := json.Unmarshal([]byte(rec.FullContent), &cached); err == nil {
				info := &contracts.RegistryCacheInfo{
					AgeSeconds: time.Since(rec.CreatedAt).Seconds(),
					Stale:      rec.IsExpired(),
				}
				r.logger.Debug("Registry search served from cache",
					zap.String("registry_id", registryID),
					zap.Float64("age_seconds", info.AgeSeconds),
					zap.Bool("stale", info.Stale))
				return cached, info, nil
			}
		}
	}

	// Create a guesser for repository detection (with caching)
	guesser := experiments.NewGuesser(r.cacheManager, r.logger)

	// Search the registry. 30s was too tight: a single slow page in the official
	// registry's multi-page cursor walk exhausted it with no retry headroom. 60s
	// absorbs several slow/retried pages (registries.registryGet) without letting
	// a wedged registry hang the request indefinitely.
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	servers, err := registries.SearchServers(ctx, registryID, tag, query, limit, guesser)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to search registry: %w", err)
	}

	// Convert to interface slice
	result := make([]interface{}, len(servers))
	for i, server := range servers {
		serverMap := map[string]interface{}{
			"id":              server.ID,
			"name":            server.Name,
			"description":     server.Description,
			"url":             server.URL,
			"source_code_url": server.SourceCodeURL,
			"installCmd":      server.InstallCmd,
			"connectUrl":      server.ConnectURL,
			"updatedAt":       server.UpdatedAt,
			"createdAt":       server.CreatedAt,
			"registry":        server.Registry,
		}

		// Add repository info if present
		if server.RepositoryInfo != nil {
			repoInfo := make(map[string]interface{})
			if server.RepositoryInfo.NPM != nil {
				repoInfo["npm"] = map[string]interface{}{
					"exists":      server.RepositoryInfo.NPM.Exists,
					"install_cmd": server.RepositoryInfo.NPM.InstallCmd,
				}
			}
			serverMap["repository_info"] = repoInfo
		}

		result[i] = serverMap
	}

	// Cache the freshly fetched list so subsequent searches surface its age.
	// The entry is stamped internal (Spec 105 FR-002): read_cache refuses it
	// for every caller without evicting it, and the Peek above keeps serving
	// it. An unstamped entry would be legacy provenance — invalidated by the
	// first read_cache probe of this guessable key.
	var cacheInfo *contracts.RegistryCacheInfo
	if r.cacheManager != nil {
		if data, mErr := json.Marshal(result); mErr == nil {
			if sErr := r.cacheManager.StoreAs(cacheKey, "registry-servers", nil, string(data), "", len(result),
				cache.Authorization{CallerKind: cache.CallerKindInternal}); sErr != nil {
				r.logger.Warn("Failed to cache registry search", zap.Error(sErr))
			}
		}
		cacheInfo = &contracts.RegistryCacheInfo{AgeSeconds: 0, Stale: false}
	}

	r.logger.Info("Registry search completed",
		zap.String("registry_id", registryID),
		zap.Int("results", len(result)))

	return result, cacheInfo, nil
}

// RefreshRegistryCache invalidates all cached server lists for a registry,
// forcing the next search to re-fetch from the source (FR-007). Returns the
// number of cache entries dropped.
func (r *Runtime) RefreshRegistryCache(registryID string) (int, error) {
	if r.cacheManager == nil {
		return 0, nil
	}
	cleared, err := r.cacheManager.InvalidatePrefix(registryServersCachePrefix(registryID))
	if err != nil {
		return 0, fmt.Errorf("failed to refresh registry cache: %w", err)
	}
	r.logger.Info("Registry cache refreshed",
		zap.String("registry_id", registryID),
		zap.Int("cleared", cleared))
	return cleared, nil
}

// GetDockerRecoveryStatus returns the current Docker recovery status from the upstream manager
func (r *Runtime) GetDockerRecoveryStatus() *storage.DockerRecoveryState {
	if r.upstreamManager == nil {
		return nil
	}
	return r.upstreamManager.GetDockerRecoveryStatus()
}

// SetManagementService stores the management service instance. It is called
// after runtime initialization because the service is CONSTRUCTED on top of
// the Runtime (it takes one as its RuntimeOperations), not because of an
// import cycle — internal/management does not import internal/runtime.
func (r *Runtime) SetManagementService(svc management.Service) {
	if svc == nil {
		r.managementService.Store(nil)
		return
	}
	r.managementService.Store(&svc)
}

// GetManagementService returns the management service instance, or nil while
// none is installed. Safe to call from any goroutine: the field is swapped
// atomically, so a background reader (the servers.changed coalescer, the
// attention subscriber) never tears against SetManagementService.
func (r *Runtime) GetManagementService() management.Service {
	if svc := r.managementService.Load(); svc != nil {
		return *svc
	}
	return nil
}

// SetRefreshMetricsRecorder sets the metrics recorder for OAuth token refresh operations.
// This enables FR-011: OAuth refresh metrics emission.
func (r *Runtime) SetRefreshMetricsRecorder(recorder oauth.RefreshMetricsRecorder) {
	if r.refreshManager != nil {
		r.refreshManager.SetMetricsRecorder(recorder)
	}
}

// RefreshManager returns the OAuth refresh manager for health status integration.
// Returns nil if refresh manager hasn't been initialized.
func (r *Runtime) RefreshManager() *oauth.RefreshManager {
	return r.refreshManager
}

// EmitServersChanged implements the EventEmitter interface for the management service.
// This delegates to the runtime's internal event emission mechanism.
func (r *Runtime) EmitServersChanged(reason string, extra map[string]any) {
	r.emitServersChanged(reason, extra)
}

// lastOAuthDiscovery is oauth.LastDiscovery; a test replaces it to check what
// GetAllServers reports without running a sign-in.
var lastOAuthDiscovery = oauth.LastDiscovery

// GetAllServers implements RuntimeOperations interface for management service.
// Returns all servers with their current status using the Supervisor's StateView.
func (r *Runtime) GetAllServers() ([]map[string]interface{}, error) {
	r.logger.Debug("Runtime.GetAllServers called")

	// Use Supervisor's StateView for lock-free, instant reads
	supervisor := r.Supervisor()
	if supervisor == nil {
		r.logger.Warn("GetAllServers: supervisor not available, falling back to storage")
		return r.getAllServersLegacy()
	}

	stateView := supervisor.StateView()
	if stateView == nil {
		r.logger.Warn("GetAllServers: StateView not available, falling back to storage")
		return r.getAllServersLegacy()
	}

	// Spec 116 FR-017 (review round 1): the committed snapshot supplies BOTH
	// the displayed configuration and the generation/incarnation of each
	// server. The StateView lags commits, so pairing its config with the
	// snapshot's incarnation could show the old server's command or URL with
	// a same-name replacement's incarnation, which the client echoes back as
	// expected_incarnation. Read it before the StateView: the view then never
	// shows a server newer than the identity it carries.
	committed := r.committedSnapshot()

	// Get snapshot - this is lock-free and instant
	snapshot := stateView.Snapshot()
	r.logger.Debug("StateView snapshot retrieved", zap.Int("count", len(snapshot.Servers)))

	// Read the global isolation block ONCE, outside the loop: every server's
	// projection needs it to resolve the effective isolation state (GH #1142).
	var globalIsolation *config.DockerIsolationConfig
	var oauthExpiryWarningHours float64
	if cfg, err := r.GetConfig(); err == nil && cfg != nil {
		globalIsolation = cfg.DockerIsolation
		// Read here rather than via r.cfg in the loop below: the servers.changed
		// coalescer calls this from its own goroutine, and r.cfg is swapped by
		// applyConfigLocked under r.mu (data race with a concurrent apply).
		oauthExpiryWarningHours = cfg.OAuthExpiryWarningHours
	}

	if hook := r.testHooks.serverViewAfterRead; hook != nil {
		hook()
	}
	result := make([]map[string]interface{}, 0, len(snapshot.Servers))
	snapGens := committed.gens()
	for _, serverStatus := range snapshot.Servers {
		// Spec 116 PR2 review round 7: a server the committed snapshot no
		// longer configures is a removed server the view has not caught up
		// with; listing it would offer unbound rows (no incarnation).
		if serverStatus == nil || committed.absent(serverStatus.Name) {
			continue
		}
		serverStatus = committed.pairStatus(serverStatus)
		// Read once per server (after the nil guard above): concurrent tool
		// calls set this flag, and the stored-row probe and the health input
		// below must see the same value.
		callTimeOAuthRequired := r.callTimeOAuthRequired(serverStatus.Name)
		// Convert StateView ServerStatus to API response format
		connected := serverStatus.Connected
		connecting := strings.EqualFold(serverStatus.State, "connecting")

		status := serverStatus.State
		if status == "" {
			if serverStatus.Enabled {
				if connecting {
					status = "connecting"
				} else if connected {
					status = "ready"
				} else {
					status = "disconnected"
				}
			} else {
				status = "disabled"
			}
		}

		// Extract created time and config fields
		var created time.Time
		var url, command, protocol string
		var oauthServerKey string
		var oauthConfig map[string]interface{}
		var authenticated bool
		var oauthStatus string // OAuth status: "authenticated", "expired", "error", "none"
		var tokenExpiresAt time.Time
		var hasRefreshToken bool
		// registration is the server's stored OAuth record (a sign-in, or a
		// dynamic client registration without one), nil otherwise.
		var registration *storage.OAuthTokenRecord
		// oauthUndecryptable is the coded error for a stored OAuth row the
		// configured key cannot decrypt (Spec 123 FR-031), nil otherwise.
		var oauthUndecryptable error
		if serverStatus.Config != nil {
			created = serverStatus.Config.Created
			url = serverStatus.Config.URL
			command = serverStatus.Config.Command
			protocol = serverStatus.Config.Protocol

			// Serialize OAuth config if present (explicit config)
			if serverStatus.Config.OAuth != nil {
				oauthConfig = map[string]interface{}{
					"client_id": serverStatus.Config.OAuth.ClientID,
					// Raw here; every read door masks it (oauth.RedactServerSecretFields).
					"client_secret":     serverStatus.Config.OAuth.ClientSecret,
					"redirect_uri":      serverStatus.Config.OAuth.RedirectURI,
					"callback_base_url": serverStatus.Config.OAuth.CallbackBaseURL,
					"scopes":            serverStatus.Config.OAuth.Scopes,
					"extra_params":      serverStatus.Config.OAuth.ExtraParams,
					"pkce_enabled":      serverStatus.Config.OAuth.PKCEEnabled,
					// Spec 113-b discovery overrides (not secret; omitted when empty by the contracts projection)
					"authorization_endpoint":   serverStatus.Config.OAuth.AuthorizationEndpoint,
					"token_endpoint":           serverStatus.Config.OAuth.TokenEndpoint,
					"registration_endpoint":    serverStatus.Config.OAuth.RegistrationEndpoint,
					"auth_server_metadata_url": serverStatus.Config.OAuth.AuthServerMetadataURL,
				}
				if enabled := serverStatus.Config.OAuth.RefreshReplayEnabled; enabled != nil {
					oauthConfig["refresh_replay_enabled"] = *enabled
				}
				if skip := serverStatus.Config.OAuth.SkipIssuerValidation; skip != nil {
					oauthConfig["skip_issuer_validation"] = *skip
				}
			}

			// GH #1172: a token record left behind by an earlier OAuth login
			// is not evidence about a server that now authenticates with a
			// static Authorization header — see StoredOAuthTokenInPlay.
			tokenInPlay := r.StoredOAuthTokenInPlay(serverStatus.Name, serverStatus.Config)

			// Check if server has valid OAuth token in storage
			// IMPORTANT: This runs for ALL servers with a URL, including autodiscovery servers
			// PersistentTokenStore uses serverKey (name + URL hash), not just server name
			// We need to generate the same key format: "servername_hash16"
			if shouldProbeStoredOAuthRow(url, r.storageManager != nil, tokenInPlay, callTimeOAuthRequired) {
				r.logger.Debug("Checking OAuth token in storage",
					zap.String("server", serverStatus.Name),
					// #1158: the configured upstream URL routinely carries a
					// `?token=` credential; the host and path stay readable.
					zap.String("url", oauth.AuditRedaction.URLValue(url)),
					zap.Bool("has_explicit_oauth_config", serverStatus.Config.OAuth != nil))

				// Generate server key matching PersistentTokenStore format.
				// The token is stored under the URL with references resolved, so
				// prefer the manager's URL-matched resolved key (live or
				// remembered for disabled servers when env/file references still
				// match) over one built from the configured text (issues #2445, #2461, #2477).
				// Reuse this key for refresh-health below so each server resolves at most once per list.
				oauthServerKey = r.statusOAuthServerKey(serverStatus.Name, url)
				serverKey := oauthServerKey

				r.logger.Debug("Generated OAuth token lookup key",
					zap.String("server", serverStatus.Name),
					zap.String("server_key", serverKey))

				token, err := r.storageManager.GetOAuthToken(serverKey)
				r.logger.Debug("OAuth token lookup result",
					zap.String("server", serverStatus.Name),
					zap.String("server_key", serverKey),
					zap.Bool("token_nil", token == nil),
					zap.Error(err))

				// Spec 123 FR-031: a row the configured key cannot decrypt is
				// present but unusable. It identifies an OAuth server, it is
				// not authenticated, and its reason goes to the health detail
				// and the diagnostics code instead of a "log in" status.
				if oauth.IsTokenUndecryptable(err) {
					oauthUndecryptable = oauth.TokenUndecryptableError(serverStatus.Name, err)
					if oauthConfig == nil {
						oauthConfig = map[string]interface{}{"autodiscovery": true}
					}
					oauthStatus = string(oauth.OAuthStatusError)
				} else if !tokenInPlay {
					// Probed only for the undecryptable outcome (a call-time
					// sign-in need on a static-header server): a readable
					// leftover row is still not evidence about this server.
				} else if err == nil && token != nil && token.AccessToken != "" {
					authenticated = true
					tokenExpiresAt = token.ExpiresAt
					hasRefreshToken = token.RefreshToken != ""
					registration = token
					r.logger.Info("OAuth token found for server",
						zap.String("server", serverStatus.Name),
						zap.String("server_key", serverKey),
						zap.Time("expires_at", token.ExpiresAt),
						zap.Bool("has_refresh_token", hasRefreshToken))

					// For autodiscovery servers (no explicit OAuth config), create minimal oauthConfig
					if oauthConfig == nil {
						oauthConfig = map[string]interface{}{
							"autodiscovery": true,
						}
					}

					// Add token expiration info to oauth config
					if !token.ExpiresAt.IsZero() {
						oauthConfig["token_expires_at"] = token.ExpiresAt.Format(time.RFC3339)
						// Check if token is expired
						isValid := time.Now().Before(token.ExpiresAt)
						oauthConfig["token_valid"] = isValid
						if isValid {
							oauthStatus = string(oauth.OAuthStatusAuthenticated)
						} else {
							oauthStatus = string(oauth.OAuthStatusExpired)
						}
					} else {
						// No expiration means token is valid indefinitely
						oauthConfig["token_valid"] = true
						oauthStatus = string(oauth.OAuthStatusAuthenticated)
					}
				} else {
					// A DCR-only record still identifies an autodiscovered OAuth
					// server, but is not evidence of a completed login.
					if err == nil && token != nil && oauthConfig == nil {
						oauthConfig = map[string]interface{}{"autodiscovery": true}
					}
					if err == nil && token != nil {
						registration = token
					}
					// No access token - check if OAuth config exists to determine status
					if oauthConfig != nil {
						oauthStatus = string(oauth.OAuthStatusNone)
					}
				}
			}
		}

		// Check for OAuth error in last_error - this indicates OAuth autodiscovery detected
		// an OAuth-required server that has no token (user needs to authenticate)
		if oauthStatus != string(oauth.OAuthStatusExpired) && serverStatus.LastError != "" {
			if oauth.IsOAuthError(serverStatus.LastError) && !health.IsConnectionFailure(serverStatus.LastError) {
				// If we have no oauthConfig yet, this is an autodiscovery server that needs OAuth
				if oauthConfig == nil {
					oauthConfig = map[string]interface{}{
						"autodiscovery": true,
					}
					// Set status to "none" - user hasn't authenticated yet
					oauthStatus = string(oauth.OAuthStatusNone)
				} else {
					// Has config but error - token might be invalid
					oauthStatus = string(oauth.OAuthStatusError)
				}
			}
		}

		// A logout deletes the record that identified an autodiscovered OAuth
		// server, and the server is not dialed again to rediscover it. It
		// still needs a sign-in, so keep reporting it as an OAuth server
		// (issue #2488).
		if oauthConfig == nil && r.signedOutOfDiscoveredOAuth(serverStatus.Name) {
			oauthConfig = map[string]interface{}{"autodiscovery": true}
			oauthStatus = string(oauth.OAuthStatusNone)
		}

		// Read-only OAuth state next to the configured block: the client a
		// dynamic registration stored and what discovery last found. Never a
		// token or a secret.
		if oauthConfig != nil {
			// A configured client_id (even a ${…} reference, stored resolved)
			// means no dynamic registration happens, so only report one when
			// none is configured.
			staticClient := serverStatus.Config != nil && serverStatus.Config.OAuth != nil && serverStatus.Config.OAuth.ClientID != ""
			if registration != nil && registration.ClientID != "" && !staticClient {
				oauthConfig["registered_client_id"] = registration.ClientID
				oauthConfig["registered_redirect_uri"] = registration.RedirectURI
			}
			if hasRefreshToken {
				oauthConfig["has_refresh_token"] = true
			}
			if d := lastOAuthDiscovery(serverStatus.Config); d != nil {
				oauthConfig["discovery"] = d
			}
		}

		// Audit F12: mcp-go's streamable-HTTP transport wraps a send failure with
		// the same "failed to send request" text at two nesting levels, so the
		// error the UI shows repeats itself. Collapse adjacent duplicate wrappers
		// once, here, so every consumer (Web UI, tray, CLI) gets the clean chain.
		lastError := stringutil.CollapseRepeatedErrorWrappers(serverStatus.LastError)

		// #1064: a quarantined server's tools are not available to an agent --
		// every dispatch is refused and the search index is purged (#1061) --
		// but the stale pre-quarantine count survives in the StateView because
		// the supervisor re-sticks it on reconcile and AddServer re-dials the
		// server for inspection. Zero it here, at the wire boundary, so every
		// consumer of this projection agrees with the index.
		availableToolCount := serverStatus.ToolCount
		if serverStatus.Quarantined {
			availableToolCount = 0
		}

		serverMap := map[string]interface{}{
			"id":              serverStatus.Name,
			"name":            serverStatus.Name,
			"url":             url,
			"command":         command,
			"protocol":        protocol,
			"enabled":         serverStatus.Enabled,
			"quarantined":     serverStatus.Quarantined,
			"created":         created,
			"connected":       connected,
			"connecting":      connecting,
			"tool_count":      availableToolCount,
			"last_error":      lastError,
			"status":          status,
			"should_retry":    false,
			"retry_count":     serverStatus.RetryCount,
			"last_retry_time": nil,
			"oauth":           oauthConfig,
			"authenticated":   authenticated,
		}

		// Expose config fields the UI needs for edit mode (args, working
		// dir, isolation overrides, headers, env). These used to be
		// dropped on the floor here, so the tray/webui could not
		// round-trip stdio server configuration or display the auth
		// headers attached to HTTP servers.
		if serverStatus.Config != nil {
			if len(serverStatus.Config.Args) > 0 {
				serverMap["args"] = serverStatus.Config.Args
			}
			if serverStatus.Config.WorkingDir != "" {
				serverMap["working_dir"] = serverStatus.Config.WorkingDir
			}
			if len(serverStatus.Config.Headers) > 0 {
				// Headers are redacted at the httpapi/MCP serialization
				// boundary (see Server.redactServerSecrets) — emit the
				// raw values here so reveal-secret-headers users still
				// see plaintext.
				serverMap["headers"] = serverStatus.Config.Headers
			}
			if len(serverStatus.Config.Env) > 0 {
				serverMap["env"] = serverStatus.Config.Env
			}
			if isoMap, effMap := buildIsolationMaps(globalIsolation, serverStatus.Config); isoMap != nil {
				serverMap["isolation"] = isoMap
				serverMap["isolation_effective"] = effMap
			}
		}

		// Add reconnect_on_use from config
		if serverStatus.Config != nil && serverStatus.Config.ReconnectOnUse {
			serverMap["reconnect_on_use"] = true
		}

		// Spec 116 FR-017: the committed generation and incarnation, so a
		// client can bind an approval to the server identity it rendered
		// (expected_incarnation).
		addServerGenerationFields(serverMap, snapGens, serverStatus.Name)

		// MCP-2940: surface the per-server auto-approve intent so the REST GET
		// payload (and SSE servers.changed embed) can drive the Web UI toggle.
		// Tri-state *bool — only emit the key when set so the projection stays
		// nil for servers that never configured it.
		if serverStatus.Config != nil && serverStatus.Config.AutoApproveToolChanges != nil {
			serverMap["auto_approve_tool_changes"] = *serverStatus.Config.AutoApproveToolChanges
		}

		// F9: surface the per-server expose_prompts override so the REST GET
		// payload can read back a configured value. Tri-state *bool — only emit
		// the key when set so the projection stays nil for servers that never
		// configured it.
		if serverStatus.Config != nil && serverStatus.Config.ExposePrompts != nil {
			serverMap["expose_prompts"] = *serverStatus.Config.ExposePrompts
		}
		if serverStatus.Config != nil && serverStatus.Config.ExposeResources != nil {
			serverMap["expose_resources"] = *serverStatus.Config.ExposeResources
		}
		if serverStatus.Config != nil && serverStatus.Config.ExposeSkills != nil {
			serverMap["expose_skills"] = *serverStatus.Config.ExposeSkills
		}
		if serverStatus.Config != nil && len(serverStatus.Config.ClientFeatures) > 0 {
			serverMap["client_features"] = append([]string(nil), serverStatus.Config.ClientFeatures...)
		}

		// Spec 112: surface the forward_headers allowlist (names only).
		if serverStatus.Config != nil && len(serverStatus.Config.ForwardHeaders) > 0 {
			serverMap["forward_headers"] = append([]string(nil), serverStatus.Config.ForwardHeaders...)
		}
		if serverStatus.Config != nil && len(serverStatus.Config.DependsOn) > 0 {
			serverMap["depends_on"] = append([]string(nil), serverStatus.Config.DependsOn...)
		}
		if serverStatus.Config != nil && serverStatus.Config.ToolArgumentErrorMode != "" {
			serverMap["tool_argument_error_mode"] = serverStatus.Config.ToolArgumentErrorMode
		}

		// Spec 086: surface the per-server trust tier so the REST GET payload
		// (and SSE servers.changed embed) can read back the persisted mode, in
		// parity with its deprecated predecessor auto_approve_tool_changes.
		// The RAW configured value is emitted — resolution of empty/unknown
		// values stays with config.EffectiveTrustMode() so the wire contract
		// keeps distinguishing "never configured" (omitted) from an explicit
		// mode. Omitted when empty.
		if serverStatus.Config != nil && serverStatus.Config.TrustMode != "" {
			serverMap["trust_mode"] = serverStatus.Config.TrustMode
		}

		// MCP-3322: surface the per-server init_timeout override so the REST GET
		// payload (and SSE servers.changed embed) can read it back. Emitted as a
		// duration string (e.g. "2m0s"); omitted when unset so the projection
		// stays nil for servers that inherit the global default.
		if serverStatus.Config != nil && serverStatus.Config.InitTimeout != nil {
			serverMap["init_timeout"] = serverStatus.Config.InitTimeout.Duration().String()
		}

		// MCP-901: carry registry provenance through to the REST/SSE projection
		// so the approval/quarantine view can show a server's origin. Empty for
		// manually-configured servers.
		if serverStatus.Config != nil {
			if serverStatus.Config.SourceRegistryID != "" {
				serverMap["source_registry_id"] = serverStatus.Config.SourceRegistryID
			}
			if serverStatus.Config.SourceRegistryProvenance != "" {
				serverMap["source_registry_provenance"] = serverStatus.Config.SourceRegistryProvenance
			}
		}

		// Spec 044: include structured diagnostic error when available.
		if serverStatus.Diagnostic != nil {
			d := serverStatus.Diagnostic
			diagMap := map[string]interface{}{
				"code":        d.Code,
				"severity":    d.Severity,
				"cause":       d.Cause,
				"detected_at": d.DetectedAt,
			}
			if entry, ok := diagnostics.Get(d.Code); ok {
				// MCP-2909: prefer the runtime-aware remediation when present so
				// the user sees the detected runtime + recommended image instead
				// of the generic catalog message.
				if d.Remediation != "" {
					diagMap["user_message"] = d.Remediation
				} else {
					diagMap["user_message"] = entry.UserMessage
				}
				diagMap["fix_steps"] = entry.FixSteps
				diagMap["docs_url"] = entry.DocsURL
			}
			serverMap["diagnostic"] = diagMap
			serverMap["error_code"] = string(d.Code)
		}

		// Spec 123 FR-031: an undecryptable stored OAuth row is the cause to
		// report while the server is not connected, whatever the last dial
		// error says (a parked "login required" is exactly what must not be
		// shown for it).
		setUndecryptableDiagnostic := func() {
			code := diagnostics.OAuthTokenUndecryptable
			cause := oauthUndecryptable.Error()
			if len(cause) > 256 {
				cause = stringutil.UTF8Prefix(cause, 256) + "..."
			}
			diagMap := map[string]interface{}{
				"code":        code,
				"cause":       cause,
				"detected_at": time.Now(),
			}
			if entry, ok := diagnostics.Get(code); ok {
				diagMap["severity"] = entry.Severity
				diagMap["user_message"] = entry.UserMessage
				diagMap["fix_steps"] = entry.FixSteps
				diagMap["docs_url"] = entry.DocsURL
			}
			serverMap["diagnostic"] = diagMap
			serverMap["error_code"] = string(code)
		}
		if oauthUndecryptable != nil && !connected {
			setUndecryptableDiagnostic()
		}

		// Add OAuth status fields if available
		if oauthStatus != "" {
			serverMap["oauth_status"] = oauthStatus
		}
		if !tokenExpiresAt.IsZero() {
			serverMap["token_expires_at"] = tokenExpiresAt
		}

		// Add user_logged_out flag from managed client
		// This indicates if the user explicitly logged out, which prevents auto-reconnection
		var userLoggedOut bool
		var signInURL, signInMessage string
		// MCP-2084: call-time OAuth requirement — set when an anonymously-connected
		// server rejected a tools/call with "authorization required". Drives a
		// proactive Sign-in CTA even though the server looks connected.
		// (callTimeOAuthRequired was read once at the top of this iteration.)
		if r.upstreamManager != nil {
			if client, exists := r.upstreamManager.GetClient(serverStatus.Name); exists && client != nil {
				userLoggedOut = client.IsUserLoggedOut()
				signInURL, signInMessage = client.PendingURLSignIn()
			}
		}
		serverMap["user_logged_out"] = userLoggedOut

		// Calculate unified health status
		healthConfig := health.DefaultHealthConfig()
		if oauthExpiryWarningHours > 0 {
			healthConfig.ExpiryWarningDuration = time.Duration(oauthExpiryWarningHours * float64(time.Hour))
		}

		healthInput := health.HealthCalculatorInput{
			Name:        serverStatus.Name,
			Enabled:     serverStatus.Enabled,
			Quarantined: serverStatus.Quarantined,
			State:       serverStatus.State,
			Connected:   connected,
			LastError:   lastError,
			// Only a URL-addressed server has an endpoint the user can edit; a
			// stdio server's own network failures must not offer "Edit URL".
			HasEndpointURL:        url != "",
			OAuthRequired:         oauthConfig != nil,
			OAuthStatus:           oauthStatus,
			HasRefreshToken:       hasRefreshToken,
			UserLoggedOut:         userLoggedOut,
			CallTimeOAuthRequired: callTimeOAuthRequired,
			SignInURL:             signInURL,
			SignInMessage:         signInMessage,
			ToolCount:             availableToolCount,
			MissingSecret:         health.ExtractMissingSecret(lastError),
			OAuthConfigErr:        health.ExtractOAuthConfigError(lastError),
			// GH #1145: a permanently parked server must not render as a
			// generic "Connection error" that looks like it is still retrying.
			RetryStopped:       serverStatus.RetryStopped,
			RetryStoppedCode:   serverStatus.RetryStoppedCode,
			RetryStoppedReason: serverStatus.RetryStoppedReason,
			RetryCount:         serverStatus.RetryCount,
		}
		healthInput.NetworkFailure, healthInput.NetworkGaveUp, healthInput.NextRetryAt = r.NetworkRetryState(serverStatus.Name)
		if oauthUndecryptable != nil {
			healthInput.OAuthTokenUndecryptable = oauth.TokenUndecryptableDetail(oauthUndecryptable)
		}
		// Spec 113-d: rolling tool-call failure rate (same source at all sites).
		if r.upstreamManager != nil {
			healthInput.CallsInWindow, healthInput.CallFailuresInWindow, healthInput.DominantCallFailureKind =
				r.upstreamManager.CallStats(serverStatus.Name)
		}
		if !tokenExpiresAt.IsZero() {
			healthInput.TokenExpiresAt = &tokenExpiresAt
		}

		// T032: Wire refresh state into health calculation (Spec 023)
		if refreshState := r.healthRefreshStateWithKey(serverStatus.Name, serverStatus.Config, oauthServerKey); refreshState != nil {
			healthInput.RefreshState = health.RefreshState(refreshState.State)
			healthInput.RefreshRetryCount = refreshState.RetryCount
			healthInput.RefreshLastError = refreshState.LastError
			healthInput.RefreshNextAttempt = refreshState.NextAttempt
		}

		if r.upstreamManager != nil {
			if w := r.upstreamManager.ServiceWait(serverStatus.Name); w != nil {
				healthInput.WaitingForService, healthInput.ServiceWaitDetail, healthInput.ServiceWaitProblem = w.Service, w.Detail, w.Problem
			}
		}

		healthStatus := health.CalculateHealth(healthInput, healthConfig)
		serverMap["health"] = healthStatus
		// Spec 123 FR-031: a connected server whose sign-in need met the
		// undecryptable row reports the same diagnostic a disconnected one does
		// (health says configure; the diagnostic must not disagree).
		if oauthUndecryptable != nil && connected && health.IsOAuthTokenUndecryptable(healthStatus) {
			setUndecryptableDiagnostic()
		}

		// GH #1145: agents and the CLI read these directly rather than parsing
		// the health summary. Emitted only when set, so the payload shape is
		// unchanged for every healthy or ordinarily-failing server.
		if serverStatus.RetryStopped {
			serverMap["retry_stopped"] = true
			serverMap["retry_stopped_code"] = serverStatus.RetryStoppedCode
			serverMap["retry_stopped_reason"] = serverStatus.RetryStoppedReason
		}

		// M-005: Log health status for debugging
		r.logger.Debug("Server health calculated",
			zap.String("server", serverStatus.Name),
			zap.String("level", healthStatus.Level),
			zap.String("admin_state", healthStatus.AdminState),
			zap.String("summary", healthStatus.Summary),
		)

		result = append(result, serverMap)
	}

	// Stable alphabetical order by name — StateView is backed by a map, so
	// iteration order is non-deterministic. UI consumers (tray, web) expect
	// a stable list so the "Servers Needing Attention" and similar filtered
	// views don't shuffle between polls.
	sort.SliceStable(result, func(i, j int) bool {
		ni, _ := result[i]["name"].(string)
		nj, _ := result[j]["name"].(string)
		return ni < nj
	})

	r.logger.Debug("GetAllServers completed", zap.Int("server_count", len(result)))
	return result, nil
}

// committedView is one committed configuration snapshot that a server list
// reads both the displayed configuration and the incarnation from (Spec 116
// FR-017, review round 1). A nil view (no config service) pairs nothing and
// offers no generation.
type committedView struct{ snap *configsvc.Snapshot }

func (r *Runtime) committedSnapshot() committedView {
	if r.configSvc == nil {
		return committedView{}
	}
	return committedView{snap: r.configSvc.Current()}
}

func (v committedView) gens() map[string]configsvc.ServerGen {
	if v.snap == nil {
		return nil
	}
	return v.snap.ServerGenerations
}

// pairConfig returns the committed configuration of sc's server when the
// snapshot has it, else sc unchanged (a row the snapshot does not carry gets
// no generation either).
func (v committedView) pairConfig(sc *config.ServerConfig) *config.ServerConfig {
	if v.snap == nil || sc == nil {
		return sc
	}
	if cs := v.snap.GetServer(sc.Name); cs != nil {
		return cs
	}
	return sc
}

// absent reports whether the committed snapshot authoritatively has no server
// named name: a snapshot a commit published (it carries generations) that does
// not configure it. Between a removal and a same-name re-add the StateView can
// still hold the removed server's row and tools, and there is no incarnation
// to bind a decision on them to (Spec 116 PR2 review round 7), so readers
// serve nothing for an absent server. A snapshot without generations (a
// fixture or pre-boot state) is not authoritative and reports nothing absent.
func (v committedView) absent(name string) bool {
	return v.snap != nil && v.snap.Config != nil && v.snap.ServerGenerations != nil && v.snap.GetServer(name) == nil
}

// pairStatus returns a copy of st whose configuration (and the enabled and
// quarantined flags projected from it) is the committed one, so the row's
// command, URL and quarantine state belong to the incarnation it carries.
func (v committedView) pairStatus(st *stateview.ServerStatus) *stateview.ServerStatus {
	if v.snap == nil || st == nil {
		return st
	}
	cs := v.snap.GetServer(st.Name)
	if cs == nil {
		return st
	}
	paired := *st
	paired.Config = cs
	paired.Enabled = cs.Enabled
	paired.Quarantined = cs.Quarantined
	return &paired
}

// addServerGenerationFields adds "generation" and "incarnation" (Spec 116
// FR-017) to a server payload when the server has a committed stamp.
func addServerGenerationFields(m map[string]interface{}, gens map[string]configsvc.ServerGen, name string) {
	if g, ok := gens[name]; ok {
		m["generation"] = g.Gen
		m["incarnation"] = g.Incarnation
	}
}

// getAllServersLegacy is the storage-based fallback implementation.
func (r *Runtime) getAllServersLegacy() ([]map[string]interface{}, error) {
	r.logger.Warn("Using legacy storage-based GetAllServers (slow path)")

	// Check if storage manager is available
	if r.storageManager == nil {
		r.logger.Warn("getAllServersLegacy: storage manager is nil")
		return []map[string]interface{}{}, nil
	}

	committed := r.committedSnapshot()

	// Get all configured servers from storage
	servers, err := r.storageManager.ListUpstreamServers()
	if err != nil {
		return nil, fmt.Errorf("failed to get servers from storage: %w", err)
	}

	if hook := r.testHooks.serverViewAfterRead; hook != nil {
		hook()
	}
	// Get connection status from upstream manager
	result := make([]map[string]interface{}, 0, len(servers))
	snapGens := committed.gens()
	for _, srv := range servers {
		srv = committed.pairConfig(srv)
		serverInfo := map[string]interface{}{
			"id":          srv.Name,
			"name":        srv.Name,
			"url":         srv.URL,
			"command":     srv.Command,
			"protocol":    srv.Protocol,
			"enabled":     srv.Enabled,
			"quarantined": srv.Quarantined,
			"created":     srv.Created,
			"connected":   false,
			"connecting":  false,
			"tool_count":  0,
			"status":      "unknown",
		}

		// MCP-901: registry provenance in parity with the StateView path.
		if srv.SourceRegistryID != "" {
			serverInfo["source_registry_id"] = srv.SourceRegistryID
		}
		if srv.SourceRegistryProvenance != "" {
			serverInfo["source_registry_provenance"] = srv.SourceRegistryProvenance
		}

		// Spec 116 FR-017: generation and incarnation in parity with the
		// StateView path.
		addServerGenerationFields(serverInfo, snapGens, srv.Name)

		// MCP-2940: per-server auto-approve intent in parity with the
		// StateView path. Tri-state *bool — only emit when set.
		if srv.AutoApproveToolChanges != nil {
			serverInfo["auto_approve_tool_changes"] = *srv.AutoApproveToolChanges
		}

		// F9: per-server expose_prompts override in parity with the StateView
		// path. Tri-state *bool — only emit when set.
		if srv.ExposePrompts != nil {
			serverInfo["expose_prompts"] = *srv.ExposePrompts
		}
		if srv.ExposeResources != nil {
			serverInfo["expose_resources"] = *srv.ExposeResources
		}
		if srv.ExposeSkills != nil {
			serverInfo["expose_skills"] = *srv.ExposeSkills
		}
		if len(srv.ClientFeatures) > 0 {
			serverInfo["client_features"] = append([]string(nil), srv.ClientFeatures...)
		}

		// Spec 112: forward_headers allowlist in parity with the StateView path.
		if len(srv.ForwardHeaders) > 0 {
			serverInfo["forward_headers"] = append([]string(nil), srv.ForwardHeaders...)
		}
		if len(srv.DependsOn) > 0 {
			serverInfo["depends_on"] = append([]string(nil), srv.DependsOn...)
		}
		if srv.ToolArgumentErrorMode != "" {
			serverInfo["tool_argument_error_mode"] = srv.ToolArgumentErrorMode
		}

		// Spec 086: per-server trust tier in parity with the StateView path.
		// Raw configured value; omitted when never configured.
		if srv.TrustMode != "" {
			serverInfo["trust_mode"] = srv.TrustMode
		}

		// Try to get connection status
		if r.upstreamManager != nil {
			if client, exists := r.upstreamManager.GetClient(srv.Name); exists && client != nil {
				serverInfo["connected"] = client.IsConnected()
				// Skip slow tool count in legacy path
				serverInfo["tool_count"] = 0
			}
		}

		result = append(result, serverInfo)
	}

	return result, nil
}

// GetServerTools implements RuntimeOperations interface for management service.
// Returns all tools for a specific upstream server from StateView cache (lock-free read).
func (r *Runtime) GetServerTools(serverName string) ([]map[string]interface{}, error) {
	r.logger.Debug("Runtime.GetServerTools called", zap.String("server", serverName))

	// Use Supervisor's StateView for lock-free, instant reads
	if r.supervisor == nil {
		return nil, fmt.Errorf("supervisor not available")
	}

	stateView := r.supervisor.StateView()
	if stateView == nil {
		return nil, fmt.Errorf("StateView not available")
	}

	// Spec 116 PR2 review round 7: read the committed snapshot before the
	// view. A server it does not configure was removed (and not yet re-added):
	// the view may still hold its tools, but they have no incarnation a
	// decision could bind to, so the read answers not found rather than
	// serving them unbound.
	if r.committedSnapshot().absent(serverName) {
		return nil, fmt.Errorf("server not found: %s", serverName)
	}

	// Get snapshot - this is lock-free and instant
	snapshot := stateView.Snapshot()
	serverStatus, exists := snapshot.Servers[serverName]
	if !exists {
		return nil, fmt.Errorf("server not found: %s", serverName)
	}

	// Spec 116 PR2 review round 6 (FR-017): the REST listings stamp these
	// tools with the server's COMMITTED incarnation, read before this call.
	// The StateView lags the commit, and a remove + same-name re-add leaves
	// it holding the removed server's definitions until reconcile catches up.
	// Its tools are served only when the view was reconciled from the
	// committed incarnation; otherwise they belong to a server that no longer
	// exists, and the listing falls through to the index below, which the
	// removal commit purged and which holds only the replacement's tools.
	viewTools := serverStatus.Tools
	if committedInc, ok := r.ServerIncarnation(serverName); ok && serverStatus.Incarnation != committedInc {
		r.logger.Debug("GetServerTools: StateView lags the committed incarnation; not serving its tools",
			zap.String("server", serverName),
			zap.Int64("view_incarnation", serverStatus.Incarnation),
			zap.Int64("committed_incarnation", committedInc))
		viewTools = nil
	}

	// Convert []stateview.ToolInfo to []map[string]interface{}
	tools := make([]map[string]interface{}, 0, len(viewTools))
	for _, tool := range viewTools {
		toolMap := map[string]interface{}{
			"name":        tool.Name,
			"description": tool.Description,
			"server_name": serverName,
		}
		if tool.InputSchema != nil {
			toolMap["inputSchema"] = tool.InputSchema
		}
		if tool.Annotations != nil {
			toolMap["annotations"] = tool.Annotations
		}
		// Spec 137 PR-1: the captured listing extras, for the REST layer to
		// project. They carry upstream-controlled text (a pending title,
		// _meta), so the generic converter never copies them; only the
		// administrator branch of enrichServerTools reads this key.
		if tool.Listing != nil {
			toolMap["listing"] = tool.Listing
		}
		tools = append(tools, toolMap)
	}

	// Defensive fallback (MCP-2083): the per-server StateView tool list is volatile
	// derived state — it is cleared on disconnect (supervisor clears Tools on a
	// connection-down event) and only repopulated asynchronously by background
	// discovery. Approving a quarantined server triggers a disconnect/reconnect
	// cycle, and in the field this can leave StateView holding zero tools even
	// though the durable search index already indexed the server's tools. Serving
	// that empty snapshot makes the Tools tab show "No tools available" for a
	// connected server that demonstrably has tools. When StateView reports no tools
	// for a server, fall back to the authoritative search index so we never serve
	// an empty list when indexed tools exist.
	if len(tools) == 0 && r.indexManager != nil {
		if indexed, err := r.indexManager.GetToolsByServer(serverName); err == nil && len(indexed) > 0 {
			tools = make([]map[string]interface{}, 0, len(indexed))
			for _, tool := range indexed {
				// Index stores the full tool name; normalize to the bare tool name
				// (no "server:" prefix) to match the StateView/approval-record
				// convention used by the enrichment layer.
				name := tool.Name
				if idx := strings.Index(name, ":"); idx != -1 {
					name = name[idx+1:]
				}
				toolMap := map[string]interface{}{
					"name":        name,
					"description": tool.Description,
					"server_name": serverName,
				}
				if tool.ParamsJSON != "" {
					var inputSchema map[string]interface{}
					if err := json.Unmarshal([]byte(tool.ParamsJSON), &inputSchema); err == nil {
						toolMap["inputSchema"] = inputSchema
					}
				}
				if tool.Annotations != nil {
					toolMap["annotations"] = tool.Annotations
				}
				// Spec 137 FR-020: an index row carries no incarnation of its
				// own, so the REST layer cannot bind its titles to it.
				toolMap["titles_unverified"] = true
				tools = append(tools, toolMap)
			}
			r.logger.Debug("GetServerTools: StateView empty, served tools from search index fallback",
				zap.String("server", serverName),
				zap.Int("tool_count", len(tools)))
		}
	}

	return tools, nil
}

// TriggerOAuthLogin implements RuntimeOperations interface for management service.
// Initiates OAuth 2.x authentication flow for a specific server.
func (r *Runtime) TriggerOAuthLogin(serverName string) error {
	r.logger.Debug("Runtime.TriggerOAuthLogin called", zap.String("server", serverName))

	// Delegate to upstream manager to start manual OAuth flow
	if r.upstreamManager == nil {
		return fmt.Errorf("upstream manager not available")
	}

	// Clear the user logged out flag to allow connection after successful OAuth
	if err := r.upstreamManager.SetUserLoggedOut(serverName, false); err != nil {
		r.logger.Warn("Failed to clear user logged out state",
			zap.String("server", serverName),
			zap.Error(err))
		// Continue - this is not a fatal error
	}

	// StartManualOAuth launches browser and starts callback server
	if err := r.upstreamManager.StartManualOAuth(serverName, true); err != nil {
		return fmt.Errorf("failed to start OAuth flow: %w", err)
	}

	return nil
}

// ServerAwaitsOAuthLogin reports whether the named server cannot connect until
// a person completes its OAuth login: a manual login flow is in flight for it,
// or its live instance is parked in Pending Auth (GH #1722). Background
// restarts (the security scan's reconnect) stand down for such a server,
// because replacing its instance retires the pending flow.
func (r *Runtime) ServerAwaitsOAuthLogin(serverName string) bool {
	if serverName == "" {
		return false
	}
	if oauth.IsManualFlowActive(serverName) {
		return true
	}
	if r.upstreamManager == nil {
		return false
	}
	client, exists := r.upstreamManager.GetClient(serverName)
	return exists && client != nil && !client.Retired() && client.GetState() == upstreamtypes.StatePendingAuth
}

// OpenURLSignIn opens the sign-in page an upstream asked for with a URL
// elicitation; confirmedURL is the URL the user was shown.
func (r *Runtime) OpenURLSignIn(serverName, confirmedURL string, opts core.LoginOptions) (*core.OAuthStartResult, error) {
	if r.upstreamManager == nil {
		return nil, fmt.Errorf("upstream manager not available")
	}
	return r.upstreamManager.OpenURLSignInWithOptions(serverName, confirmedURL, opts)
}

// TriggerOAuthLoginQuick implements RuntimeOperations interface for management service.
// Returns OAuthStartResult with actual browser status, auth URL, and any errors.
// This is the synchronous version that provides immediate feedback about browser opening.
// opts are the caller's for this login only (GH #2282: NoBrowser).
func (r *Runtime) TriggerOAuthLoginQuick(serverName string, opts core.LoginOptions) (*core.OAuthStartResult, error) {
	r.logger.Debug("Runtime.TriggerOAuthLoginQuick called", zap.String("server", serverName))

	if r.upstreamManager == nil {
		return nil, fmt.Errorf("upstream manager not available")
	}

	// Clear the user logged out flag to allow connection after successful OAuth
	if err := r.upstreamManager.SetUserLoggedOut(serverName, false); err != nil {
		r.logger.Warn("Failed to clear user logged out state",
			zap.String("server", serverName),
			zap.Error(err))
		// Continue - this is not a fatal error
	}

	// StartManualOAuthQuick returns immediately with browser status
	result, err := r.upstreamManager.StartManualOAuthQuickWithOptions(serverName, opts)
	if err != nil {
		return result, fmt.Errorf("failed to start OAuth flow: %w", err)
	}

	return result, nil
}

// StoredOAuthTokenInPlay reports whether a record in the oauth_tokens bucket
// (and the RefreshManager schedule built from it) is evidence about the named
// server's authentication state (GH #1172).
//
// It is not when the server has no `oauth` block and carries a static
// Authorization header: the headers-auth strategy runs first and OAuth is
// never attempted while it works, and OAuth would populate that very header,
// so a token left behind by an earlier OAuth login (autodiscovery servers have
// no `oauth` block whose removal could have cleared it) is stale. Consulting
// it used to report a connected, tool-serving upstream as unhealthy / "Token
// expired" / login for as long as the record existed, and its failed refresh
// schedule as "Refresh token expired". The record is left alone (logout still
// removes it); it is simply not consulted.
//
// The live connection has the final say: if the configured header was
// rejected and the OAuth strategy rescued the connection with that very
// token, the token IS in play and is reported as for any other OAuth server.
// A nil config (server known only to the state view) keeps the historical
// behaviour of consulting the record.
func (r *Runtime) StoredOAuthTokenInPlay(name string, cfg *config.ServerConfig) bool {
	if cfg == nil || cfg.OAuth != nil || !cfg.HasStaticAuthorizationHeader() {
		return true
	}
	return r.serverConnectedWithOAuth(name)
}

// signedOutOfDiscoveredOAuth reports whether the live instance of name is
// logged out by the user and that logout removed a stored OAuth record.
func (r *Runtime) signedOutOfDiscoveredOAuth(name string) bool {
	if r.upstreamManager == nil {
		return false
	}
	client, exists := r.upstreamManager.GetClient(name)
	return exists && client != nil && client.IsUserLoggedOut() && client.OAuthRecordForgotten()
}

func (r *Runtime) statusOAuthServerKey(name, url string) string {
	if r.upstreamManager != nil {
		return r.upstreamManager.OAuthServerKeyForStatus(name, url)
	}
	return oauth.GenerateServerKey(name, url)
}

// HealthRefreshState returns the RefreshManager state to feed into the health
// calculator for the named server, or nil when there is none or when the token
// it rides on is not in play for this server (StoredOAuthTokenInPlay). Every
// CalculateHealth call site must read refresh state through this, or the
// REST, MCP and tray surfaces disagree about a header-authenticated server.
func (r *Runtime) HealthRefreshState(name string, cfg *config.ServerConfig) *oauth.RefreshStateInfo {
	return r.healthRefreshStateWithKey(name, cfg, "")
}

func (r *Runtime) healthRefreshStateWithKey(name string, cfg *config.ServerConfig, statusServerKey string) *oauth.RefreshStateInfo {
	if r.refreshManager == nil || !r.StoredOAuthTokenInPlay(name, cfg) {
		return nil
	}
	info := r.refreshManager.GetRefreshState(name)
	if info != nil && (info.State == oauth.RefreshStateRetrying || info.State == oauth.RefreshStateFailed) {
		return info
	}
	// GH #1929: refreshes that failed transiently outside the proactive
	// schedule (a tool call's reactive refresh while offline, a token that was
	// already expired so nothing was scheduled) still mean "being retried",
	// not "sign in again".
	if cfg != nil && cfg.URL != "" {
		var binding commitview.CredentialBinding
		// The instance's key: its URL with references resolved (issues #2292, #2461, #2477).
		key := statusServerKey
		if key == "" {
			key = r.statusOAuthServerKey(name, cfg.URL)
		}
		if r.upstreamManager != nil {
			if client, ok := r.upstreamManager.GetClient(name); ok && client != nil {
				if clientCfg := client.GetConfig(); clientCfg != nil && clientCfg.URL == cfg.URL {
					binding = client.CredentialBinding()
				}
			}
		}
		if st, ok := oauth.DefaultRefreshCoordinator().TransientRefreshStatus(key, binding); ok {
			out := &oauth.RefreshStateInfo{State: oauth.RefreshStateRetrying, RetryCount: st.Failures, LastError: st.LastError}
			if info != nil {
				out.ExpiresAt = info.ExpiresAt
			}
			if !st.RetryAt.IsZero() {
				at := st.RetryAt
				out.NextAttempt = &at
			}
			return out
		}
	}
	return info
}

// NetworkRetryState reports whether the named server's current failure is a
// network failure, whether its client gave up the regular retries, and when
// its next automatic reconnect is due (GH #1929), so health can present an
// outage as temporary. nextRetry is nil when unknown.
func (r *Runtime) NetworkRetryState(name string) (networkFailure, gaveUp bool, nextRetry *time.Time) {
	if r.upstreamManager == nil {
		return false, false, nil
	}
	client, ok := r.upstreamManager.GetClient(name)
	if !ok || client == nil {
		return false, false, nil
	}
	info := client.GetConnectionInfo()
	if info.State != upstreamtypes.StateError || !info.NetworkFailure {
		return false, false, nil
	}
	if info.LastRetryTime.IsZero() {
		return true, info.GaveUp, nil
	}
	wait := upstreamtypes.RetryBackoffDuration(info.RetryCount)
	if info.GaveUp {
		wait = upstreamtypes.GaveUpProbeInterval
	}
	at := info.LastRetryTime.Add(wait)
	return true, info.GaveUp, &at
}

// serverConnectedWithOAuth reports whether the named server's live connection
// was authenticated by the OAuth strategy (GH #1172). False when the upstream
// manager or the client is absent, or the client is not connected that way.
func (r *Runtime) serverConnectedWithOAuth(name string) bool {
	if r.upstreamManager == nil {
		return false
	}
	client, exists := r.upstreamManager.GetClient(name)
	return exists && client != nil && client.ConnectedWithOAuth()
}

// TriggerOAuthLogout implements RuntimeOperations interface for management service.
// Clears OAuth token and disconnects a specific server, then revokes the
// cleared token at the upstream's authorization server, best effort (issue
// #2281). The returned revocation is nil only when the logout failed.
func (r *Runtime) TriggerOAuthLogout(serverName string) (*contracts.TokenRevocation, error) {
	r.logger.Debug("Runtime.TriggerOAuthLogout called", zap.String("server", serverName))

	if r.upstreamManager == nil {
		return nil, fmt.Errorf("upstream manager not available")
	}

	// Spec 116 PR3 (#1563): resolve the instance ONCE and run the logged-out
	// flag and the disconnect against that instance, bound to its
	// (generation, instance). A replacement installed in between (an
	// OAuth-config change, a remove and re-add, a restart) is not touched by
	// a logout aimed at the instance it replaced.
	client, hasClient, wasLoggedOut := r.upstreamManager.MarkCurrentUserLoggedOut(serverName)
	var gen int64
	var inst managed.InstanceID
	if hasClient && client != nil {
		gen, inst = client.Generation(), client.InstanceID()
	} else {
		r.logger.Warn("Failed to set user logged out state",
			zap.String("server", serverName),
			zap.Error(fmt.Errorf("server not found: %s", serverName)))
		// Continue - still try to clear token
	}

	// Clear OAuth token from persistent storage. The record removed is read
	// in the same transaction (issue #2281): the revocation below sends
	// exactly these tokens, so a login that stores a new token after this
	// point is never revoked, and a crash after this point leaves the user
	// signed out locally (at worst with the old token still valid upstream,
	// as before #2281).
	// It is the record of the instance resolved above, whose configuration
	// the revocation below uses (#2292): a replacement installed meanwhile
	// with another URL has its token deleted, never sent to this provider.
	var logoutInstance *managed.Client
	// A record left by an earlier login of a server that authenticates with a
	// static header says nothing about that server (GH #1172). Read now: the
	// disconnect below ends the connection this looks at.
	recordInPlay := false
	if hasClient {
		logoutInstance = client
		recordInPlay = r.StoredOAuthTokenInPlay(serverName, client.GetConfig())
	}
	taken, err := r.upstreamManager.ClearOAuthTokenForLogoutOf(serverName, logoutInstance)
	if err != nil {
		// The stored credentials are still there and the server stays
		// connected: a failed logout leaves the instance as it found it, not
		// marked logged out (which would stop it reconnecting).
		if hasClient && client != nil && !wasLoggedOut {
			client.SetUserLoggedOut(false)
		}
		return nil, fmt.Errorf("failed to clear OAuth token: %w", err)
	}

	if recordInPlay && (taken.Record != nil || taken.Unreadable) {
		client.NoteOAuthRecordForgotten()
	}

	// GH #1172: the refresh schedule rides on the token that was just removed.
	// Left behind, a failed schedule kept reporting the logged-out server as
	// "Refresh token expired" instead of "Logged out" — the server-removal path
	// already does this, logout did not.
	if r.refreshManager != nil {
		r.refreshManager.OnTokenCleared(serverName)
	}

	// Disconnect the instance logged out above to force re-authentication.
	if hasClient && client != nil {
		if err := r.upstreamManager.DisconnectServerAt(serverName, gen, inst); errors.Is(err, upstream.ErrStaleGeneration) {
			r.logger.Debug("OAuth logout: the instance was replaced meanwhile; not disconnecting its replacement",
				zap.String("server", serverName))
		} else if err != nil {
			r.logger.Warn("Failed to disconnect server after OAuth logout",
				zap.String("server", serverName),
				zap.Error(err))
			// Continue - token was cleared which is the primary goal
		}
	}

	// Revoke last, after the local logout is complete: it is best effort and
	// bounded (oauth.RevocationTimeout), and its outcome never fails the
	// logout. It runs on the instance's gated transport, like the instance's
	// own token and refresh requests; with no instance there is no record
	// either (the clear above refused it).
	env := oauth.Env{Ctx: r.AppContext()}
	var serverConfig *config.ServerConfig
	var revokeOpts []oauth.RevokeOption
	if hasClient && client != nil {
		if g := client.Gate(); g != nil {
			env.Transport = g.HTTPTransport()
		}
		// The resolved copy: a static oauth.client_secret held as a
		// ${keyring:...} reference is sent as the token requests send it.
		serverConfig = client.ResolvedConfig()
		if serverConfig == nil {
			serverConfig = client.GetConfig()
		}
		// Carry the expansion verdict so revocation does not mistake a
		// resolved secret containing a reference pattern for an unresolved one.
		if unresolvedOAuth, ok := client.UnresolvedOAuthCredentials(); ok {
			revokeOpts = append(revokeOpts, oauth.WithUnresolvedClientCredentials(unresolvedOAuth))
		}
	}
	revocation := oauth.RevokeLoggedOutToken(env, serverConfig, taken, r.logger, revokeOpts...)
	return &revocation, nil
}

// CurrentCredentialBinding reports the credential binding of the instance
// that serves serverName now (Spec 116 PR2b). It implements
// oauth.RefreshBindingResolver: the RefreshManager ignores the outcome of a
// refresh flight that ran under another binding.
func (r *Runtime) CurrentCredentialBinding(serverName string) (commitview.CredentialBinding, bool) {
	if r.upstreamManager == nil {
		return commitview.CredentialBinding{}, false
	}
	return r.upstreamManager.CurrentCredentialBinding(serverName)
}

// RefreshOAuthToken implements RuntimeOperations interface for management service.
// Triggers token refresh for a specific server.
func (r *Runtime) RefreshOAuthToken(serverName string) error {
	r.logger.Debug("Runtime.RefreshOAuthToken called", zap.String("server", serverName))

	if r.upstreamManager == nil {
		return fmt.Errorf("upstream manager not available")
	}

	// Delegate to upstream manager to refresh the token
	if err := r.upstreamManager.RefreshOAuthToken(serverName); err != nil {
		// Spec 044 — attribute terminal refresh outcomes to a stable
		// diagnostics code so downstream consumers (web UI ErrorPanel,
		// tray, doctor fix) don't have to re-parse free-text messages.
		// The string-match classifier fallback catches these too, but
		// explicit typing is cheaper and survives message rewording.
		wrapped := fmt.Errorf("failed to refresh OAuth token: %w", err)
		msg := strings.ToLower(err.Error())
		switch {
		case strings.Contains(msg, "expired") || strings.Contains(msg, "no refresh token"):
			return diagnostics.WrapOAuthRefreshExpired(wrapped)
		case strings.Contains(msg, "403") || strings.Contains(msg, "invalid_grant"):
			return diagnostics.WrapOAuthRefresh403(wrapped)
		}
		return wrapped
	}

	return nil
}

// bundleRefresherLifecycle is the part of *scanner.BundleRefresher the runtime
// drives: Start runs the cycle loop under ctx, Stop cancels it and returns only
// after the loop exited, and a Start after Stop is a no-op. An interface so the
// lifecycle is testable without a network scheduler.
type bundleRefresherLifecycle interface {
	Start(ctx context.Context)
	Stop()
}

// stopBundleRefresher stops and joins the registered TPA bundle refresher and
// detaches it from the scanner's package-level slot. Safe to call twice and with
// no refresher registered.
func (r *Runtime) stopBundleRefresher() {
	r.mu.RLock()
	refresher := r.bundleRefresher
	r.mu.RUnlock()
	if refresher == nil {
		return
	}
	refresher.Stop()
	if own, ok := refresher.(*scanner.BundleRefresher); ok && scanner.CurrentBundleRefresher() == own {
		scanner.SetBundleRefresher(nil)
	}
	r.notifyCloseStep("bundle_refresher_stopped")
}

// notifyCloseStep reports an ordered point of Close to the test seam.
func (r *Runtime) notifyCloseStep(step string) {
	if r.closeOrderHook != nil {
		r.closeOrderHook(step)
	}
}

// SetBundleRefresher registers the TPA bundle refresher so the runtime owns its
// lifecycle: StartBackgroundInitialization starts it with the app context and
// Close stops and joins it (Spec 087 / Spec 101 US3 B19). Call it once during
// server construction, before StartBackgroundInitialization; nil clears it.
func (r *Runtime) SetBundleRefresher(refresher *scanner.BundleRefresher) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if refresher == nil {
		// A typed nil pointer must not become a non-nil interface.
		r.bundleRefresher = nil
		return
	}
	r.bundleRefresher = refresher
}

// SetVersion initializes the update checker with the given version.
// This should be called once during server startup with the build version.
func (r *Runtime) SetVersion(version string) {
	if r.updateChecker != nil {
		// Already initialized
		return
	}

	r.updateChecker = updatecheck.New(r.logger, version)
	// Gate the checker on the update_check config block before its background
	// loop starts (Spec 079 FR-012); the env switches win inside the checker.
	r.applyUpdateCheckConfig(r.Config())
	r.logger.Info("Update checker initialized", zap.String("version", version))
}

// applyUpdateCheckConfig pushes the update_check config block (Spec 079
// FR-012) onto the running update checker. Called at init (SetVersion) and on
// both config hot-reload paths (ApplyConfig + disk ReloadConfiguration) so an
// update_check.{enabled,channel} edit takes effect without a restart.
// Nil-safe and idempotent; the checker itself resolves env-var precedence.
func (r *Runtime) applyUpdateCheckConfig(cfg *config.Config) {
	if r.updateChecker == nil || cfg == nil {
		return
	}
	uc := cfg.UpdateCheck
	r.updateChecker.SetConfig(uc.IsEnabled(), uc.IncludePrereleases())
}

// applyComponentConfigLocked applies the live per-component side effects of a
// hot-reloaded configuration: upstream log config, the tool-response
// truncator, and the observability usage-persist cadence. It is shared by
// ApplyConfig (API path) and ReloadConfiguration (disk/watcher path) so the
// two paths cannot drift — the PR #857 review found disk reloads updating the
// snapshot while these live components kept running on stale values.
//
// It performs its own field comparisons (mirroring DetectConfigChanges)
// instead of taking a ChangedFields list, because DetectConfigChanges returns
// early on restart-required fields and would under-report hot-reloadable
// changes riding along in the same external edit. Caller must hold r.mu.
func (r *Runtime) applyComponentConfigLocked(oldCfg, newCfg *config.Config) {
	if oldCfg == nil || newCfg == nil {
		return
	}

	// Update logging configuration
	if newCfg.Logging != nil && !reflect.DeepEqual(oldCfg.Logging, newCfg.Logging) {
		r.logger.Info("Logging configuration changed")
		if r.upstreamManager != nil {
			r.upstreamManager.SetLogConfig(newCfg.Logging)
		}
	}

	// Update truncator if tool response limit changed
	if oldCfg.ToolResponseLimit != newCfg.ToolResponseLimit {
		r.logger.Info("Tool response limit changed, updating truncator",
			zap.Int("old_limit", oldCfg.ToolResponseLimit),
			zap.Int("new_limit", newCfg.ToolResponseLimit))
		// Atomic swap: the serving path reads via Truncator() without r.mu, so
		// the new limit takes effect on the next tool call (#861).
		r.truncator.Store(truncate.NewTruncator(newCfg.ToolResponseLimit))
	}

	// Apply observability usage cadence (Spec 069 A2 — hot-reloadable). The
	// usage flush loop re-reads the interval each cycle, so the setter suffices.
	if r.activityService != nil && newCfg.Observability != nil &&
		newCfg.Observability.UsagePersistInterval.Duration() > 0 &&
		!reflect.DeepEqual(oldCfg.Observability, newCfg.Observability) {
		r.logger.Info("Observability usage persist interval changed",
			zap.Duration("new_interval", newCfg.Observability.UsagePersistInterval.Duration()))
		r.activityService.SetUsagePersistInterval(newCfg.Observability.UsagePersistInterval.Duration())
	}

	if oldCfg.DataDir != newCfg.DataDir || !config.SecretFileDirsEqual(oldCfg.SecretFileDirs, newCfg.SecretFileDirs) {
		resolver := config.BuildSecretResolver(newCfg, r.cfgPath, secret.ScopeUpstream)
		r.secretResolver.Store(resolver)
		if r.upstreamManager != nil {
			r.upstreamManager.SetSecretResolver(resolver)
		}
	}
}

// GetVersionInfo returns the current version information from the update checker.
// Returns nil if the update checker has not been initialized.
func (r *Runtime) GetVersionInfo() *updatecheck.VersionInfo {
	if r.updateChecker == nil {
		return nil
	}
	return r.updateChecker.GetVersionInfo()
}

// UpdatePolicy returns the effective update policy (Spec 092 FR-015): the
// kill-switch state, the release channel, and whether UI nudges are suppressed.
// Without an update checker automatic checking cannot happen at all, which is
// reported as an explicit disabled policy rather than as missing data.
func (r *Runtime) UpdatePolicy() updatecheck.Policy {
	if r.updateChecker == nil {
		return updatecheck.UnavailablePolicy()
	}
	return r.updateChecker.Policy()
}

// RefreshVersionInfo performs an immediate update check and returns the result.
// Returns nil if the update checker has not been initialized.
func (r *Runtime) RefreshVersionInfo() *updatecheck.VersionInfo {
	if r.updateChecker == nil {
		return nil
	}
	return r.updateChecker.CheckNow()
}

// SetTelemetry initializes the telemetry service with the given version and edition.
// This should be called once during server startup.
func (r *Runtime) SetTelemetry(version, edition string) {
	if r.telemetryService != nil {
		return
	}

	r.telemetryService = telemetry.New(r.cfg, r.cfgPath, version, edition, r.logger)
	r.telemetryService.SetRuntimeStats(r)
	r.telemetryService.SetConfigUpdater(r.UpdateTelemetry)

	// Spec 044: wire the activation store onto the shared BBolt DB. The
	// bucket is created lazily on first write, but we proactively ensure it
	// exists at startup to avoid write-race on concurrent first-ever events
	// (MCP initialize + upstream connect-success can arrive in the same tick).
	if r.storageManager != nil {
		if db := r.storageManager.GetDB(); db != nil {
			if err := telemetry.EnsureActivationBucket(db); err != nil {
				r.logger.Warn("Failed to ensure activation bucket", zap.Error(err))
			}
			store := telemetry.NewActivationStore()
			r.telemetryService.SetActivationStore(store, db)

			// Spec 044 (T052): one-shot installer-launch marker. When the
			// installer invokes mcpproxy with MCPPROXY_LAUNCHED_BY=installer,
			// persist a pending flag so the first heartbeat (which may be
			// minutes away) can emit launch_source=installer even across
			// restarts. The flag is cleared the moment the heartbeat builder
			// sees it (resolveLaunchSource).
			if os.Getenv("MCPPROXY_LAUNCHED_BY") == "installer" {
				if err := store.SetInstallerPending(db, true); err != nil {
					r.logger.Debug("Failed to set installer_heartbeat_pending", zap.Error(err))
				} else {
					r.logger.Info("Installer-launched process: installer_heartbeat_pending=true")
				}
			}

			// Spec 044 Phase H: wire diagnostics counter store. Pre-create the
			// bucket to avoid write-race on first DiagnosticError classification.
			if err := telemetry.EnsureDiagnosticsCountersBucket(db); err != nil {
				r.logger.Warn("Failed to ensure diagnostics_counters bucket", zap.Error(err))
			}
			diagStore := telemetry.NewDiagnosticsCounterStore()
			r.telemetryService.SetDiagnosticsCounterStore(diagStore, db)

			// Issue #969 (Phase 0): wire the preflight baseline counter store
			// on the same DB, pre-creating its bucket for the same
			// first-write-race reason as the diagnostics bucket above.
			if err := telemetry.EnsurePreflightCountersBucket(db); err != nil {
				r.logger.Warn("Failed to ensure preflight_counters bucket", zap.Error(err))
			}
			r.telemetryService.SetPreflightCounterStore(telemetry.NewPreflightCounterStore(), db)

			// Wire error-code notifier into supervisor so every classified
			// DiagnosticError increments the 24h per-code counter. Spec 080
			// (US3, FR-012): the same stream also refreshes last_error_code —
			// the single most recent MCPX_* code, persisted across restarts so
			// the post-crash heartbeat carries the pre-crash code.
			if r.supervisor != nil {
				prechurnStore := r.prechurnStore
				r.supervisor.SetErrorCodeNotifier(func(code string) {
					// Spec 080 FR-012: the pre-churn last_error_code write is
					// synchronous at the classification site — a crash right
					// after classification must not lose the final pre-crash
					// code (that loss window is the one case the field exists
					// for). Sub-ms BBolt Update; no supervisor re-entry.
					if prechurnStore != nil {
						_ = prechurnStore.RecordLastErrorCode(db, code)
					}
					// The 24h aggregate counter write is synchronous too
					// (review round 4): an untracked goroutine here could run
					// after Close resolves the shutdown marker (FR-010) or
					// after the DB handle closes. Synchronous means the write
					// completes inside the supervisor's call stack, so
					// supervisor.Stop() — which joins its goroutines before
					// Close touches storage — is a hard barrier: after it
					// returns, no notifier-driven DB write remains. Same
					// safety argument as above: sub-ms BBolt Update, no
					// supervisor re-entry, so no lock cycle even when the
					// caller holds stateMu.
					_ = diagStore.RecordErrorCode(db, code)
				})

				// MCP-2967: the notifier above is now EDGE-triggered inside
				// the supervisor, so error_code_counts_24h counts new
				// failures instead of re-counting standing ones every 30s
				// reconcile tick. That alone would delete the "installs
				// currently affected" signal — the 24h window decays and the
				// whole diagnostics object is omitempty — so pair it with the
				// standing state, recomputed from the live stateview at each
				// heartbeat. No DB involved; codes only, no server names.
				sup := r.supervisor
				r.telemetryService.SetCurrentErrorCodesProvider(func() map[string]int {
					return sup.CurrentErrorCodes()
				})
			}

			// Spec 080 (US3): hand the startup-derived previous_shutdown value
			// (stable for this instance, FR-011) and the pre-churn store to
			// the telemetry service so heartbeats can surface the snapshot.
			r.telemetryService.SetPreChurn(r.previousShutdown, r.prechurnStore, db)

			// Spec 080 (US2): wire the funnel observability store and record
			// this process start as activity immediately — the first-install
			// day stamp must persist on first run (FR-007) and short sessions
			// that die before the first heartbeat must still count as active
			// days (FR-008). Local persistence is independent of the opt-out
			// gate; transmission is gated elsewhere (FR-017 unchanged).
			if err := telemetry.EnsureFunnelBucket(db); err != nil {
				r.logger.Warn("Failed to ensure telemetry funnel bucket", zap.Error(err))
			}
			funnelStore := telemetry.NewFunnelStore()
			r.telemetryService.SetFunnelStore(funnelStore, db)
			if err := funnelStore.RecordActivity(db, time.Now().UTC()); err != nil {
				r.logger.Debug("Failed to record funnel activity at startup", zap.Error(err))
			}

			// Spec 126 (schema 17): install anchor provider for day_two and
			// window_age, and the first counter window's coverage.
			r.wireDayTwoTelemetry()
		}
	}

	r.logger.Info("Telemetry service initialized", zap.String("version", version), zap.String("edition", edition))
}

// TelemetryService returns the telemetry service instance.
func (r *Runtime) TelemetryService() *telemetry.Service {
	return r.telemetryService
}

// TelemetryRegistry returns the Tier 2 counter registry, or nil if telemetry
// has not been initialized yet. Callers can record events without nil-checking
// — use telemetry.RecordSurfaceOn(reg, ...) which is nil-safe.
func (r *Runtime) TelemetryRegistry() *telemetry.CounterRegistry {
	if r.telemetryService == nil {
		return nil
	}
	return r.telemetryService.Registry()
}

// RecordMCPClientForActivation records a sanitized MCP client name and marks
// the first-ever-client flag (Spec 044 US2). No-op if activation store not
// wired or if the raw name cannot be plumbed through (nil-safe all the way
// down). Intentionally takes the raw name; sanitization happens inside the
// store.
func (r *Runtime) RecordMCPClientForActivation(rawClientName string) {
	if r.telemetryService == nil {
		return
	}
	store := r.telemetryService.ActivationStore()
	db := r.telemetryService.ActivationDB()
	if store == nil || db == nil {
		return
	}
	if err := store.MarkFirstMCPClient(db); err != nil {
		r.logger.Debug("activation: MarkFirstMCPClient failed", zap.Error(err))
	}
	if err := store.RecordMCPClient(db, rawClientName); err != nil {
		r.logger.Debug("activation: RecordMCPClient failed", zap.Error(err))
	}
}

// RecordRetrieveToolsCallForActivation bumps the 24h retrieve_tools counter
// and marks the first-ever-call flag (Spec 044 US2). No-op if the activation
// store is not wired.
func (r *Runtime) RecordRetrieveToolsCallForActivation() {
	if r.telemetryService == nil {
		return
	}
	store := r.telemetryService.ActivationStore()
	db := r.telemetryService.ActivationDB()
	if store == nil || db == nil {
		return
	}
	if err := store.MarkFirstRetrieveToolsCall(db); err != nil {
		r.logger.Debug("activation: MarkFirstRetrieveToolsCall failed", zap.Error(err))
	}
	if err := store.IncrementRetrieveToolsCall(db); err != nil {
		r.logger.Debug("activation: IncrementRetrieveToolsCall failed", zap.Error(err))
	}
}

// --- Issue #969 (Phase 0): preflight baseline counters ---
//
// These forwarders keep internal/server unaware of BBolt, exactly like
// RecordRetrieveToolsCallForActivation above. Each is nil-safe and the
// telemetry service applies the event-time opt-out gate, so a counter is never
// persisted for an install that has telemetry off.

// RecordFilterDiagnosticsEmitted counts one retrieve_tools response that
// attached a spec-094 filter_diagnostics block, plus that block's summed
// per-reason-class counts.
func (r *Runtime) RecordFilterDiagnosticsEmitted(missingAnnotation, explicit int) {
	if r == nil || r.telemetryService == nil {
		return
	}
	r.telemetryService.RecordFilterDiagnosticsEmitted(missingAnnotation, explicit)
}

// RecordFilterDiagnosticsFollowed counts one diagnostics block the agent acted
// on within the same MCP session.
func (r *Runtime) RecordFilterDiagnosticsFollowed() {
	if r == nil || r.telemetryService == nil {
		return
	}
	r.telemetryService.RecordFilterDiagnosticsFollowed()
}

// RecordAvailabilityBlock counts one policy block by its structured reason key
// (closed enum; see telemetry.BlockReason*).
func (r *Runtime) RecordAvailabilityBlock(reason string) {
	if r == nil || r.telemetryService == nil {
		return
	}
	r.telemetryService.RecordAvailabilityBlock(reason)
}

// RecordDiscoveryOmission counts one retrieve_tools response that withheld
// locked/quarantined matches the caller could not see.
func (r *Runtime) RecordDiscoveryOmission() {
	if r == nil || r.telemetryService == nil {
		return
	}
	r.telemetryService.RecordDiscoveryOmission()
}

// SetSessionClientResolver wires the session -> MCP client lookup that stamps
// client_name / client_version onto every activity record at write time.
// No-op if the activity service is not wired.
func (r *Runtime) SetSessionClientResolver(resolver SessionClientResolver) {
	if r.activityService == nil {
		return
	}
	r.activityService.SetSessionClientResolver(resolver)
}

// SetWorkSessionResolver wires the session -> work-session lookup used to stamp
// every activity record (Spec 082).
//
// The resolver reads the id CACHED on the connection rather than re-deriving it.
// Re-deriving per record would let one connection's records disagree: the first
// resolves before the client's project has arrived, the second after.
func (r *Runtime) SetWorkSessionResolver(resolver SessionWorkSessionResolver) {
	if r.activityService == nil {
		return
	}
	r.activityService.SetWorkSessionResolver(resolver)
	r.activityService.SetWorkSessionReaper(r.ReapWorkSessions)
}

// ResolveWorkSession derives the work session for an identity, opening a new one
// when it has been idle past the window. Called once per connection.
func (r *Runtime) ResolveWorkSession(id WorkSessionIdentity) string {
	return r.workSessionTracker().Resolve(id)
}

// ResolveWorkSessionEffective is ResolveWorkSession that also returns the
// identity the session was filed under (see WorkSessionTracker.ResolveEffective).
func (r *Runtime) ResolveWorkSessionEffective(id WorkSessionIdentity) (string, WorkSessionIdentity) {
	return r.workSessionTracker().ResolveEffective(id)
}

// EffectiveWorkSessionIdentity returns the identity a work session would be
// filed under, without resolving it (see WorkSessionTracker.EffectiveIdentity).
func (r *Runtime) EffectiveWorkSessionIdentity(id WorkSessionIdentity) WorkSessionIdentity {
	return r.workSessionTracker().EffectiveIdentity(id)
}

// workSessionTracker returns the one tracker of this runtime. Spec 124: work
// sessions are resolved per request, from any request goroutine, so the lazy
// creation must be safe for concurrent first use.
func (r *Runtime) workSessionTracker() *WorkSessionTracker {
	r.workSessionsOnce.Do(func() {
		if r.workSessions == nil {
			r.workSessions = NewWorkSessionTracker(DefaultWorkSessionIdleWindow)
		}
	})
	return r.workSessions
}

// ActivityRetentionState implements management.ActivityRetentionOperations
// (Spec 124 FR-035).
func (r *Runtime) ActivityRetentionState() (*storage.RetentionShortfall, time.Duration, error) {
	if r.activityService == nil {
		return nil, DefaultSessionWindow, nil
	}
	return r.activityService.RetentionShortfall()
}

// ActivityCompleteSince is the time after which retention has removed no
// activity record; known is false before the first retention pass.
func (r *Runtime) ActivityCompleteSince() (since time.Time, known bool, err error) {
	if r.storageManager == nil {
		return time.Time{}, false, nil
	}
	return r.storageManager.ActivityCompleteSince()
}

// Work-session reads (Spec 124). Thin pass-throughs to storage.

// ListWorkSessionSummaries returns every work-session summary.
func (r *Runtime) ListWorkSessionSummaries() ([]*storage.WorkSessionSummary, error) {
	return r.storageManager.ListWorkSessionSummaries()
}

// GetWorkSessionSummary returns one summary, or nil.
func (r *Runtime) GetWorkSessionSummary(id string) (*storage.WorkSessionSummary, error) {
	return r.storageManager.GetWorkSessionSummary(id)
}

// WorkSessionRowRefs returns a session's index entries in time order.
func (r *Runtime) WorkSessionRowRefs(id string) ([]storage.WorkSessionRowRef, error) {
	return r.storageManager.WorkSessionRowRefs(id)
}

// WalkWorkSessionTimeline visits a work session's index entries merged with
// the upstream events of the given servers, in time order.
func (r *Runtime) WalkWorkSessionTimeline(id string, servers []string, from, to time.Time, fn func(storage.WorkSessionRowRef) bool) error {
	return r.storageManager.WalkWorkSessionTimeline(id, servers, from, to, fn)
}

// OpenUpstreamEventsBefore returns the latest unresolved upstream event of
// each server before a time (release QA F2).
func (r *Runtime) OpenUpstreamEventsBefore(kinds map[string][]string, before, until, notBefore time.Time, visible func(owner string) bool) ([]storage.WorkSessionRowRef, error) {
	return r.storageManager.OpenUpstreamEventsBefore(kinds, before, until, notBefore, visible)
}

// GetActivitiesByKeys loads activity rows by key.
func (r *Runtime) GetActivitiesByKeys(keys [][]byte) ([]*storage.ActivityRecord, error) {
	return r.storageManager.GetActivitiesByKeys(keys)
}

// RequestSessionFacts returns the attribution of the request in ctx: its
// credential, client, profile, work session, owning user and run name. A row
// the runtime writes itself must carry the same attribution as the rows the
// dispatch writes for that request, or it would look like another caller's
// row inside the session.
type RequestSessionFacts func(ctx context.Context) ActivityAttribution

// SetRequestSessionFacts installs the request-level session resolver.
func (r *Runtime) SetRequestSessionFacts(f RequestSessionFacts) {
	if f == nil {
		r.requestSessionFacts.Store(nil)
		return
	}
	r.requestSessionFacts.Store(&f)
}

// TouchWorkSession moves the idle clock of a work session that a connection
// reuses without resolving it again (Spec 124 FR-019).
func (r *Runtime) TouchWorkSession(workSessionID string, id WorkSessionIdentity) {
	r.workSessionTracker().Touch(workSessionID, id)
}

// AdoptWorkSession files an identity under an existing work session.
func (r *Runtime) AdoptWorkSession(workSessionID string, id WorkSessionIdentity) {
	r.workSessionTracker().Adopt(workSessionID, id)
}

// TouchWorkSessionID refreshes the idle clock of a work session by its id.
func (r *Runtime) TouchWorkSessionID(workSessionID string) {
	r.workSessionTracker().TouchID(workSessionID)
}

// ReapWorkSessions drops work sessions idle past maxIdle, so a long-lived daemon
// does not accumulate one map entry per identity forever.
func (r *Runtime) ReapWorkSessions(maxIdle time.Duration) int {
	return r.workSessionTracker().Reap(maxIdle)
}

// RecordRealToolCallForActivation marks the first-ever real (upstream) tool
// call. "Real" means a call proxied to an upstream server, as opposed to a
// built-in tool such as retrieve_tools.
//
// This is the lifetime counterpart of RecordRetrieveToolsCallForActivation.
// Until it existed, the retrieve step had a lifetime flag while the call step
// had only a windowed counter, so the retrieve→call funnel compared a
// lifetime value against a 24h one and understated conversion badly.
//
// No-op if the activation store is not wired.
func (r *Runtime) RecordRealToolCallForActivation() {
	if r.telemetryService == nil {
		return
	}
	store := r.telemetryService.ActivationStore()
	db := r.telemetryService.ActivationDB()
	if store == nil || db == nil {
		return
	}
	if err := store.MarkFirstRealToolCall(db); err != nil {
		r.logger.Debug("activation: MarkFirstRealToolCall failed", zap.Error(err))
	}
}

// RecordTokensSavedForActivation adds n to the 24h tokens-saved estimator.
// n <= 0 is a no-op. Spec 044 US2.
func (r *Runtime) RecordTokensSavedForActivation(n int) {
	if n <= 0 || r.telemetryService == nil {
		return
	}
	store := r.telemetryService.ActivationStore()
	db := r.telemetryService.ActivationDB()
	if store == nil || db == nil {
		return
	}
	if err := store.AddTokensSaved(db, n); err != nil {
		r.logger.Debug("activation: AddTokensSaved failed", zap.Error(err))
	}
}

// MarkFirstConnectedServerForActivation sets the first_connected_server_ever
// flag. Called from the supervisor's connect-success callback. Spec 044 US2.
func (r *Runtime) MarkFirstConnectedServerForActivation() {
	if r.telemetryService == nil {
		return
	}
	store := r.telemetryService.ActivationStore()
	db := r.telemetryService.ActivationDB()
	if store == nil || db == nil {
		return
	}
	if err := store.MarkFirstConnectedServer(db); err != nil {
		r.logger.Debug("activation: MarkFirstConnectedServer failed", zap.Error(err))
	}
}

// GetServerCount returns the total number of configured servers (implements telemetry.RuntimeStats).
func (r *Runtime) GetServerCount() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.cfg == nil {
		return 0
	}
	return len(r.cfg.Servers)
}

// GetConnectedServerCount returns the number of connected upstream servers (implements telemetry.RuntimeStats).
func (r *Runtime) GetConnectedServerCount() int {
	if r.upstreamManager == nil {
		return 0
	}
	stats := r.upstreamManager.GetStats()
	if stats == nil {
		return 0
	}
	servers, ok := stats["servers"].(map[string]interface{})
	if !ok {
		return 0
	}
	count := 0
	for _, serverStat := range servers {
		if stat, ok := serverStat.(map[string]interface{}); ok {
			if connected, ok := stat["connected"].(bool); ok && connected {
				count++
			}
		}
	}
	return count
}

// GetToolCount returns the total number of indexed tools (implements telemetry.RuntimeStats).
//
// This reads the Bleve index document count — one document per tool, durable
// across restarts — rather than the upstream manager's per-client tool-count
// cache. Reading that cache made the telemetry heartbeat report tool_count=0 for
// installs that held a fully populated index: every indexing pass calls
// InvalidateAllToolCountCaches() as its LAST step (see lifecycle.go), and the
// only paths that refill the cache without re-zeroing it are UI/API-triggered
// ListTools calls. The field metric was therefore biased toward installs whose
// owner had opened the dashboard, which is not what "indexed tools" means.
//
// Per-profile indexes are not double-counted: RebuildProfileFromShared derives
// each of them from this shared index, so the shared count is the superset.
//
// When the index CANNOT answer — it is closed, mid-reopen, or returned an
// error — the last successful POSITIVE count is reported instead of falling
// through to the upstream cache. That matters most at shutdown: Close()
// performs a final graceful heartbeat flush (telemetryService.Stop), and the
// upstream clients are disconnected by then, so the cache path would answer 0
// for an install with a fully populated durable index — reintroducing the
// exact structural zero this function was changed to remove. Close() also now
// closes the index AFTER that flush, so this is defence in depth rather than
// the only guard.
//
// A memoised ZERO is deliberately not preferred over the cache. Zero is only
// ever memoised when the index genuinely held no tools at the last successful
// read, and in that state the cache cannot produce the structural zero this
// guard exists for — it can only report MORE (tools held by live clients that
// the index has not caught up with yet), which is the closer answer. So the
// guard protects the one value that is expensive to lose and lets the cache
// arbitrate the empty case.
//
// The upstream cache is otherwise the fallback only for the case it is
// actually right for: no index manager wired at all (unit tests, early
// startup).
func (r *Runtime) GetToolCount() int {
	if r.indexManager != nil {
		if count, err := r.indexManager.GetDocumentCount(); err == nil {
			if count > uint64(math.MaxInt32) {
				count = math.MaxInt32
			}
			r.lastToolCount.Store(int64(count))
			return int(count)
		}
		if last := r.lastToolCount.Load(); last > 0 {
			return int(last)
		}
	}
	if r.upstreamManager == nil {
		return 0
	}
	stats := r.upstreamManager.GetStats()
	return extractToolCount(stats)
}

// GetRoutingMode returns the routing mode in service (implements
// telemetry.RuntimeStats): the one /mcp bound, whatever the config says by now.
// Without a bound /mcp it is retrieve_tools, the surface stdio always serves.
func (r *Runtime) GetRoutingMode() string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.servedRoutingMode == "" {
		return config.RoutingModeRetrieveTools
	}
	return r.servedRoutingMode
}

// GetToolResponseMode returns the retrieve_tools serialization mode as a closed
// enum (implements telemetry.RuntimeStats, schema v10).
//
// Reads the LIVE snapshot via Config() rather than the legacy r.cfg field the
// older getters use: these are hot-reloadable settings, and a heartbeat that
// reported the value an operator had at startup would be measuring the wrong
// thing precisely for the installs that experimented with the mode.
func (r *Runtime) GetToolResponseMode() string {
	cfg := r.Config()
	if cfg == nil || cfg.ToolResponseMode == "" {
		return config.ToolResponseModeFull
	}
	return cfg.ToolResponseMode
}

// GetDirectToolResponseMode returns the direct-surface serialization mode as a
// closed enum (implements telemetry.RuntimeStats, schema v10). Live-snapshot
// read, for the same reason as above.
func (r *Runtime) GetDirectToolResponseMode() string {
	cfg := r.Config()
	if cfg == nil || cfg.DirectToolResponseMode == "" {
		return config.DirectToolResponseModeFull
	}
	return cfg.DirectToolResponseMode
}

// IsQuarantineEnabled returns whether tool-level quarantine is enabled (implements telemetry.RuntimeStats).
func (r *Runtime) IsQuarantineEnabled() bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.cfg == nil {
		return true
	}
	return r.cfg.IsQuarantineEnabled()
}

// dockerProbeTTLPositive is how long a successful docker daemon probe stays
// cached. 15m is a balance between avoiding the 2s `docker info` cost on
// every heartbeat and not sitting on a stale "true" if the user stops Docker.
const dockerProbeTTLPositive = 15 * time.Minute

// dockerProbeTTLNegative is how long a failed probe stays cached. Kept short
// (5m) so users who launch Docker Desktop *after* mcpproxy started see
// `server_docker_available_bool` flip at the next heartbeat rather than the
// next process restart.
const dockerProbeTTLNegative = 5 * time.Minute

// IsDockerAvailable reports whether the host has a reachable Docker daemon
// (implements telemetry.RuntimeStats, schema v3). Uses a time-based cache —
// see dockerProbeTTLPositive / dockerProbeTTLNegative for reasoning.
func (r *Runtime) IsDockerAvailable() bool {
	r.dockerProbeMu.Lock()
	defer r.dockerProbeMu.Unlock()

	if r.dockerProbeKnown {
		age := time.Since(r.dockerProbedAt)
		ttl := dockerProbeTTLPositive
		if !r.dockerProbeResult {
			ttl = dockerProbeTTLNegative
		}
		if age < ttl {
			return r.dockerProbeResult
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	// Resolve docker via shellwrap so we find Docker Desktop / Homebrew /
	// Colima installs even when mcpproxy was launched from a LaunchAgent /
	// tray with a minimal inherited PATH (see issue: tray "Docker daemon not
	// available" warning despite healthy daemon + socket).
	dockerBin, resolveErr := shellwrap.ResolveDockerPath(r.logger)
	var err error
	var newResult bool
	if resolveErr != nil || dockerBin == "" {
		// Honest availability (#696): if the CLI can't be resolved to an
		// absolute path, Docker-isolated servers can't spawn it — report
		// unavailable rather than probing a bare "docker" that is not the
		// binary used for spawning.
		err = resolveErr
		newResult = false
	} else {
		cmd := exec.CommandContext(ctx, dockerBin, "info", "--format", "{{.ServerVersion}}")
		err = cmd.Run()
		newResult = err == nil
	}

	// Log only on state changes (or first probe) so repeated heartbeats don't
	// spam the log. Rationale: users care about transitions ("Docker just
	// became available") far more than steady-state telemetry probes.
	if r.logger != nil && (!r.dockerProbeKnown || r.dockerProbeResult != newResult) {
		if newResult {
			r.logger.Info("docker daemon probe: available")
		} else {
			r.logger.Info("docker daemon probe: unavailable", zap.Error(err))
		}
	}

	r.dockerProbeResult = newResult
	r.dockerProbedAt = time.Now()
	r.dockerProbeKnown = true
	return r.dockerProbeResult
}

// GetDockerCLISource returns the coarse, fixed-enum branch that resolved the
// docker CLI — "path" | "bundled" | "login_shell" | "absent" (implements
// telemetry.RuntimeStats, schema v5 / MCP-2745). This is the direct #696 fleet
// signal (docker installed but not on the spawn PATH). It delegates to
// shellwrap.ResolveDockerSource, which shares the process-wide docker-path
// cache, so this is cheap on the heartbeat path. NEVER returns the path itself.
func (r *Runtime) GetDockerCLISource() string {
	return shellwrap.ResolveDockerSource(r.logger)
}

// GetDockerIsolatedServerCount returns how many currently-configured servers
// the runtime actually wraps in a Docker container (implements
// telemetry.RuntimeStats, schema v3).
//
// Implementation note: we reuse core.IsolationManager.ShouldIsolate — the
// same function the stdio connection path consults — so the count matches
// the runtime's real behavior rather than a config-only approximation.
// When DockerIsolation is nil or disabled globally, ShouldIsolate returns
// false for every server, giving a count of 0.
func (r *Runtime) GetDockerIsolatedServerCount() int {
	r.mu.RLock()
	cfg := r.cfg
	r.mu.RUnlock()
	if cfg == nil {
		return 0
	}
	im := core.NewIsolationManager(cfg.DockerIsolation)
	count := 0
	for _, srv := range cfg.Servers {
		if srv == nil {
			continue
		}
		if im.ShouldIsolate(srv) {
			count++
		}
	}
	return count
}

// Activity logging methods (RFC-003)

// ListActivities returns activity records matching the filter.
func (r *Runtime) ListActivities(filter storage.ActivityFilter) ([]*storage.ActivityRecord, int, error) {
	if r.storageManager == nil {
		return nil, 0, nil
	}
	return r.storageManager.ListActivities(filter)
}

// GetActivity returns a single activity record by ID.
func (r *Runtime) GetActivity(id string) (*storage.ActivityRecord, error) {
	if r.storageManager == nil {
		return nil, nil
	}
	return r.storageManager.GetActivity(id)
}

// AggregateToolUsage rolls up tool_call activity per (server,tool) since the
// given time (spec 050). Returns an empty map when storage is unavailable.
func (r *Runtime) AggregateToolUsage(since time.Time) (map[string]storage.ToolUsageStat, error) {
	if r.storageManager == nil {
		return map[string]storage.ToolUsageStat{}, nil
	}
	return r.storageManager.AggregateToolUsage(since)
}

// UsageSnapshot returns the actor-owned in-memory usage aggregate snapshot
// (spec 069 A2/A3). Reads are lock-free; the returned value is immutable and
// must be treated as read-only. Returns nil when the activity service is
// unavailable.
func (r *Runtime) UsageSnapshot() *UsageAggregate {
	if r.activityService == nil {
		return nil
	}
	return r.activityService.UsageSnapshot()
}

// StreamActivities returns a channel that yields activity records matching the
// filter. A consumer that stops reading early must cancel ctx so the producer
// releases its read transaction (see storage.Manager.StreamActivities).
func (r *Runtime) StreamActivities(ctx context.Context, filter storage.ActivityFilter) <-chan *storage.ActivityRecord {
	if r.storageManager == nil {
		ch := make(chan *storage.ActivityRecord)
		close(ch)
		return ch
	}
	return r.storageManager.StreamActivities(ctx, filter)
}

// ListToolApprovals returns all tool approval records for a server (Spec 032).
func (r *Runtime) ListToolApprovals(serverName string) ([]*storage.ToolApprovalRecord, error) {
	if r.storageManager == nil {
		return nil, nil
	}
	return r.storageManager.ListToolApprovals(serverName)
}

// GetToolApproval returns a single tool approval record (Spec 032).
func (r *Runtime) GetToolApproval(serverName, toolName string) (*storage.ToolApprovalRecord, error) {
	if r.storageManager == nil {
		return nil, fmt.Errorf("storage not available")
	}
	return r.storageManager.GetToolApproval(serverName, toolName)
}

// GetOnboardingState returns the current wizard engagement state (Spec 046).
func (r *Runtime) GetOnboardingState() (*storage.OnboardingState, error) {
	if r.storageManager == nil {
		return &storage.OnboardingState{}, nil
	}
	return r.storageManager.GetOnboardingState()
}

// GetActivationFirstMCPClient returns Spec 044's FirstMCPClientEver flag and
// the capped list of recognized client names from the activation bucket. Used
// by the v2 onboarding wizard (Spec 046 v2) Verify tab. Nil-safe: when
// telemetry/activation isn't wired (CI/test or telemetry disabled) returns
// (false, nil).
func (r *Runtime) GetActivationFirstMCPClient() (bool, []string) {
	if r.telemetryService == nil {
		return false, nil
	}
	store := r.telemetryService.ActivationStore()
	db := r.telemetryService.ActivationDB()
	if store == nil || db == nil {
		return false, nil
	}
	st, err := store.Load(db)
	if err != nil {
		r.logger.Debug("activation: Load failed for onboarding verify", zap.Error(err))
		return false, nil
	}
	return st.FirstMCPClientEver, st.MCPClientsSeenEver
}

// SaveOnboardingState persists the wizard engagement state (Spec 046).
func (r *Runtime) SaveOnboardingState(state *storage.OnboardingState) error {
	if r.storageManager == nil {
		return fmt.Errorf("storage not available")
	}
	return r.storageManager.SaveOnboardingState(state)
}

// UpdateOnboardingState runs fn against the current onboarding state and
// persists it atomically (Spec 109-b, T035): every writer (the mark handler,
// the connect success path, the `initialize` hook) goes through this so
// concurrent writes never drop each other's fields.
func (r *Runtime) UpdateOnboardingState(fn func(*storage.OnboardingState) error) error {
	if r.storageManager == nil {
		return fmt.Errorf("storage not available")
	}
	return r.storageManager.UpdateOnboardingState(fn)
}

// RecordClientSeen persists an initialize observation independently of the
// telemetry activation funnel. Presence must remain accurate when telemetry is
// disabled, and UpdateOnboardingState keeps this write from racing connect or
// onboarding mutations.
//
// from is where the client connected from (Spec 145 FR-053), or nil when no
// HTTP request is behind the sighting; it is stored with the same throttle.
func (r *Runtime) RecordClientSeen(clientName string, from *clientaddr.Info) {
	name := sanitizeClientName(clientName)
	if name == "" || r.storageManager == nil {
		return
	}
	changed := false
	err := r.storageManager.UpdateOnboardingState(func(state *storage.OnboardingState) error {
		if state.ClientLastSeen == nil {
			state.ClientLastSeen = map[string]time.Time{}
		}
		now := time.Now()
		// An MCP client can initialise repeatedly while reconnecting. Persisting
		// every identical observation needlessly contends with the onboarding
		// writers, but must not suppress a fresh generation after reconnect (the
		// successful connect path clears its aliases).
		if previous, ok := state.ClientLastSeen[name]; ok && now.Sub(previous) < time.Minute && !clientDisconnectedAfterSeen(state, name, previous) {
			return nil
		}
		state.ClientLastSeen[name] = now
		if from != nil {
			if state.ClientLastFrom == nil {
				state.ClientLastFrom = map[string]storage.ClientAddressSighting{}
			}
			state.ClientLastFrom[name] = storage.ClientAddressSighting{Info: *from, At: now}
		} else {
			delete(state.ClientLastFrom, name)
		}
		changed = true
		protected := knownClientAliases()
		for len(state.ClientLastSeen) > 32 {
			var oldest string
			var at time.Time
			for key, value := range state.ClientLastSeen {
				if protected[key] {
					continue
				}
				if oldest == "" || value.Before(at) {
					oldest, at = key, value
				}
			}
			if oldest == "" { // the fixed supported-client registry itself fits in the cap
				break
			}
			delete(state.ClientLastSeen, oldest)
		}
		// An address never outlives the sighting it belongs to.
		for key := range state.ClientLastFrom {
			if _, ok := state.ClientLastSeen[key]; !ok {
				delete(state.ClientLastFrom, key)
			}
		}
		return nil
	})
	if err != nil && r.logger != nil {
		r.logger.Debug("presence: unable to record MCP client", zap.Error(err))
	}
	if err == nil && changed {
		r.publishEvent(newEvent(EventTypeClientPresenceChanged, nil))
	}
}

// clientDisconnectedAfterSeen lets the first initialize in a new connection
// generation through the write throttle. A recent observation from the prior
// generation must not suppress fresh presence after an explicit disconnect.
func clientDisconnectedAfterSeen(state *storage.OnboardingState, alias string, seenAt time.Time) bool {
	if state == nil {
		return false
	}
	for _, client := range connect.GetAllClients() {
		for _, knownAlias := range client.ClientInfoNames {
			if alias == sanitizeClientName(knownAlias) {
				if disconnectedAt := state.ClientDisconnectedAt[client.ID]; !disconnectedAt.IsZero() && !disconnectedAt.Before(seenAt) {
					return true
				}
			}
		}
	}
	return false
}

// AttentionClients returns the minimal client evidence needed by the attention
// subscriber. It intentionally does not inspect client config files or session
// rows, keeping attention snapshot construction bounded and privacy-safe.
func (r *Runtime) AttentionClients() []AttentionClient {
	state, err := r.GetOnboardingState()
	if err != nil || state == nil {
		return nil
	}
	clients := make([]AttentionClient, 0, len(state.ClientConnectedAt))
	for _, client := range connect.GetAllClients() {
		connectedAt, ok := state.ClientConnectedAt[client.ID]
		if !ok || connectedAt.IsZero() {
			continue
		}
		at := connectedAt
		clients = append(clients, AttentionClient{
			ID: client.ID, DisplayName: client.Name, ConnectedAt: &at,
			LastSeen: latestSeenForAliases(state.ClientLastSeen, client.ClientInfoNames),
		})
	}
	return clients
}

// NotifyClientPresenceChanged prompts derived presenters to refresh after a
// successful connect or disconnect write performed outside Runtime.
func (r *Runtime) NotifyClientPresenceChanged() {
	r.publishEvent(newEvent(EventTypeClientPresenceChanged, nil))
}

func latestSeenForAliases(seen map[string]time.Time, aliases []string) *time.Time {
	var latest *time.Time
	for _, alias := range aliases {
		if at, ok := seen[sanitizeClientName(alias)]; ok && (latest == nil || at.After(*latest)) {
			copy := at
			latest = &copy
		}
	}
	return latest
}

// sanitizeClientName returns the canonical safe key shared with session
// presence. Supported aliases retain their legacy normalized key because
// lifecycle timestamps and existing onboarding state already use it; unknown
// names use the disjoint versioned namespace from clientidentity.
func sanitizeClientName(raw string) string {
	identity := clientidentity.FromRaw(raw)
	if identity.Key == "" {
		return ""
	}
	if alias := clientidentity.AliasCandidate(raw); isKnownClientAlias(alias) {
		return alias
	}
	return identity.Key
}

func knownClientAliases() map[string]bool {
	aliases := make(map[string]bool)
	for _, client := range connect.GetAllClients() {
		for _, alias := range client.ClientInfoNames {
			aliases[clientidentity.NormalizeRaw(alias)] = true
		}
	}
	return aliases
}

func isKnownClientAlias(rawNormalized string) bool {
	return knownClientAliases()[rawNormalized]
}

// callTimeOAuthRequired reports whether the named server's client recorded a
// call-time sign-in requirement (MCP-2084).
func (r *Runtime) callTimeOAuthRequired(name string) bool {
	if r.upstreamManager == nil {
		return false
	}
	client, exists := r.upstreamManager.GetClient(name)
	return exists && client != nil && client.IsOAuthCallRequired()
}

// shouldProbeStoredOAuthRow decides whether the server-list projection reads
// the stored OAuth row. A token in play always does. A header-authenticated
// server whose leftover row is not in play (GH #1172) is exempt, unless its
// client recorded a call-time sign-in requirement: health will then offer
// `login`, which must never be offered over an undecryptable row (Spec 123
// FR-031), so the row is probed (for that outcome only).
func shouldProbeStoredOAuthRow(url string, haveStorage, tokenInPlay, callTimeOAuthRequired bool) bool {
	return url != "" && haveStorage && (tokenInPlay || callTimeOAuthRequired)
}

// serverReferencesSecret reports whether any field of server that is expanded
// when its connection is created contains ref (e.g. "${keyring:name}").
func serverReferencesSecret(server *config.ServerConfig, ref string) bool {
	if server == nil {
		return false
	}
	has := func(v string) bool { return strings.Contains(v, ref) }
	anyOf := func(vs []string) bool {
		for _, v := range vs {
			if has(v) {
				return true
			}
		}
		return false
	}
	values := func(m map[string]string) bool {
		for _, v := range m {
			if has(v) {
				return true
			}
		}
		return false
	}
	if has(server.URL) || has(server.Command) || has(server.WorkingDir) ||
		anyOf(server.Args) || values(server.Env) || values(server.Headers) {
		return true
	}
	if o := server.OAuth; o != nil {
		if has(o.ClientID) || has(o.ClientSecret) || has(o.RedirectURI) || has(o.CallbackBaseURL) ||
			has(o.AuthorizationEndpoint) || has(o.TokenEndpoint) || has(o.RegistrationEndpoint) ||
			has(o.AuthServerMetadataURL) || anyOf(o.Scopes) || values(o.ExtraParams) {
			return true
		}
	}
	return false
}
