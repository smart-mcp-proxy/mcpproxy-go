package server

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	httppprof "net/http/pprof"
	"os"
	"path/filepath"
	gruntime "runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/audit"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/connect"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/diagnostics"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/health"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/httpapi"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/logs"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/management"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/mcplogin"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/oauth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/observability"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/profile"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/reqcontext"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime/stateview"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/secret"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/security"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/security/scanner"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/shutdown"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/telemetry"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/tlslocal"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/transport"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/updatecheck"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/core"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/limiter"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/managed"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/types"
)

// Status represents the current status of the server
type Status struct {
	Phase         string                 `json:"phase"`          // Starting, Ready, Error
	Message       string                 `json:"message"`        // Human readable status message
	UpstreamStats map[string]interface{} `json:"upstream_stats"` // Upstream server statistics
	ToolsIndexed  int                    `json:"tools_indexed"`  // Number of tools indexed
	LastUpdated   time.Time              `json:"last_updated"`
}

// securityScannerService is the subset of *scanner.Service the runtime hot
// paths depend on (scan-verdict reads, admission scan triggering, approval, and
// the deep-scan re-gate). Declaring it as an interface lets tests inject a fake
// to exercise the spec-086 async admission gate (maybeStartAdmissionScan /
// maybeAutoApproveScanSettled) without standing up a full scanner backend.
type securityScannerService interface {
	GetScanSummary(ctx context.Context, serverName string) *scanner.ScanSummary
	// AdmitScannedServer is the automatic first admission, decided by the
	// given completed job (Spec 137 FR-010).
	AdmitScannedServer(ctx context.Context, job *scanner.ScanJob) error
	StartScan(ctx context.Context, serverName string, dryRun bool, scannerIDs []string, sourceDir string) (*scanner.ScanJob, error)
	// GetScanStatus / GetScanReport back the quarantine_security scan
	// operations (scan_server / get_scan_report): an agent that just triggered
	// a scan needs the job's terminal state and the verdict that came out of it.
	GetScanStatus(ctx context.Context, serverName string) (*scanner.ScanJob, error)
	// GetScanStatusByPass resolves ONE pass's job. scan_server must poll Pass 1
	// specifically: GetScanStatus answers with whatever job is active for the
	// server, and a completed Pass 1 auto-starts the Pass-2 deep audit, which
	// would otherwise mask the baseline verdict the caller is waiting for.
	GetScanStatusByPass(ctx context.Context, serverName string, pass int) (*scanner.ScanJob, error)
	GetScanReport(ctx context.Context, serverName string) (*scanner.AggregatedReport, error)
	HasApprovalBaseline(serverName string) bool
	// StartScanFromCachedContracts starts the post-activation re-protection scan
	// of one server over its already-ingested approved contracts, with no
	// upstream connection (Spec 101 FR-019, B17).
	StartScanFromCachedContracts(ctx context.Context, serverName, bundleDigest string) (*scanner.ScanJob, error)
	ApplySecurityConfig(sec *config.SecurityConfig)
	SetIsolationMode(mode string)
	DeepScanEnabled() bool
}

// securityScannerSvc returns the published scanner service, or nil while the
// HTTP startup path has not wired one yet. Every read of s.securityScanner from
// outside the constructor must go through here — see the field comment.
func (s *Server) securityScannerSvc() securityScannerService {
	s.securityScannerMu.RLock()
	defer s.securityScannerMu.RUnlock()
	return s.securityScanner
}

// setSecurityScanner publishes the scanner service to the event-listener
// goroutine and the HTTP handlers.
func (s *Server) setSecurityScanner(svc securityScannerService) {
	s.securityScannerMu.Lock()
	defer s.securityScannerMu.Unlock()
	s.securityScanner = svc
}

// serverInstance keys work done once per configured server, so that a server
// re-added under the same name gets its own.
type serverInstance struct {
	name        string
	incarnation int64
}

// Server wraps the MCP proxy server with all its dependencies
type Server struct {
	logger  *zap.Logger
	runtime *runtime.Runtime
	// singleServerAcquired, when set (tests only), runs after a /mcp/s/<server>
	// request has acquired its endpoint and before it is served.
	singleServerAcquired atomic.Pointer[func(name string)]
	// bundleDegradedLogged is the last degraded-coverage reason already logged
	// by bundleAdmissionSuspended (Spec 101 FR-007), so the suspension is
	// logged once per reason rather than once per settle event.
	bundleDegradedMu     sync.Mutex
	bundleDegradedLogged string
	// queryAPIKeyRejectLogged is the unix-millisecond time of the last
	// mcp_reject_query_apikey warning, so a client retrying in a loop logs
	// once per queryAPIKeyRejectLogInterval, not once per request.
	queryAPIKeyRejectLogged atomic.Int64
	// oauthLoginEverUsed reports whether browser login was ever used on this
	// install (Spec 132). nil means never; tests inject it.
	oauthLoginEverUsed func() bool
	// oauthLimiter rate limits the public browser-login endpoints (Spec 132);
	// built on first use so a default-off install never allocates it.
	// oauthStreams tracks authenticated browser-login requests so a revoke or
	// a switch-off ends what is already open (oauth_login_streams.go); nil
	// until the first one.
	oauthStreams atomic.Pointer[oauthStreamRegistry]
	// remote is the Spec 145 remote-mode state (marker cache, counters, cap)
	// behind remoteChokePoint, the outermost handler of the main listener.
	remote *remoteMode
	// Spec 145 PR-2: remote sign-in rate and stream state (lazy) and the
	// remote MCP handler (built with the listener, nil before).
	remoteStateOnce  sync.Once
	remoteStateV     *remoteState
	remoteMCPHandler http.Handler
	// remoteMCPServer is the MCP server behind remoteMCPHandler (its session
	// table is shared with the local transports of the same surface).
	remoteMCPServer *server.MCPServer
	// remoteStreamable is the remote transport itself: an evicted remote
	// session is ended through it (a DELETE), so its transport state goes too.
	remoteStreamable *server.StreamableHTTPServer
	// remoteConfigOverride replaces the live config for the choke point in
	// unit tests that run without a runtime. Nil in production.
	remoteConfigOverride func() *config.Config
	// localHandler is the handler chain every request used before Spec 145;
	// the choke point wraps it (and HSTS, when on, wraps it inside).
	localHandler http.Handler
	// routes is the inventory of every pattern on the main router (Spec 145
	// FR-008): the remote route walk enumerates it.
	routes               *routeInventory
	oauthStreamsMu       sync.Mutex // guards oauthStreamsStopping and the registry's creation
	oauthStreamsRun      uint64     // server-run generation, bumped by resetOAuthStreams
	oauthStreamsStopping bool       // set by stopOAuthStreamsOfRun, cleared by a new run
	// testHookAfterEpochCapture pauses oauthResourceAuth between the switch-off
	// epoch capture and the authentication (tests only; nil in production).
	testHookAfterEpochCapture func()
	// testHookRunWatcher pauses the context watcher of a server run right after
	// its context was cancelled (tests only; nil in production).
	testHookRunWatcher func()
	oauthLimiterOnce   sync.Once
	oauthLimiter       *mcplogin.Limiter
	// createAfterConfigRead is a Spec 116 test seam (nil in production): it
	// runs in the create path after the runtime configuration was read and
	// before the new server is published.
	createAfterConfigRead func(name string)
	// profileIndexes caches the slug → profile index of the current config
	// snapshot for the /mcp/p/<slug> gate (Spec 105 FR-004, O(1) in the fleet).
	profileIndexes profileIndexCache
	mcpProxy       *MCPProxyServer

	// Server control
	httpServer      *http.Server
	listenerManager *ListenerManager
	running         bool
	listenAddr      string
	mu              sync.RWMutex

	serverCtx    context.Context
	serverCancel context.CancelFunc
	shutdown     bool

	statusCh chan interface{}
	eventsCh chan runtime.Event

	// routingEventsCh is listenForRoutingModeRefresh's event subscription.
	// Shutdown unsubscribes it, which closes it and ends the listener.
	routingEventsCh chan runtime.Event
	// routingListenerDone is closed when listenForRoutingModeRefresh returns.
	// Shutdown waits for it, so no handler (config.reloaded re-applies the
	// process-global TPA bundle) runs after Shutdown returns.
	routingListenerDone chan struct{}
	// listenersDone is closed by Shutdown to stop forwardRuntimeStatus. The
	// runtime's status channel is never closed (its senders outlive no
	// shutdown step that could close it safely), so the forwarder cannot end
	// by ranging over it.
	listenersDone chan struct{}

	// idleSessions ends the live HTTP sessions nobody uses (Spec 104).
	idleSessions *idleSessions

	// serveErrCh delivers a fatal serve failure (startup bind error or
	// serve-loop death) out of the async StartServer goroutine so the
	// process can exit instead of lingering unreachable. Buffered (cap 1)
	// so the goroutine never blocks; graceful shutdown never fires it.
	serveErrCh chan error

	// Spec 024: Track server start time for lifecycle events
	startTime time.Time

	// Spec 039: Security scanner service (for scan summaries in server list)
	// securityScanner is published LATE — startCustomHTTPServer constructs the
	// scanner service long after NewServerWithConfigPath has already started the
	// event-listener goroutine. That goroutine reads this field on every
	// servers.changed / scan-settled event, so the publish and the reads are
	// concurrent and must be synchronized: guard both with securityScannerMu and
	// reach the field only through securityScannerSvc()/setSecurityScanner().
	// A dedicated mutex, not s.mu, so it can never participate in a lock cycle
	// with the broader server lifecycle lock.
	securityScannerMu sync.RWMutex
	securityScanner   securityScannerService

	// Spec 086 stage 3 (FR-011): tracks scan-mode servers for which a one-shot
	// admission baseline scan has already been triggered this process, so the
	// stream of servers.changed events does not restart the scan. Guarded by
	// admissionScanMu.
	admissionScanMu     sync.Mutex
	admissionScanKicked map[string]int64 // name -> incarnation

	// Automatic tool definition capture after a settled scan (see
	// review_capture.go). reviewCaptureFn defaults to
	// runtime.CaptureScanReviewAt and is replaceable in tests;
	// reviewCaptureInFlight is the single-flight guard per serverInstance.
	reviewCaptureFn       func(ctx context.Context, serverName string) error
	reviewCaptureInFlight sync.Map
	// scanDecisions holds the servers whose scan decision is running, with the
	// job that finished meanwhile (nil when none). Guarded by scanDecisionMu.
	scanDecisions  map[string]*scanner.ScanJob
	scanDecisionMu sync.Mutex
	// scanDecisionWG lets Shutdown join running scan decisions.
	scanDecisionWG sync.WaitGroup

	// Informational Pass-1 baseline scanning (see scan_informational.go).
	// infoScanKnown holds every server name observed since process start, so a
	// servers.changed carrying a name that is not in it is a NEW admission;
	// infoScanQueued dedupes the one informational scan per server per process.
	// Both are guarded by infoScanMu. infoScanRunMu serializes scan EXECUTION
	// across the admission path and the sweep.
	infoScanMu            sync.Mutex
	infoScanKnown         map[string]bool
	infoScanQueued        map[string]bool
	infoScanAttempts      map[string]int
	infoScanRunMu         sync.Mutex
	infoScanSettleTimeout time.Duration
	infoScanSweepDelay    time.Duration
	// Spec 118: pending debounce timers of the post-change rescan, guarded by
	// infoScanMu. infoRescanDebounce overrides the default window in tests.
	infoRescanTimers   map[string]*infoRescanTimer
	infoRescanSeq      uint64
	infoRescanDebounce time.Duration

	// bundleReprotectWG tracks the post-activation re-protection sweep
	// goroutines (see scan_bundle_reprotect.go). Shutdown waits for it before
	// runtime.Close.
	bundleReprotectWG sync.WaitGroup
	// bundleReprotect is the sweep's bookkeeping and test seams; bundleWiring
	// holds the refresher nudger and the activation-observer unsubscribe (see
	// tpa_bundle_wiring.go). Both are usable at their zero value.
	bundleReprotect bundleReprotectState
	bundleWiring    bundleWiring

	// Spec 024: Shutdown info for lifecycle events
	shutdownReason string
	shutdownSignal string

	// MCP-32: observability manager (Prometheus /metrics + OTLP tracing).
	// Nil when disabled; config-gated and off by default.
	observability *observability.Manager

	// auditSink is the Spec 107 audit line writer (WithAuditSink); nil in the
	// personal-edition default and whenever audit_log is off.
	auditSink audit.Sink
	// adminAuditor writes Spec 133 admin_action lines (nil = audit off).
	adminAuditor *sinkAdminAuditor
}

// ServerOption customises a Server at construction time (Spec 107 T103).
// Distinct from MCPProxyOption (mcp.go), which customises the MCP proxy the
// Server owns. Every existing caller passes none.
type ServerOption func(*Server)

// WithAuditSink installs the Spec 107 audit sink. nil (the personal-edition
// default when audit_log is off) keeps every audit funnel a no-op.
func WithAuditSink(sink audit.Sink) ServerOption {
	return func(s *Server) { s.auditSink = sink }
}

// NewServer creates a new server instance
func NewServer(cfg *config.Config, logger *zap.Logger, opts ...ServerOption) (*Server, error) {
	return NewServerWithConfigPath(cfg, "", logger, opts...)
}

// buildObservabilityConfig maps the file-level observability config (MCP-32)
// onto the observability package config. Exporters are OFF unless explicitly
// enabled. Health checks remain on (cheap, internal). Defensive against a nil
// observability block.
func buildObservabilityConfig(cfg *config.Config) observability.Config {
	out := observability.DefaultConfig("mcpproxy", httpapi.GetBuildVersion())
	// DefaultConfig enables metrics; flip to opt-in per the MCP-32 directive.
	out.Metrics.Enabled = false
	out.Tracing.Enabled = false
	// The observability package's health manager is out of scope for MCP-32 and
	// its readiness is vacuous (no registered checkers). Keep the existing
	// controller-backed /healthz and /readyz authoritative in all cases.
	out.Health.Enabled = false

	obs := cfg.Observability
	if obs == nil {
		return out
	}
	if obs.Metrics != nil {
		out.Metrics.Enabled = obs.Metrics.Enabled
	}
	if obs.Tracing != nil {
		out.Tracing.Enabled = obs.Tracing.Enabled
		out.Tracing.Protocol = obs.Tracing.Protocol
		out.Tracing.OTLPEndpoint = obs.Tracing.Endpoint
		// Resolve the tri-state pointer here (#1175): the observability manager
		// takes a concrete ratio, and an operator's explicit 0 must reach it as 0
		// rather than as "unset, so 10%".
		out.Tracing.SampleRate = obs.Tracing.EffectiveSampleRate()
	}
	return out
}

// NewServerWithConfigPath creates a new server instance with explicit config path tracking
func NewServerWithConfigPath(cfg *config.Config, configPath string, logger *zap.Logger, opts ...ServerOption) (*Server, error) {
	rt, err := runtime.New(cfg, configPath, logger)
	if err != nil {
		return nil, err
	}

	// Install the configured offline TPA signature corpus (spec 086 FR-019)
	// here, at construction, because the trust_mode:scan gate is
	// TRANSPORT-INDEPENDENT: internal/runtime/tool_quarantine.go calls the
	// package-level scanner.ScanToolMetadataVerdict in stdio mode exactly as it
	// does over HTTP. The only other ConfigureBundle call site sits inside
	// startCustomHTTPServer, a branch Start() skips entirely when listen is
	// empty — so a stdio deployment silently ran the build's EMBEDDED
	// signatures while security.tpa_bundle_path / MCPPROXY_TPA_BUNDLE_PATH was
	// set and no error was logged. The HTTP path's later
	// Service.ApplySecurityConfig re-applies the identical path; ConfigureBundle
	// is idempotent.
	//
	// Spec 101: the bundle runtime needs the persistent anti-downgrade state
	// store and the data directory the last-known-good files live under BEFORE
	// the first configure. A nil storage manager (storage failed to open)
	// keeps the state in memory only.
	configureTPABundleRuntime(rt, cfg)
	// Spec 087 FR-008 / Spec 101 FR-016a(c): install the activation self-check
	// BEFORE the first configure, so the construction-time activation of a
	// configured bundle file is checked too. Production wiring only: US1
	// fixtures and the scan-eval tool keep the nil default.
	enableActivationSelfCheck()
	configureTPABundle(cfg, logger)

	// Initialize update checker with build version
	// This must happen before StartBackgroundInitialization is called
	rt.SetVersion(httpapi.GetBuildVersion())

	// Spec 087 / Spec 101 US3 (B19): the daily TPA bundle refresher. The
	// runtime starts it in StartBackgroundInitialization (every transport, dev
	// builds included) and joins it in Close; the scanner slot lets
	// `security bundle refresh` join its in-flight cycle. The cycle reads the
	// LIVE security config through the lock-free runtime snapshot.
	bundleRefresher := scanner.NewBundleRefresher(scanner.BundleRefresherOptions{
		ConfigProvider: func() *config.SecurityConfig {
			if live := rt.Config(); live != nil {
				return live.Security
			}
			return nil
		},
		Logger:  logger,
		Version: httpapi.GetBuildVersion(),
	})
	scanner.SetBundleRefresher(bundleRefresher)
	rt.SetBundleRefresher(bundleRefresher)

	// Initialize telemetry service with build version and edition (Spec 036)
	rt.SetTelemetry(httpapi.GetBuildVersion(), httpapi.GetEdition())
	// Spec 101 FR-021: active-bundle provenance on every heartbeat, with the
	// publisher-authority gate applied by the provider. Wired here, not in the
	// HTTP-only block, because the bundle is active on every transport.
	if ts := rt.TelemetryService(); ts != nil {
		ts.SetTPABundleProvider(tpaBundleTelemetrySnapshot)
	}

	// Initialize observability manager (MCP-32): Prometheus /metrics + OTLP
	// tracing, config-gated and OFF by default. OAuth refresh metrics (Spec 023,
	// FR-011) are wired here too when metrics are enabled.
	obsConfig := buildObservabilityConfig(cfg)
	obsManager, err := observability.NewManager(logger.Sugar(), &obsConfig)
	if err != nil {
		logger.Warn("Failed to create observability manager, metrics/tracing will be disabled", zap.Error(err))
		obsManager = nil
	} else if obsManager.Metrics() != nil {
		// Wire up metrics recorder to RefreshManager for OAuth refresh metrics
		rt.SetRefreshMetricsRecorder(obsManager.Metrics())
		logger.Info("Prometheus metrics enabled", zap.String("endpoint", "/metrics"))
	}

	// Initialize management service and set it on runtime
	mgmtService := management.NewService(
		rt,                     // RuntimeOperations
		cfg,                    // Config
		rt.ConfigPath(),        // Config file path for deprecation checks
		rt,                     // EventEmitter
		rt.GetSecretResolver(), // SecretResolver
		logger.Sugar(),
	)
	rt.SetManagementService(mgmtService)

	// Spec 107 T052: configuration findings for `mcpproxy doctor`, read from
	// the LIVE config on every Doctor call (never the boot pointer).
	mgmtService.AddRuntimeWarningSource(func() []string {
		return config.DoctorFindings(rt.Config())
	})
	// Spec 101 US3 (B16): stale, stuck-on-last-known-good and
	// fetch-configured-but-inactive bundle states. Calling BundleStatus on a
	// runtime nothing was published to installs the embedded default without
	// holding the activation mutex first.
	mgmtService.AddRuntimeWarningSource(func() []string {
		return bundleDoctorWarnings(scanner.BundleStatus(), time.Now())
	})
	// Spec 107 FR-029: an explicit require_mcp_auth: false under an enabled
	// server-edition block is overridden, never refused — one boot notice.
	if config.RequireMCPAuthOverridden(cfg) {
		logger.Warn(config.MsgRequireMCPAuthOverridden)
	}
	// A listener other hosts can reach with no credential required on /mcp:
	// one boot notice (doctor repeats it off the live config).
	if msg := config.UnauthenticatedNetworkListenFinding(cfg); msg != "" {
		logger.Warn(msg)
	}

	server := &Server{
		logger:              logger,
		runtime:             rt,
		statusCh:            make(chan interface{}, 10),
		eventsCh:            rt.SubscribeEvents(),
		serveErrCh:          make(chan error, 1),
		listenersDone:       make(chan struct{}),
		idleSessions:        newIdleSessions(time.Now),
		observability:       obsManager,
		admissionScanKicked: make(map[string]int64),

		infoScanKnown:         make(map[string]bool),
		infoScanQueued:        make(map[string]bool),
		infoScanAttempts:      make(map[string]int),
		infoScanSettleTimeout: informationalScanSettleTimeout,
		infoScanSweepDelay:    baselineSweepStartDelay,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(server)
		}
	}

	// Spec 133 FR-019: every audit counter is administrator-only in Doctor —
	// they now also move with administrators' admin_action writes, which a
	// scoped caller must not be able to observe.
	// Spec 107 T109: the audit sink's always-on write-failure counter, mirrored
	// to both `mcpproxy doctor` (works with metrics disabled) and Prometheus
	// (metrics enabled only). Registered only when a sink exists - nil means
	// audit_log is off, so there is nothing to report.
	if server.auditSink != nil {
		mgmtService.AddAdminRuntimeWarningSource(func() []string {
			if n := server.auditSink.WriteFailures(); n > 0 {
				return []string{fmt.Sprintf("audit_log: %d write failures since start", n)}
			}
			return nil
		})
		// Spec 107 FR-015: the defence-in-depth whole-line sanitizer's hit
		// counter, mirrored the same way as the write-failure counter above -
		// a nonzero count means a builder bug let a credential-shaped string
		// past per-field masking (the pass still masked and wrote the line).
		mgmtService.AddAdminRuntimeWarningSource(func() []string {
			if n := server.auditSink.SanitizerHits(); n > 0 {
				return []string{fmt.Sprintf("audit_log: %d defence-in-depth sanitizer hits since start (a builder bug may be leaking credential-shaped values into audit lines)", n)}
			}
			return nil
		})
		if obsManager != nil && obsManager.Metrics() != nil {
			obsManager.Metrics().RegisterAuditSink(server.auditSink)
			obsManager.Metrics().RegisterAuditSanitizer(server.auditSink)
		}
		// Spec 133 FR-017: builder rejections and per-field mask hits are
		// counted apart from write failures and sanitizer hits.
		// Administrator-only: a scoped caller must not learn new process-wide
		// facts from Doctor (FR-019).
		mgmtService.AddAdminRuntimeWarningSource(func() []string {
			if n := audit.BuildFailures(); n > 0 {
				return []string{fmt.Sprintf("audit_log: %d lines rejected by the builder since start (not written; see the log)", n)}
			}
			return nil
		})
		mgmtService.AddAdminRuntimeWarningSource(func() []string {
			if n := audit.FieldMaskHits(); n > 0 {
				return []string{fmt.Sprintf("audit_log: %d credential-shaped labels masked on audit lines since start (a name or request id looked like a secret)", n)}
			}
			return nil
		})
		// Spec 133: committed administrative effects reach the audit stream
		// as admin_action lines through this writer.
		server.adminAuditor = newSinkAdminAuditor(server.auditSink, logger)
		rt.SetAdminAuditor(server.adminAuditor)
	}

	// Record the servers this process started with: they are the baseline
	// sweep's job, and anything that shows up later is a NEW admission that gets
	// its own informational scan. Seeded from the startup config (available
	// synchronously) rather than from the first servers.changed, so the very
	// first server a fresh install adds still counts as new.
	server.seedKnownServers(cfg.Servers)
	// Registered here, before the config watcher and background initialization
	// start below, so no removal can commit without forgetting its scan state.
	server.forgetInformationalScansOnPurge()
	server.registerToolChangeRescan()
	server.registerTokenSavedDirectRebuild()
	// Spec 101 US3 (B17, B19, B21): the refresher nudge, the refresh-cycle
	// telemetry and the post-activation re-protection sweep. Registered here,
	// at construction, so no activation can slip in before the observer; the
	// construction-time activation above predates it and is covered by the
	// startup catch-up (runBundleReprotectCatchUp).
	server.wireTPABundleLifecycle(bundleRefresher)

	// Replace the diagnostics package's placeholder fixers with the real,
	// runtime-backed ones (see diagnostics_fixers.go). builtin_fixers.go has
	// always said a higher layer registers these at startup; this is that
	// layer, and until it existed the self-heal buttons were no-ops that still
	// reported success.
	server.registerDiagnosticFixers()

	mcpProxy := NewMCPProxyServer(
		rt.StorageManager(),
		rt.IndexManager(),
		rt.UpstreamManager(),
		rt.CacheManager(),
		rt.Truncator, // getter, re-read at use time so hot-reloaded limits apply (#861)
		logger,
		server,
		cfg.DebugSearch,
		cfg,
		rt.SignatureCache(), // Spec 085 FR-008: the ONE Runtime-owned signature cache
		// Spec 097: the daemon's stored-script authority is the config FILE it
		// actually loaded, declared here rather than re-derived per request.
		WithConfigFilePath(server.GetConfigPath()),
	)
	// MCP-32: give the MCP proxy access to observability for tool-call metrics
	// and OTLP spans.
	mcpProxy.SetObservability(obsManager)
	// Spec 107 T103: the audit sink reaches the dispatch funnels through the
	// proxy; nil keeps them no-ops.
	mcpProxy.auditSink = server.auditSink

	server.mcpProxy = mcpProxy
	// Spec 139 SC-007: resource rebuild requests reach the coalesced rebuild
	// directly, not through the event loop another rebuild can hold.
	if server.runtime != nil {
		server.runtime.SetResourcesRefresher(mcpProxy.RequestResourcesRefresh)
		// Spec 137 FR-017a: a title change is published even if its
		// servers.changed event is dropped.
		server.runtime.SetTitleRepublisher(mcpProxy.RequestTitleRepublish)
		if um := mcpProxy.upstreamManager; um != nil {
			um.SetResourceUpdatedCallback(mcpProxy.onUpstreamResourceUpdated)
		}
	}
	// FR-008a: the one evaluator behind every guarded write (config routes,
	// connect, client bindings) and the runtime anonymous guard.
	rt.SetBindingGuard(mcpProxy)
	// Spec 108-f: the profiles service asks the same proxy for effective tools,
	// try, explain and tool counts, and tells it to rewrite live sessions'
	// stored selections on a rename or delete.
	rt.SetProfileEvaluator(mcpProxy)
	rt.ProfilesService().SetSessionHook(mcpProxy)
	// FR-026: a binding change clears the stored set_profile selection of every
	// live session of that credential and sends tools/list_changed to each.
	rt.ClientsService().SetNotifier(mcpProxy)

	go server.forwardRuntimeStatus()

	// Subscribe BEFORE StartBackgroundInitialization, not inside the listener
	// goroutine (R14). The goroutine used to call SubscribeEvents itself, which
	// races the line below: if background initialization publishes
	// servers.changed before the goroutine is scheduled far enough to subscribe,
	// that first event is dropped.
	//
	// That used to self-heal by accident — with no direct catalog published the
	// discovery filters declined to deny, so the surface still worked until some
	// later event. Spec 102's initial rebuild (D15) publishes an EMPTY catalog at
	// init, which retires that accident: after it, a dropped first
	// servers.changed leaves the filters denying against an empty catalog and the
	// direct surface stays blank until an unrelated reconcile. Subscribing here
	// closes the window rather than depending on goroutine scheduling.
	server.routingEventsCh = server.runtime.SubscribeEvents()
	server.routingListenerDone = make(chan struct{})
	go server.listenForRoutingModeRefresh(server.routingEventsCh)

	// Spec 105 FR-004: index every config snapshot before it is published —
	// the observer runs on the exact *Config about to be stored — and the
	// startup snapshot now, which NewService stored without running any
	// observer (see warmProfileIndex).
	server.installProfilePublishObserver(mcpProxy)
	server.installRemoteMode()
	server.warmProfileIndex()

	server.runtime.StartBackgroundInitialization()

	return server, nil
}

// installProfilePublishObserver registers the pre-publish observer that indexes
// every config snapshot (Spec 105 FR-004) and, for a snapshot that changed a
// profile or the anonymous_profile, enqueues the FR-027 notification and the
// profiles.changed event (Spec 108-f F9, F10). One observer covers a
// profiles-service write and a hand edit alike. It returns the notifier (nil
// when the runtime has no config service).
func (s *Server) installProfilePublishObserver(mcpProxy *MCPProxyServer) *profileChangeNotifier {
	svc := s.runtime.ConfigService()
	if svc == nil {
		return nil
	}
	notifier := newProfileChangeNotifier(mcpProxy, func(name, change string) { s.runtime.EmitProfilesChanged(name, change, "") })
	mcpProxy.profileNotifier = notifier
	notifier.start()
	svc.AddPrePublishObserver(func(cfg *config.Config) {
		// The snapshot this one replaces, read BEFORE the warm path stores the
		// new pair: the FR-027 delta is computed between the two.
		var previous *config.Config
		if old := s.profileIndexes.Current(); old != nil {
			previous = old.cfg
		}
		s.profileIndexes.warmPublishing(cfg)
		if previous != nil && previous != cfg {
			notifier.enqueue(previous, cfg)
		}
	})
	return notifier
}

// trustedProxiesProvider yields the LIVE trusted_proxies list (Spec 107
// FR-027) through the runtime's config snapshot, evaluated per request.
func (s *Server) trustedProxiesProvider() config.TrustedProxiesProvider {
	return func() []string {
		if cfg := s.runtime.Config(); cfg != nil {
			return cfg.TrustedProxies
		}
		return nil
	}
}

// queryAPIKeyRejectLogInterval bounds how often a refused ?apikey= credential
// is logged.
const queryAPIKeyRejectLogInterval = time.Minute

// logQueryAPIKeyRejection warns that mcp_reject_query_apikey refused a request,
// so an operator can tell why a client got a bare 401. It names the caller's
// address and User-Agent and never the credential, and logs at most once per
// queryAPIKeyRejectLogInterval.
func (s *Server) logQueryAPIKeyRejection(r *http.Request) {
	now := time.Now().UnixMilli()
	last := s.queryAPIKeyRejectLogged.Load()
	if last != 0 && now-last < queryAPIKeyRejectLogInterval.Milliseconds() {
		return
	}
	if !s.queryAPIKeyRejectLogged.CompareAndSwap(last, now) {
		return
	}
	s.logger.Warn("Refused MCP request carrying ?apikey= (mcp_reject_query_apikey is on); reconnect the client so it sends X-API-Key or Authorization: Bearer",
		zap.String("remote_addr", r.RemoteAddr),
		zap.String("user_agent", r.UserAgent()),
		zap.String("path", r.URL.Path))
}

// mcpRequestMiddlewares wraps next in the per-request middlewares every MCP
// route shares, whichever way the request authenticated (mcpAuthMiddleware and
// the browser-login resource chain, Spec 132, both use it).
func (s *Server) mcpRequestMiddlewares(next http.Handler) http.Handler {
	// GH #1968: no log level stored for a session id this proxy never issued.
	next = unlessOwnGuard(func(h http.Handler) http.Handler { return setLevelSessionGuard(s.knownMCPSession, h) }, next)
	next = directRequestKindMiddleware(next)
	// Spec 137 FR-017a: a list answered without a title the registration
	// carries is followed to the end of its request.
	next = s.mcpProxy.titleListingMiddleware(next)
	// Spec 124 FR-003: the run name header, for MCP over HTTP.
	next = runNameMiddleware(next)
	// Spec 058 US3 (R1): drop a modern client's separately posted
	// notifications/cancelled before mcp-go can match it against another
	// client's in-flight request — every modern request shares session id "".
	return modernCancellationGuard(next)
}

// mcpAuthMiddleware wraps the MCP endpoint handler to inject AuthContext into the
// request context. The MCP endpoint is not behind the REST API key middleware, so
// this middleware extracts tokens from the request and creates the appropriate
// AuthContext for downstream MCP tool handlers to enforce scope restrictions.
//
// For agent tokens (mcp_agt_ prefix), it validates the token and sets an agent
// AuthContext with server/permission scopes. For the global API key, it sets an
// admin AuthContext.
//
// When config.EffectiveRequireMCPAuth is true (require_mcp_auth, or an enabled
// server-edition block — Spec 107 FR-029), unauthenticated requests are
// rejected with 401 Unauthorized. When false (default), unauthenticated
// requests get admin context for backward compatibility. Tray connections
// always bypass auth.
func (s *Server) mcpAuthMiddleware(next http.Handler) http.Handler {
	// Spec 105 FR-010 D13/gap G6: install the mutable direct-request-kind box
	// (mcp_direct_scope.go) on every request's ctx BEFORE it reaches mcp-go's
	// HandleMessage, which is what lets the BeforeListTools/BeforeCallTool
	// hooks (initRoutingModeServers) write this request's real kind into it —
	// the box must already be present when the hook runs, or the write is a
	// no-op and the direct discovery filters fall back to their safe
	// (list-time) default. Wrapping `next` here, rather than adding the box
	// separately in each of this middleware's several return branches, means
	// every branch's `next.ServeHTTP(w, r.WithContext(ctx))` carries it
	// automatically, on top of whatever AuthContext that branch attaches.
	// Harmless on every endpoint but /mcp/all, whose filters are the only
	// consumers.
	next = s.mcpRequestMiddlewares(next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// mcp_reject_query_apikey: refuse a URL-borne credential outright. It
		// must be a 401 and not "no token": with require_mcp_auth off a request
		// without a recognised credential is served as the anonymous
		// administrator, so silently ignoring the parameter would downgrade a
		// caller that thinks it is authenticated.
		if cfg := s.runtime.Config(); cfg != nil && cfg.MCPRejectQueryAPIKey && r.URL.Query().Has("apikey") {
			s.logQueryAPIKeyRejection(r)
			http.Error(w, `{"error":"A credential in the ?apikey= query parameter is not accepted on MCP endpoints. Send it as Authorization: Bearer <token> or X-API-Key."}`, http.StatusUnauthorized)
			return
		}
		token := httpapi.ExtractToken(r)
		if token == "" {
			// Check if MCP auth is required
			if cfg := s.runtime.Config(); config.EffectiveRequireMCPAuth(cfg) {
				// Tray connections are always trusted, even with require_mcp_auth
				source := transport.GetConnectionSource(r.Context())
				if source == transport.ConnectionSourceTray {
					ctx := auth.WithAuthContext(r.Context(), credentialKindContext(auth.AdminContext(), auth.CredentialKindSocket))
					next.ServeHTTP(w, r.WithContext(ctx))
					return
				}
				http.Error(w, `{"error":"Authentication required. Provide an API key or agent token."}`, http.StatusUnauthorized)
				return
			}
			// Tray connections carry OS-level authentication (Unix socket /
			// named pipe permissions), so they are a real identity even
			// without a token. Checked BEFORE the anonymous fallback so a
			// socket caller is not downgraded (issue #1148).
			if transport.GetConnectionSource(r.Context()) == transport.ConnectionSourceTray {
				ctx := auth.WithAuthContext(r.Context(), credentialKindContext(auth.AdminContext(), auth.CredentialKindSocket))
				next.ServeHTTP(w, r.WithContext(ctx))
				return
			}

			// No token provided — preserve existing unprotected MCP behavior.
			// Treat as admin (backward compatibility for MCP clients without
			// auth), but mark the context ANONYMOUS: issue #1148: this
			// deliberate upgrade is what let an unauthenticated caller through
			// a gate written as `authCtx != nil && !authCtx.IsAdmin()`. Every
			// operation that worked before still works; only the
			// secret-REVEALING check (AuthContext.CanRevealSecrets) tells the
			// two apart.
			ctx := auth.WithAuthContext(r.Context(), credentialKindContext(auth.AnonymousContext(), auth.CredentialKindAnonymous))
			next.ServeHTTP(w, r.WithContext(ctx))
			return
		}

		// Spec 132: a browser-login access token is valid only on its own
		// /mcp/oauth address (audience binding). Anywhere else it is refused,
		// also with require_mcp_auth off, but only while the feature is on or
		// was used: with it off and never used every answer is the previous one.
		if mcplogin.IsAccessToken(strings.TrimSpace(token)) && s.oauthLoginLive() {
			http.Error(w, `{"error":"This token is not valid for this endpoint."}`, http.StatusUnauthorized)
			return
		}

		// Check if this is an agent token OR a Spec 108-c client credential
		// (mcp_cli_): both authenticate on MCP through the same validator
		// (storage.ValidateAgentToken), which enforces the FR-021 fail-closed
		// invariants for whichever kind the prefix claims.
		if strings.HasPrefix(token, auth.TokenPrefixStr) || strings.HasPrefix(token, auth.ClientTokenPrefixStr) {
			cfg := s.runtime.Config()
			if cfg == nil {
				// Fail closed. Forwarding here would hand the request on with NO
				// AuthContext, and every scope predicate downstream reads an
				// absent context as an administrator (auth.IsScopedCaller) —
				// the one path where an unvalidated agent token could take the
				// administrator branches (Spec 105 PR D critique round 1).
				s.logger.Error("Agent token presented before any configuration was published; refusing",
					zap.String("remote_addr", r.RemoteAddr))
				http.Error(w, `{"error":"Server not ready"}`, http.StatusServiceUnavailable)
				return
			}

			hmacKey, err := auth.GetOrCreateHMACKey(cfg.DataDir)
			if err != nil {
				s.logger.Error("Failed to get HMAC key for agent token validation", zap.Error(err))
				http.Error(w, `{"error":"Internal server error"}`, http.StatusInternalServerError)
				return
			}

			storageManager := s.runtime.StorageManager()
			if storageManager == nil {
				s.logger.Error("Storage manager not available for agent token validation")
				http.Error(w, `{"error":"Internal server error"}`, http.StatusInternalServerError)
				return
			}

			agentToken, err := storageManager.ValidateAgentToken(token, hmacKey)
			if err != nil {
				s.logger.Warn("Agent token validation failed on MCP endpoint",
					zap.String("error", err.Error()),
					zap.String("remote_addr", r.RemoteAddr))
				http.Error(w, fmt.Sprintf(`{"error":"Agent token invalid: %s"}`, err.Error()), http.StatusUnauthorized)
				return
			}

			// Update last-used timestamp in background
			go func() {
				if updateErr := storageManager.UpdateAgentTokenLastUsedByHash(agentToken.TokenHash); updateErr != nil {
					s.logger.Warn("Failed to update agent token last-used timestamp",
						zap.String("name", agentToken.Name),
						zap.Error(updateErr))
				}
			}()

			authCtx := s.runtime.ApplyPolicyBinding(agentToken.AuthContext())
			ctx := auth.WithAuthContext(r.Context(), authCtx)
			next.ServeHTTP(w, r.WithContext(ctx))
			return
		}

		// Check if it matches the global API key — treat as admin
		cfg := s.runtime.Config()
		// Timing-safe compare; ConstantTimeEqual also rejects an empty key or
		// token, subsuming the previous `cfg.APIKey != ""` guard.
		if cfg != nil && auth.ConstantTimeEqual(token, cfg.APIKey) {
			ctx := auth.WithAuthContext(withAuthenticatedAPIKey(r.Context(), token), credentialKindContext(auth.AdminContext(), auth.CredentialKindAPIKey))
			next.ServeHTTP(w, r.WithContext(ctx))
			return
		}

		// Tray connections are trusted
		source := transport.GetConnectionSource(r.Context())
		if source == transport.ConnectionSourceTray {
			ctx := auth.WithAuthContext(r.Context(), credentialKindContext(auth.AdminContext(), auth.CredentialKindSocket))
			next.ServeHTTP(w, r.WithContext(ctx))
			return
		}

		// Token provided but doesn't match anything
		if cfg := s.runtime.Config(); config.EffectiveRequireMCPAuth(cfg) {
			// When auth is required, reject unrecognized tokens
			http.Error(w, `{"error":"Invalid authentication token"}`, http.StatusUnauthorized)
			return
		}
		// Backward compatibility: allow through with an ANONYMOUS admin
		// context. The token proved nothing, so it is no more of an identity
		// than no token at all (issue #1148).
		ctx := auth.WithAuthContext(r.Context(), credentialKindContext(auth.AnonymousContext(), auth.CredentialKindAnonymous))
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// credentialKindContext records which FR-001 credential source authenticated
// an /mcp request (Spec 107, auth.CredentialKind). An agent token's context
// carries agent_token from auth.AgentToken.AuthContext itself; the admin and
// anonymous constructors are stamped here.
func credentialKindContext(ac *auth.AuthContext, kind auth.CredentialKind) *auth.AuthContext {
	ac.CredentialKind = kind
	return ac
}

// createSelectiveWebUIProtectedHandler serves the Web UI without authentication.
// Since this handler is only mounted on /ui/*, all paths it receives are UI paths
// that should be served without authentication to allow the SPA to work properly.
// API endpoints are protected separately by the httpAPIServer middleware.
func (s *Server) createSelectiveWebUIProtectedHandler(handler http.Handler) http.Handler {
	// No authentication here; the handler is only mounted on /ui/* so it won't
	// receive API requests. The one addition: no page is ever framed (Spec 132
	// consent page, Spec 145 remote sign-in controls), so a hostile page cannot
	// overlay an Approve, Deny or Revoke button.
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Vue Router matches case-insensitively and the SPA answers unknown
		// paths, so compare the cleaned path without regard to case.
		// Spec 145: no Web UI page is framed. The remote sign-in controls
		// (Clients -> Remote, the profile allow_remote switch) are reachable
		// from any page through client-side redirects, so protecting only
		// their paths would not hold.
		w.Header().Set("Content-Security-Policy", "frame-ancestors 'none'")
		w.Header().Set("X-Frame-Options", "DENY")
		handler.ServeHTTP(w, r)
	})
}

// GetStatus returns the current server status
func (s *Server) GetStatus() interface{} {
	status := s.runtime.StatusSnapshot(s.IsRunning())
	if status != nil {
		status["listen_addr"] = s.GetListenAddress()
		status["process_pid"] = os.Getpid()
	}
	return status
}

// TriggerOAuthLogin starts an in-process OAuth flow for the given server name.
// Used by the tray to avoid cross-process DB locking issues during OAuth.
func (s *Server) TriggerOAuthLogin(serverName string) error {
	s.logger.Info("Tray requested OAuth login", zap.String("server", serverName))
	manager := s.runtime.UpstreamManager()
	if manager == nil {
		return fmt.Errorf("upstream manager not initialized")
	}
	if err := manager.StartManualOAuth(serverName, true); err != nil {
		s.logger.Error("Failed to start in-process OAuth", zap.String("server", serverName), zap.Error(err))
		return err
	}
	return nil
}

// GetDockerRecoveryStatus returns the current Docker recovery status
func (s *Server) GetDockerRecoveryStatus() *storage.DockerRecoveryState {
	return s.runtime.GetDockerRecoveryStatus()
}

// IsDockerAvailable reports whether the host has a reachable Docker daemon via
// a real probe. The /api/v1/docker/status endpoint uses this for genuine
// availability rather than the synthetic recovery-state value (MCP-2478).
func (s *Server) IsDockerAvailable() bool {
	return s.runtime.IsDockerAvailable()
}

// StatusChannel returns a channel that receives status updates
func (s *Server) StatusChannel() <-chan interface{} {
	return s.statusCh
}

// EventsChannel exposes runtime events for tray/UI consumers.
// Deprecated: Use SubscribeEvents for per-client subscriptions to avoid event competition.
func (s *Server) EventsChannel() <-chan runtime.Event {
	return s.eventsCh
}

// SubscribeEvents creates a new per-client event subscription channel.
// Each SSE client should get its own channel to avoid competing for events.
func (s *Server) SubscribeEvents() chan runtime.Event {
	if s.runtime == nil {
		return nil
	}
	return s.runtime.SubscribeEvents()
}

// UnsubscribeEvents closes and removes the subscription channel.
func (s *Server) UnsubscribeEvents(ch chan runtime.Event) {
	if s.runtime == nil || ch == nil {
		return
	}
	s.runtime.UnsubscribeEvents(ch)
}

// Attention returns the current needs-attention list (Spec 109 FR-001), the
// same snapshot the runtime's debounced subscriber maintains.
func (s *Server) Attention() []contracts.AttentionItem {
	if s.runtime == nil {
		return nil
	}
	return s.runtime.Attention()
}

// GetReviewQueue forwards the REST review read through the production server
// controller to the runtime implementation. The HTTP API is mounted with
// *Server as its controller, so handler-level tests alone do not prove this
// adapter is wired.
func (s *Server) GetReviewQueue(ctx context.Context) (*runtime.ReviewQueue, error) {
	if s.runtime == nil {
		return nil, fmt.Errorf("runtime unavailable")
	}
	return s.runtime.GetReviewQueue(ctx)
}

// GetReviewQueueWithSkills forwards the caller-aware queue read (Spec 125
// FR-019a: a caller that may not see held skills reads no skill approvals).
func (s *Server) GetReviewQueueWithSkills(ctx context.Context, includeSkills bool) (*runtime.ReviewQueue, error) {
	if s.runtime == nil {
		return nil, fmt.Errorf("runtime unavailable")
	}
	return s.runtime.GetReviewQueueWithSkills(ctx, includeSkills)
}

// GetServerReview forwards the scoped REST review read to the runtime.
func (s *Server) GetServerReview(ctx context.Context, serverName string) (*runtime.ServerReview, error) {
	if s.runtime == nil {
		return nil, fmt.Errorf("runtime unavailable")
	}
	return s.runtime.GetServerReview(ctx, serverName)
}

// GetManagementService returns the management service instance from runtime.
// Returns nil if service hasn't been set yet.
func (s *Server) GetManagementService() management.Service {
	if s.runtime == nil {
		return nil
	}
	return s.runtime.GetManagementService()
}

// updateStatus updates the current status and notifies subscribers
func (s *Server) updateStatus(phase runtime.Phase, message string) {
	s.runtime.UpdatePhase(phase, message)
}

func (s *Server) enqueueStatusSnapshot() {
	snapshot := s.runtime.StatusSnapshot(s.IsRunning())
	if snapshot != nil {
		snapshot["listen_addr"] = s.GetListenAddress()
	}
	select {
	case s.statusCh <- snapshot:
	default:
	}
}

func (s *Server) forwardRuntimeStatus() {
	// Emit initial snapshot so SSE clients have data immediately.
	s.enqueueStatusSnapshot()

	statusCh := s.runtime.StatusChannel()
	for {
		select {
		case <-s.listenersDone:
			return
		case _, ok := <-statusCh:
			if !ok {
				return
			}
			s.enqueueStatusSnapshot()
		}
	}
}

// routingListenerBeforeEvent is a test seam: it runs in the routing listener
// before each event is handled. Nil in production.
var routingListenerBeforeEvent func(runtime.Event)

// listenForRoutingModeRefresh subscribes to server events and refreshes routing
// mode tool sets when upstream servers change (Spec 031), and re-applies the
// security scanner's opt-in deep-scan gate on config hot-reload (Spec 077 US3).
func (s *Server) listenForRoutingModeRefresh(eventCh chan runtime.Event) {
	if s.routingListenerDone != nil { // nil for fixtures that start the listener by hand
		defer close(s.routingListenerDone)
	}
	defer s.runtime.UnsubscribeEvents(eventCh)

	for evt := range eventCh {
		if routingListenerBeforeEvent != nil {
			routingListenerBeforeEvent(evt)
		}
		// Unsubscribing closes the channel but leaves its buffered events to be
		// delivered; a handler for one of them must not run once Shutdown has
		// begun (config.reloaded re-applies process-global scanner state).
		s.mu.RLock()
		down := s.shutdown
		s.mu.RUnlock()
		if down {
			continue
		}
		// Every config event follows a snapshot publication (config.saved,
		// config.reloaded and servers.changed are all emitted after the new
		// *Config is current), so index the new snapshot here rather than in
		// the first request that reads it (Spec 105 FR-004, warmProfileIndex).
		switch evt.Type {
		case runtime.EventTypeServersChanged, runtime.EventTypeConfigReloaded, runtime.EventTypeConfigSaved:
			s.warmProfileIndex()
			if s.mcpProxy != nil && s.mcpProxy.autoRouting != nil {
				s.mcpProxy.autoRouting.observeConfig()
			}
		}
		switch evt.Type {
		case runtime.EventTypeOAuthTokenRefreshed:
			// A server that could not list its tools because its token refresh
			// was failing can list again now; republish the direct and
			// single-server surfaces at once instead of on the retry timer
			// (GH #1929 release QA).
			if s.mcpProxy != nil {
				s.mcpProxy.RetryPendingDirectRebuild()
			}
		case runtime.EventTypeServersChanged:
			s.logger.Debug("servers changed, refreshing routing mode tools",
				zap.String("event_type", string(evt.Type)))
			if s.mcpProxy != nil {
				s.mcpProxy.RefreshDirectModeTools()
				s.mcpProxy.RefreshCodeExecModeTools()
				s.mcpProxy.RefreshPrompts()
				// Spec 139: rebuild the aggregated upstream resources.
				s.mcpProxy.RequestResourcesRefresh()
				// retrieve_tools' description names the reachable servers;
				// re-list clients when that set changes.
				s.mcpProxy.NotifyUpstreamInventoryChanged()
			}
			// Spec 086 stage 3 (FR-011): a scan-mode server is quarantined on add
			// and must have its baseline scan triggered so the settle handler can
			// auto-approve it. servers.changed is the add/reconcile signal; kick a
			// one-shot admission scan for any scan-mode, still-quarantined,
			// never-scanned server. Idempotent (see maybeStartAdmissionScans).
			s.maybeStartAdmissionScans(context.Background())
			// Every NEWLY admitted server, in ANY trust mode, also gets one
			// INFORMATIONAL Pass-1 baseline scan so its security badge is
			// populated. It drives no gating and deliberately skips the servers
			// the scan-mode admission gate above already owns.
			s.maybeStartInformationalScans(s.informationalScanContext())
		case runtime.EventTypeConfigReloaded:
			// Spec 077 US3: config hot-reload (file edit or /api/v1/config/apply)
			// must re-gate the scanner so a security.deep_scan.* toggle takes
			// effect without a restart. Fires on both reload paths, which both
			// emit config.reloaded.
			s.reapplyScannerSecurityConfig()
			// PR #973: aggregate_upstream_prompts is hot-reloadable. RefreshPrompts
			// reads the live snapshot, so re-run it on config reload to apply a
			// lone flag flip without a restart. (servers.changed already refreshes
			// prompts in its own case; config.reloaded fires for a config-only edit.)
			if s.mcpProxy != nil {
				s.mcpProxy.RefreshPrompts()
				// Spec 139: aggregate_upstream_resources is hot-reloadable.
				s.mcpProxy.RequestResourcesRefresh()
				// UX audit F16: enable_code_execution is hot-reloadable. The
				// routing-mode tool surfaces build their code_execution entry
				// (live tool or "disabled" stub) from the live config snapshot,
				// but they build it ONCE at init — so without this the /mcp
				// surface kept serving the stale stub, which refuses every call,
				// until a restart. Same shape as RefreshPrompts above: cheap,
				// idempotent, static construction on this one listener goroutine.
				s.mcpProxy.RefreshCodeExecutionAvailability()
				// Spec 125 FR-026: enable_skills is hot-reloadable; the skill
				// tools follow the live switch on every surface.
				s.mcpProxy.RefreshSkillsAvailability()
				// Spec 102 FR-014: direct_tool_response_mode is hot-reloadable,
				// but unlike the settings above the direct listing is
				// REGISTERED state — reading the live config on the next call
				// changes nothing, so the surface has to be rebuilt. Guarded on
				// a real change: SetTools re-registers everything and emits
				// notifications/tools/list_changed to every initialized
				// session, so an unguarded call would make any unrelated config
				// edit look, to a client, exactly like the tool set changing.
				s.mcpProxy.RefreshDirectModeToolsOnSerializationChange()
				// advertise_upstream_servers is hot-reloadable: re-list
				// retrieve_tools clients when it flips (guarded on change).
				s.mcpProxy.NotifyUpstreamInventoryChanged()
			}
		case runtime.EventTypeUpstreamResourcesChanged:
			// Spec 139: a session re-initialized in place; the aggregated
			// resources listed on the old session are rebuilt.
			if s.mcpProxy != nil {
				s.mcpProxy.RequestResourcesRefresh()
			}
		case runtime.EventTypeUpstreamPromptsChanged:
			// F13: an upstream added/removed a prompt at runtime (debounced
			// notifications/prompts/list_changed). Rebuild only the aggregated
			// prompt set — RefreshPrompts is a no-op when prompts or aggregation
			// are disabled. Runs on THIS single listener goroutine, the same one
			// servers.changed/config.reloaded use, so it never races another
			// RefreshPrompts (no new reentrancy).
			if s.mcpProxy != nil {
				s.mcpProxy.RefreshPrompts()
			}
		}
	}
}

// scanDecisionTimeout bounds one decision, whose approval asks Docker for the
// server's image digest.
const scanDecisionTimeout = 2 * time.Minute

// handleScanDecision acts on one completed, non-dry-run scan job: first the
// scan-mode admission gate (spec 086 FR-011: a clean baseline unquarantines a
// new server, anything else leaves it quarantined), then the capture of a
// still-quarantined server's definitions for review. The scanner calls it once
// per job (SetScanDecisionHook), on a goroutine of its own, so a stuck decision
// (Docker not answering) holds up no other server.
//
// Decisions of one server never overlap: the gate reads "never approved before"
// ahead of the approval, so an overlapping second one could undo a quarantine
// the operator set after the first. A job that finishes meanwhile makes the
// running call decide once more, on the then current state.
func (s *Server) handleScanDecision(job *scanner.ScanJob) {
	if job == nil || job.DryRun {
		return
	}
	name := job.ServerName
	s.scanDecisionMu.Lock()
	if _, running := s.scanDecisions[name]; running {
		s.scanDecisions[name] = job
		s.scanDecisionMu.Unlock()
		return
	}
	if s.scanDecisions == nil {
		s.scanDecisions = make(map[string]*scanner.ScanJob)
	}
	s.scanDecisions[name] = nil
	s.scanDecisionMu.Unlock()

	for job != nil {
		s.decideCompletedScan(job)
		s.scanDecisionMu.Lock()
		job = s.scanDecisions[name]
		if job == nil {
			delete(s.scanDecisions, name)
		} else {
			s.scanDecisions[name] = nil
		}
		s.scanDecisionMu.Unlock()
	}
}

// decideCompletedScan is one decision of handleScanDecision.
func (s *Server) decideCompletedScan(job *scanner.ScanJob) {
	// Counted under the lock that sets the shutdown flag, so Shutdown either
	// waits for this decision or it does not start.
	s.mu.RLock()
	if s.shutdown {
		s.mu.RUnlock()
		return
	}
	s.scanDecisionWG.Add(1)
	s.mu.RUnlock()
	defer s.scanDecisionWG.Done()

	ctx, cancel := context.WithTimeout(context.Background(), scanDecisionTimeout)
	defer cancel()
	s.maybeAutoApproveScanSettled(ctx, job)
	s.maybeCaptureReviewDefinitions(job)
	// Spec 137 FR-010: titles withheld for want of a complete scan are decided
	// again, only for the server this job scanned.
	if err := s.runtime.ReevaluateServerTitlesAt(job.ServerName, job.Incarnation); err != nil {
		s.logger.Debug("titles not re-evaluated after a scan", zap.String("server", job.ServerName), zap.Error(err))
	}
}

// shouldAutoApproveScanSettled is the pure spec 086 stage-3 async admission
// predicate (FR-011). It returns true ONLY for a scan-mode server that is still
// quarantined and whose freshly-read baseline verdict is GREEN ("clean" —
// FR-013). Every other combination fails closed (SC-003): manual servers never
// auto-approve (US2 scenario 4); auto servers are never quarantined so there is
// nothing to do; a non-quarantined server is skipped to break the
// ApproveServer -> unquarantine -> reconnect re-entrancy loop and to ignore
// stale/replayed settle events; any verdict other than "clean" (warnings,
// dangerous, failed, not_scanned, scanning) or an empty verdict leaves the
// server quarantined.
func shouldAutoApproveScanSettled(mode config.TrustMode, quarantined bool, verdict string) bool {
	return mode == config.TrustModeScan && quarantined && verdict == "clean"
}

// maybeAutoApproveScanSettled implements the spec 086 stage-3 async new-server
// admission gate (FR-011). Given the server named in a settled scan event, it
// re-resolves the server's trust mode and current quarantine state from the live
// config and re-reads a FRESH baseline verdict (the settle payload carries only
// status + finding counts, never the verdict), then approves only when
// shouldAutoApproveScanSettled says so. ApproveServer(force=false) provides
// defense in depth: it independently re-gates on hard-tier findings and refuses
// if there is no scan report, so a stale or buggy verdict still cannot
// unquarantine a dangerous or unscanned server.
//
// Only the live job supplies positive evidence. The latest summary can
// still veto release. The service validates again inside the commit. A job
// overtaken by a new or changed tool, or by another signature bundle, leaves
// the server quarantined and starts a new scan.
func (s *Server) maybeAutoApproveScanSettled(ctx context.Context, job *scanner.ScanJob) {
	scanSvc := s.securityScannerSvc()
	if job == nil || job.ServerName == "" || scanSvc == nil {
		return
	}
	serverName := job.ServerName
	sc := s.findServerConfig(serverName)
	if sc == nil {
		// No live config entry (not-yet-loaded / removed): fail closed, skip.
		return
	}
	mode := sc.EffectiveTrustMode()
	// Cheap trust-mode gate before the (cached) verdict read: only an explicit
	// trust_mode: scan, still-quarantined server can possibly auto-approve. The
	// default tier (no trust_mode) also resolves to scan, but its admission
	// stays with a person.
	if !sc.AdmitsOnCleanScan() || !sc.Quarantined {
		return
	}
	// Spec 101 US3: a post-activation re-protection job analyses the stored
	// approved/held contracts, not the live tool list an admission verdict is
	// about. Its settle must never drive this gate.
	if isReprotectScan(job) {
		return
	}
	// Spec 101 FR-007: a degraded signature bundle (unsigned external drop, an
	// embedded corpus below the watermark, an operator authority with no bundle
	// or baseline) means the offline tier's coverage is not the coverage a
	// green verdict assumes. Suspend auto-approval; the server stays
	// quarantined for human review.
	if s.bundleAdmissionSuspended(serverName) {
		return
	}
	// Admission-window gate (spec 086 FR-011 is a NEW-server admission gate).
	// A prior integrity baseline means the server was already approved/
	// unquarantined at least once, so this quarantine is a deliberate operator
	// re-quarantine (or a rug-pull re-quarantine), NOT the initial admission —
	// never silently override that by auto-approving on a later clean settle.
	if scanSvc.HasApprovalBaseline(serverName) {
		s.logger.Debug("scan-mode server has a prior approval baseline; not auto-approving on settle (respect operator re-quarantine)",
			zap.String("server", serverName))
		return
	}
	verdict := ""
	if summary := scanSvc.GetScanSummary(ctx, serverName); summary != nil {
		verdict = summary.Status
	}
	if !shouldAutoApproveScanSettled(mode, sc.Quarantined, verdict) {
		s.logger.Debug("scan-mode server not auto-approved on settle (fail closed)",
			zap.String("server", serverName),
			zap.String("verdict", verdict))
		return
	}
	err := scanSvc.AdmitScannedServer(ctx, job)
	if errors.Is(err, scanner.ErrAdmissionOutdated) {
		s.rescanForAdmission(scanSvc, job, err)
		return
	}
	if err != nil {
		// ApproveServer's own hard-tier/missing-report gate can reject; that is the
		// intended fail-closed outcome, not a fatal error. Log and leave quarantined.
		s.logger.Warn("auto-approve of scan-mode server after green scan was rejected",
			zap.String("server", serverName),
			zap.Error(err))
		return
	}
	s.logger.Info("auto-approved scan-mode server after green baseline scan (spec 086 FR-011)",
		zap.String("server", serverName))
}

// isReprotectScan reports whether job is a post-activation re-protection scan
// (it carries the activated bundle's digest).
func isReprotectScan(job *scanner.ScanJob) bool {
	return job.ScanContext != nil && job.ScanContext.BundleDigest != ""
}

// maxAdmissionRescans bounds the scans started in a row because the server
// changed under each one. A server that keeps changing waits for a person.
const maxAdmissionRescans = 3

// rescanForAdmission starts a new scan of a server whose clean scan (job) was
// out of date when it was to admit the server.
func (s *Server) rescanForAdmission(scanSvc securityScannerService, job *scanner.ScanJob, reason error) {
	if job.AdmissionRescans >= maxAdmissionRescans {
		s.logger.Warn("server keeps changing while it is scanned; it stays quarantined for review",
			zap.String("server", job.ServerName), zap.Error(reason))
		return
	}
	if !s.stillAwaitsAdmission(scanSvc, job) {
		return
	}
	s.logger.Info("clean scan is out of date; scanning the quarantined server again",
		zap.String("server", job.ServerName), zap.Error(reason))
	// Not the decision's context: the scan outlives the decision.
	ctx := scanner.WithAdmissionRetry(s.informationalScanContext(), job)
	if !scanner.ScannerPolicyApplied() {
		// A scan started before the committed signature settings are in force
		// would be out of date too and use up the attempts.
		go func() {
			if waitScannerPolicyApplied(ctx, admissionPolicyWait) && s.stillAwaitsAdmission(scanSvc, job) {
				s.startAdmissionRescan(ctx, scanSvc, job)
			}
		}()
		return
	}
	s.startAdmissionRescan(ctx, scanSvc, job)
}

// stillAwaitsAdmission reports whether the server job scanned still waits for an
// automatic admission. Asked again after a wait: it may have been released or
// replaced meanwhile. A disabled server needs no check: the retry never connects.
func (s *Server) stillAwaitsAdmission(scanSvc securityScannerService, job *scanner.ScanJob) bool {
	inc, ok := s.ServerIncarnation(job.ServerName)
	sc := s.findServerConfig(job.ServerName)
	return ok && inc == job.Incarnation && sc != nil && sc.Quarantined && sc.AdmitsOnCleanScan() &&
		!scanSvc.HasApprovalBaseline(job.ServerName) && !s.bundleAdmissionSuspended(job.ServerName)
}

// admissionPolicyWait is longer than the scanner takes to repair a lost policy
// change (the runtime compares them every 10 seconds).
const admissionPolicyWait = time.Minute

// waitScannerPolicyApplied waits at most limit and is false only when ctx ended.
func waitScannerPolicyApplied(ctx context.Context, limit time.Duration) bool {
	deadline := time.After(limit)
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for !scanner.ScannerPolicyApplied() {
		select {
		case <-ctx.Done():
			return false
		case <-deadline:
			return true
		case <-tick.C:
		}
	}
	return ctx.Err() == nil
}

func (s *Server) startAdmissionRescan(ctx context.Context, scanSvc securityScannerService, job *scanner.ScanJob) {
	if _, err := scanSvc.StartScan(ctx, job.ServerName, false, nil, ""); err != nil {
		s.logger.Warn("could not start the new scan; the server stays quarantined",
			zap.String("server", job.ServerName), zap.Error(err))
	}
}

// bundleAdmissionSuspended reports whether scan-mode auto-approval is suspended
// because the active TPA bundle runs with degraded coverage (Spec 101 FR-007).
// The suspension is logged once per distinct reason, not once per settle event;
// a recovered bundle resets the latch so a later degradation logs again.
func (s *Server) bundleAdmissionSuspended(serverName string) bool {
	degraded, reason := scanner.BundleCoverageDegraded()
	s.bundleDegradedMu.Lock()
	if !degraded {
		s.bundleDegradedLogged = ""
		s.bundleDegradedMu.Unlock()
		return false
	}
	first := s.bundleDegradedLogged != reason
	s.bundleDegradedLogged = reason
	s.bundleDegradedMu.Unlock()
	if first {
		s.logger.Info("scan-mode auto-approval suspended: TPA signature bundle coverage is degraded; servers stay quarantined for human review (Spec 101 FR-007)",
			zap.String("reason", reason),
			zap.String("server", serverName))
	}
	return true
}

// maybeStartAdmissionScans implements the "trigger a scan" half of spec 086
// stage-3 new-server admission (FR-011). A scan-mode server is quarantined on
// add; without this, nothing ever starts its baseline scan, so it would stay
// quarantined forever (the settle handler never fires). Called on every
// servers.changed, it kicks a one-shot baseline scan for each scan-mode,
// still-quarantined, never-scanned server. Idempotent: the in-memory kicked-set
// plus the "already scanned" verdict guard keep the servers.changed stream from
// restarting an in-flight or completed scan.
func (s *Server) maybeStartAdmissionScans(ctx context.Context) {
	if s.securityScannerSvc() == nil {
		return
	}
	// Read servers from storage (RLock-guarded, returns fresh ServerConfig copies)
	// rather than ranging runtime.Config().Servers: Config() hands back a shared,
	// lock-free snapshot whose Servers slice/structs other goroutines (and some
	// tests) mutate in place, so iterating it from this background event-loop
	// goroutine is a data race. ListUpstreamServers is serialized against
	// SaveUpstreamServer by the storage manager mutex.
	sm := s.runtime.StorageManager()
	if sm == nil {
		return
	}
	servers, err := sm.ListUpstreamServers()
	if err != nil {
		s.logger.Debug("admission scan sweep: failed to list servers", zap.Error(err))
		return
	}
	for _, sc := range servers {
		if sc == nil {
			continue
		}
		s.maybeStartAdmissionScan(ctx, sc)
	}
}

// maybeStartAdmissionScan triggers the one-shot admission baseline scan for a
// single server if it is scan-mode, still quarantined, and has never been
// scanned. StartScan auto-connects the quarantined server (for tool-definition
// export), scans, and emits the debounced EventTypeSecurityScanSettled that
// maybeAutoApproveScanSettled consumes. The scan is launched on its own
// goroutine so the event loop is never blocked; a launch failure clears the
// kicked flag so a later servers.changed can retry.
func (s *Server) maybeStartAdmissionScan(ctx context.Context, sc *config.ServerConfig) {
	scanSvc := s.securityScannerSvc()
	if sc == nil || scanSvc == nil {
		return
	}
	if !sc.AdmitsOnCleanScan() || !sc.Quarantined {
		return
	}
	// A disabled server cannot be connected for a scan. Enabling it emits
	// servers.changed, which brings it back here.
	if !sc.Enabled {
		return
	}
	// Already scanned (scanning/clean/failed/…): the admission scan already ran
	// or a manual scan is in flight. GetScanSummary returns nil only when no
	// scan job exists yet — the sole "never scanned" signal.
	if summary := scanSvc.GetScanSummary(ctx, sc.Name); summary != nil {
		return
	}
	// A prior approval baseline means this is a re-quarantine of a server that
	// was already admitted once, not a first-time admission — do not re-scan or
	// auto-approve it (aligns with the settle handler's admission-window gate).
	if scanSvc.HasApprovalBaseline(sc.Name) {
		return
	}
	name := sc.Name
	inc, _ := s.ServerIncarnation(name)
	s.admissionScanMu.Lock()
	if kicked, ok := s.admissionScanKicked[name]; ok && kicked == inc {
		s.admissionScanMu.Unlock()
		return
	}
	s.admissionScanKicked[name] = inc
	s.admissionScanMu.Unlock()

	s.logger.Info("triggering admission baseline scan for scan-mode server (spec 086 FR-011)",
		zap.String("server", name))
	go func() {
		if _, err := scanSvc.StartScan(ctx, name, false, nil, ""); err != nil {
			s.logger.Warn("admission baseline scan failed to start; will retry on next servers.changed",
				zap.String("server", name),
				zap.Error(err))
			s.admissionScanMu.Lock()
			if s.admissionScanKicked[name] == inc {
				delete(s.admissionScanKicked, name)
			}
			s.admissionScanMu.Unlock()
		}
	}()
}

// findServerConfig returns the live ServerConfig for serverName, or nil if
// absent.
//
// Reads from STORAGE, not runtime.Config().Servers. The snapshot Config() hands
// back is shared and lock-free, and its ServerConfig structs are mutated in
// place by other goroutines — so ranging it from this background event-loop
// goroutine is a genuine data race (the same hazard maybeStartAdmissionScans
// documents, and one the race detector reports against this function's only
// caller, maybeAutoApproveScanSettled, once anything actually settles a scan).
// ListUpstreamServers is serialized against SaveUpstreamServer by the storage
// manager mutex and returns fresh copies.
//
// TRADE-OFF (cross-model review, PR #1031). Storage is not a strictly better
// source: Runtime.ApplyConfig publishes the new config and emits
// config.reloaded / servers.changed BEFORE the goroutine it spawns reaches
// LoadConfiguredServers, so for that window storage still holds the PREVIOUS
// records. A scan settling inside it resolves the old policy — e.g. a server
// the operator just moved off trust_mode:"scan" can still be seen as scan-mode
// and quarantined here, and auto-approved on a clean verdict.
//
// Storage is still the right read: the alternative races (the config snapshot's
// ServerConfig structs are mutated in place, which the race detector reports
// against this function), and a sub-second staleness window on a fail-closed
// path is a smaller defect than undefined behaviour. Closing it properly means
// making ApplyConfig synchronize storage before it emits — a change to the
// config-apply pipeline, not to this reader.
func (s *Server) findServerConfig(serverName string) *config.ServerConfig {
	sm := s.runtime.StorageManager()
	if sm == nil {
		return nil
	}
	servers, err := sm.ListUpstreamServers()
	if err != nil {
		s.logger.Debug("findServerConfig: failed to list servers",
			zap.String("server", serverName),
			zap.Error(err))
		return nil
	}
	for _, sc := range servers {
		if sc != nil && sc.Name == serverName {
			return sc
		}
	}
	return nil
}

// configureTPABundle installs the offline TPA signature corpus named by
// security.tpa_bundle_path (or MCPPROXY_TPA_BUNDLE_PATH, which outranks it)
// regardless of transport. Nil-safe: a config with no security block runs the
// corpus embedded in this build. Idempotent — startup and every hot-reload call
// it with the same resolution rule.
func configureTPABundle(cfg *config.Config, logger *zap.Logger) {
	var sec *config.SecurityConfig
	if cfg != nil {
		sec = cfg.Security
	}
	scanner.ConfigureBundleFromConfig(sec, logger)
}

// configureTPABundleRuntime injects the persistent TPA bundle state store and the
// data directory into the scanner's bundle runtime (Spec 101 Δ4). It must run
// once, before the first configureTPABundle: it resets the runtime. A nil
// storage manager is passed as an untyped nil interface so the runtime keeps its
// state in memory rather than dereferencing a nil *storage.Manager.
func configureTPABundleRuntime(rt *runtime.Runtime, cfg *config.Config) {
	dataDir := ""
	if cfg != nil {
		dataDir = cfg.DataDir
	}
	if rt != nil {
		if sm := rt.StorageManager(); sm != nil {
			scanner.SetBundleRuntime(sm, dataDir)
			return
		}
	}
	scanner.SetBundleRuntime(nil, dataDir)
}

// reapplyScannerSecurityConfig re-applies the opt-in deep-scan gate (and the
// engine-wide default isolation mode) to the running scanner service from the
// live config, so a config hot-reload takes effect without a restart (Spec 077
// US3). Mirrors the startup wiring; idempotent and nil-safe.
func (s *Server) reapplyScannerSecurityConfig() {
	cfg := s.runtime.Config()
	// The TPA corpus is reconfigured on EVERY transport, including stdio where
	// there is no scanner Service at all — the scan gate still runs (spec 086
	// FR-019 hot-reload).
	configureTPABundle(cfg, s.logger)
	// Spec 087 FR-016 / Spec 101 US3 (B8): tell the refresher the security
	// config changed. Non-blocking; on every transport, like the corpus above.
	if nudger := s.bundleNudgerOrNil(); nudger != nil {
		var sec *config.SecurityConfig
		if cfg != nil {
			sec = cfg.Security
		}
		nudger.Nudge(sec)
	}
	scanSvc := s.securityScannerSvc()
	if scanSvc == nil {
		return
	}
	if cfg == nil {
		return
	}
	scanSvc.ApplySecurityConfig(cfg.Security)
	// A re-protection sweep suspended by auto_baseline_scan=false resumes when
	// the switch is back on (Spec 101 FR-019). Off the event loop: it scans.
	go s.resumeSuspendedReprotect()
	if cfg.DockerIsolation != nil {
		scanSvc.SetIsolationMode(string(cfg.DockerIsolation.ResolvedMode()))
	}
	s.logger.Debug("Re-applied security scanner config on hot-reload",
		zap.Bool("deep_scan_enabled", scanSvc.DeepScanEnabled()))
}

// Start starts the MCP proxy server
func (s *Server) Start(ctx context.Context) error {
	// Spec 024: Track server start time for lifecycle events
	s.mu.Lock()
	s.startTime = time.Now()
	s.mu.Unlock()

	s.logger.Info("Starting MCP proxy server")

	// Handle graceful shutdown when context is cancelled (for full application shutdown only)
	go func() {
		<-ctx.Done()
		if h := s.testHookRunWatcher; h != nil {
			h()
		}
		s.logger.Info("Main context cancelled, shutting down server")
		// First shutdown the HTTP server. Bound to this run: after StopServer
		// and a new StartServer in the same process, "the server" is a newer
		// run with its own context and its own watcher, and is left alone.
		if err := s.stopServer(&serverRun{ctx: ctx}); err != nil {
			s.logger.Error("Error stopping server during context cancellation", zap.Error(err))
		}
		// Then shutdown the rest (only for full application shutdown, not server restarts)
		// We distinguish this by checking if the cancelled context is the application context
		runtimeCtx := s.runtime.AppContext()
		s.mu.Lock()
		alreadyShutdown := s.shutdown
		isAppContext := (ctx == runtimeCtx)
		s.mu.Unlock()

		if !alreadyShutdown && isAppContext {
			s.logger.Info("Application context cancelled, performing full shutdown")
			if err := s.Shutdown(); err != nil {
				s.logger.Error("Error during context-triggered shutdown", zap.Error(err))
			}
		} else if !isAppContext {
			s.logger.Info("Server context cancelled, server stop completed")
		}

		s.logger.Info("SERVER SHUTDOWN SEQUENCE COMPLETED")
		_ = s.logger.Sync()
	}()

	cfg := s.runtime.Config()
	listenAddr := ""
	if cfg != nil {
		listenAddr = cfg.Listen
	}

	// Determine transport mode based on listen address
	if listenAddr != "" && listenAddr != ":0" {
		// Start the MCP server in HTTP mode (Streamable HTTP)
		s.logger.Info("Starting MCP server",
			zap.String("transport", "streamable-http"),
			zap.String("listen", listenAddr))

		// Create Streamable HTTP server with custom routing
		// Use the MCP server instance that corresponds to the configured routing_mode
		routingMode := ""
		if cfg != nil {
			routingMode = cfg.RoutingMode
		}
		// Record what /mcp is ACTUALLY bound to, resolved the same way
		// GetMCPServerForMode resolves it (an unrecognised value falls back to
		// retrieve_tools). Every surface that reports "the routing mode" reads
		// this, not the config: the config can move underneath a running
		// process — a restart-pending API change, or a hand-edited file the
		// watcher hot-reloads — and reporting it would name a surface /mcp is
		// not serving.
		s.runtime.SetServedRoutingMode(config.ResolveRoutingMode(routingMode))
		if routingMode == config.RoutingModeAuto {
			s.logger.Info("routing_mode \"auto\": /mcp serves each session the largest tool surface that fits context_budget_tokens (GET /api/v1/routing)",
				zap.Int("context_budget_tokens", cfg.EffectiveContextBudgetTokens()))
		}
		streamableServer := server.NewStreamableHTTPServer(s.mcpProxy.GetMCPServerForMode(routingMode),
			clientFacingStreamableOptions(s.liveConfig)...)

		// Create custom HTTP server for handling multiple routes
		if err := s.startCustomHTTPServer(ctx, streamableServer); err != nil {
			var portErr *PortInUseError
			if errors.As(err, &portErr) {
				return err
			}
			return fmt.Errorf("MCP Streamable HTTP server error: %w", err)
		}

		s.runtime.SetRunning(true)
	} else {
		// Start the MCP server in stdio mode
		s.logger.Info("Starting MCP server", zap.String("transport", "stdio"))

		// Update status to show server is now running
		s.updateStatus(runtime.PhaseRunning, "Server is running in stdio mode")
		s.runtime.SetRunning(true)

		// Spec 024: Emit system_start activity event for stdio mode
		startupDurationMs := time.Since(s.startTime).Milliseconds()
		configPath := ""
		if s.runtime != nil {
			configPath = s.runtime.ConfigPath()
		}
		s.runtime.EmitActivitySystemStart(
			httpapi.GetBuildVersion(),
			"stdio",
			startupDurationMs,
			configPath,
		)

		// Spec 101 FR-019 (B17): the startup catch-up runs on stdio too. The
		// construction-time bundle activation predates the activation observer
		// and a stdio process has no HTTP startup path, so without this a
		// restart that serves a different bundle than the last run would leave
		// pending/changed tools carrying the old bundle's verdict. There is no
		// scanner Service here: leg (i), the held-evidence refresh, runs and
		// leg (ii), the cached informational scan, stays inert.
		s.startStartupReprotect(ctx)

		// Serve using stdio (standard MCP transport).
		//
		// Issue #1148: stdio has no HTTP middleware, so it used to run with NO
		// auth context and relied on every gate reading nil as admin. Declare
		// the identity explicitly instead — a stdio peer is the local process
		// that launched us, which is as authenticated as the tray socket.
		if err := server.ServeStdio(s.mcpProxy.GetMCPServer(), server.WithStdioContextFunc(stdioAuthContext)); err != nil {
			return fmt.Errorf("MCP server error: %w", err)
		}
	}

	return nil
}

// stdioAuthContext installs the authenticated-admin context for the stdio
// transport. See the ServeStdio call site above (issue #1148).
//
// Round 2 finding 9 asked for the nil-sensitive paths this changes to be
// enumerated rather than assumed. Every consumer of auth.AuthContextFromContext
// reachable from an MCP handler, and what a stdio session now does differently:
//
//	CHANGED, and intended — stdio now behaves exactly like the API-key admin it
//	is, instead of like an absent identity:
//	  - workspace.go principalFromContext: "" → "admin". Session grouping names
//	    the local principal instead of degrading to client+project.
//	  - preflight_glue.go sessionPreflightScope: nil (unrestricted) → a Scope
//	    over the whole server universe. An admin is in scope for every server,
//	    so the same set is allowed; the scope is merely materialised, and can
//	    now surface a storage error that only fires when ListUpstreams itself
//	    fails.
//	  - mcp.go handleListUpstreams: CanRevealSecrets() nil → false, admin →
//	    true. This is the point of the change: `reveal_secret_headers` keeps
//	    working for the local operator on stdio.
//
//	CHANGED shape, identical outcome:
//	  - mcp_code_execution.go: options.AuthContext and ToolAnnotationFunc are
//	    now set. jsruntime's AuthInfo.CanAccessServer / HasPermission both
//	    short-circuit true for type "admin", so nothing is newly denied; only
//	    an annotation lookup is added per dispatch.
//	  - mcp_routing.go direct dispatch: the access and permission checks now
//	    run, and both pass for an admin.
//	  - mcp_describe_check.go: record.UserID / UserEmail are read off the
//	    context and are empty on an admin context, so the record is unchanged.
//
//	UNCHANGED — these gate on agent/user identity, which an admin context is
//	not, or already read nil as admin:
//	  profile_resolver.go, mcp_direct_scope.go, mcp_direct_callability.go,
//	  mcp_describe_direct.go, mcp_visibility.go,
//	  observability_edition_server.go, auth.AuthorizeServerOp and the
//	  `authCtx != nil && !authCtx.IsAdmin()` gates in mcp.go.
//
// Spec 107 T103: the context is also tagged transport.ConnectionSourceStdio.
// Without the tag GetConnectionSource defaults to TCP and the audit line
// would report the stdio operator as caller.kind: api_key.
func stdioAuthContext(ctx context.Context) context.Context {
	ctx = transport.TagConnectionContext(ctx, transport.ConnectionSourceStdio)
	return auth.WithAuthContext(ctx, auth.AdminContext())
}

// discoverAndIndexTools discovers tools from upstream servers and indexes them

// SetShutdownInfo sets the reason and signal for shutdown (Spec 024).
// Call this before Shutdown() to include shutdown context in activity logs.
func (s *Server) SetShutdownInfo(reason, signal string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.shutdownReason = reason
	s.shutdownSignal = signal
}

// Shutdown gracefully shuts down the server
func (s *Server) Shutdown() error {
	s.mu.Lock()
	if s.shutdown {
		s.mu.Unlock()
		s.logger.Info("Server already shutdown, skipping")
		return nil
	}
	s.shutdown = true
	httpServer := s.httpServer
	// The run whose browser-login watcher is joined after the HTTP shutdown,
	// read with httpServer: StartServer resets it under s.mu.
	oauthRun := s.oauthRunGen()
	startTime := s.startTime
	reason := s.shutdownReason
	signal := s.shutdownSignal
	s.mu.Unlock()

	// Spec 024: Emit system_stop event before actual shutdown begins
	if s.runtime != nil && !startTime.IsZero() {
		uptimeSeconds := int64(time.Since(startTime).Seconds())
		if reason == "" {
			reason = "shutdown"
		}
		s.runtime.EmitActivitySystemStop(reason, signal, uptimeSeconds, "")
	}

	if s.eventsCh != nil {
		s.runtime.UnsubscribeEvents(s.eventsCh)
	}
	// Stop the two goroutines NewServer started. Unsubscribing closes the
	// routing listener's channel, which ends its range loop; its own deferred
	// UnsubscribeEvents then finds the channel gone and does nothing. The
	// shutdown flag above makes this run once, so listenersDone is closed once.
	if s.routingEventsCh != nil {
		s.runtime.UnsubscribeEvents(s.routingEventsCh)
	}
	// Join the routing listener so none of its handlers runs after Shutdown
	// returns. Bounded: a handler stuck on upstream work must not hang shutdown.
	if s.routingListenerDone != nil {
		select {
		case <-s.routingListenerDone:
		case <-time.After(10 * time.Second):
			s.logger.Warn("Routing-mode listener did not stop within 10s of shutdown")
		}
	}
	// The same boundary for a decision a finished scan is making.
	decisionsDone := make(chan struct{})
	go func() {
		s.scanDecisionWG.Wait()
		close(decisionsDone)
	}()
	select {
	case <-decisionsDone:
	case <-time.After(10 * time.Second):
		s.logger.Warn("A scan admission decision did not finish within 10s of shutdown")
	}
	if s.listenersDone != nil {
		close(s.listenersDone)
	}
	// Spec 139: resource rebuild requests no longer go through the joined
	// listener, so the rebuild worker gets its own boundary.
	if s.runtime != nil {
		s.runtime.SetResourcesRefresher(nil)
	}
	if s.mcpProxy != nil {
		s.mcpProxy.StopResourceRefreshes(10 * time.Second)
	}

	// MCP-32: flush and shut down the OTLP tracer provider so buffered spans
	// are exported before exit.
	if s.observability != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if err := s.observability.Close(ctx); err != nil {
			s.logger.Warn("Failed to close observability manager", zap.Error(err))
		}
		cancel()
	}

	s.logger.Info("Shutting down MCP proxy server...")

	// Gracefully shutdown HTTP server first to stop accepting new connections
	if httpServer != nil {
		s.logger.Info("Gracefully shutting down HTTP server...")
		ctx, cancel := context.WithTimeout(context.Background(), shutdown.HTTPServer)
		defer cancel()

		if err := httpServer.Shutdown(ctx); err != nil {
			s.logger.Warn("HTTP server forced shutdown due to timeout", zap.Error(err))
			// Force close if graceful shutdown times out
			httpServer.Close()
		} else {
			s.logger.Info("HTTP server shutdown completed gracefully")
		}
	}

	// Spec 132: join the browser-login watcher. Only now: the HTTP shutdown
	// above lets their calls finish and ends their streams like any other.
	s.stopOAuthStreamsOfRun(oauthRun)

	// Issue #2247: the listener has drained; write the refusals the log
	// still holds back.
	if s.remote != nil {
		s.remote.refusals.flushAll()
	}

	// Spec 101 US3 (B17): unsubscribe the activation observer and join any
	// running re-protection sweep BEFORE the runtime closes, so no sweep
	// writes to the store once Close begins.
	s.unwireTPABundleLifecycle()

	// Spec 137: no title rebuild starts once the runtime begins to close.
	if s.mcpProxy != nil {
		s.mcpProxy.titleDivergence.close()
		s.mcpProxy.titleRepublish.close()
	}

	if err := s.runtime.Close(); err != nil {
		s.logger.Error("Failed to close runtime", zap.Error(err))
	}

	// Close MCP proxy server (includes JavaScript runtime pool cleanup)
	if s.mcpProxy != nil {
		if err := s.mcpProxy.Close(); err != nil {
			s.logger.Error("Failed to close MCP proxy server", zap.Error(err))
		}
	}

	s.logger.Info("MCP proxy server shutdown complete")
	return nil
}

// IsRunning returns whether the server is currently running
func (s *Server) IsRunning() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.running
}

// IsReady returns whether the server is fully initialized and ready to serve requests
func (s *Server) IsReady() bool {
	status := s.runtime.CurrentStatus()

	switch status.Phase {
	case runtime.PhaseReady:
		return true
	case runtime.PhaseRunning:
		return true
	case runtime.PhaseError,
		runtime.PhaseStopping,
		runtime.PhaseStopped,
		runtime.PhaseInitializing,
		runtime.PhaseLoading,
		runtime.PhaseStarting:
		return false
	default:
		// Future phases fall back to actual running state.
		return s.IsRunning()
	}
}

// GetListenAddress returns the address the server is listening on
func (s *Server) GetListenAddress() string {
	s.mu.RLock()
	addr := s.listenAddr
	s.mu.RUnlock()
	if addr != "" {
		return addr
	}
	// Don't return config value if it contains :0 (unbound port)
	// This indicates the server hasn't fully started yet
	if cfg := s.runtime.Config(); cfg != nil {
		listen := cfg.Listen
		// Check if the port is 0 (unbound) - don't return it as a fallback
		if listen != "" && !strings.HasSuffix(listen, ":0") {
			return listen
		}
	}
	return ""
}

// SetListenAddress updates the configured listen address and optionally persists it to disk.
func (s *Server) SetListenAddress(addr string, persist bool) error {
	if _, _, err := splitListenAddress(addr); err != nil {
		return err
	}

	if err := s.runtime.UpdateListenAddress(addr); err != nil {
		return err
	}

	if persist {
		if err := s.runtime.SaveConfiguration(); err != nil {
			return fmt.Errorf("failed to save configuration: %w", err)
		}
	}

	s.logger.Info("Listen address updated",
		zap.String("listen", addr),
		zap.Bool("persisted", persist))

	return nil
}

// RecordStartupOutcome stores the Spec 042 last startup outcome in the telemetry
// block through the runtime's config commit (#1592).
func (s *Server) RecordStartupOutcome(outcome string) error {
	return s.runtime.UpdateTelemetry("startup_outcome", func(tc *config.TelemetryConfig) bool {
		if tc.LastStartupOutcome == outcome {
			return false
		}
		tc.LastStartupOutcome = outcome
		return true
	})
}

const defaultPortSuggestionAttempts = 20

// SuggestAlternateListen attempts to find an available listen address near baseAddr.
func (s *Server) SuggestAlternateListen(baseAddr string) (string, error) {
	return findAvailableListenAddress(baseAddr, defaultPortSuggestionAttempts)
}

// upstreamStatsFromSnapshot builds the `upstream_stats` payload from a
// StateView snapshot.
//
// Split out of GetUpstreamStats so the entry shape both #1064 (tool_count
// zeroing) and #1166 (the per-entry `quarantined` bit every consumer recomputes
// the sibling scalar from) depend on is reachable from a test without standing
// up a supervisor. The caller supplies `reveal`; see GetUpstreamStats for why it
// is unconditionally false there.
func upstreamStatsFromSnapshot(snapshot *stateview.ServerStatusSnapshot, reveal bool) map[string]interface{} {
	connectedCount := 0
	connectingCount := 0
	quarantinedCount := 0
	totalTools := 0

	serverStats := make(map[string]interface{}, len(snapshot.Servers))

	for name, status := range snapshot.Servers {
		if status == nil {
			continue
		}

		var connInfo *types.ConnectionInfo
		if meta, ok := status.Metadata["connection_info"]; ok {
			if info, ok := meta.(*types.ConnectionInfo); ok {
				connInfo = info
			}
		}

		state := status.State
		if connInfo != nil {
			state = connInfo.State.String()
		}
		if state == "" {
			if status.Enabled {
				if status.Connected {
					state = "Ready"
				} else {
					state = "Disconnected"
				}
			} else {
				state = "Disabled"
			}
		}

		connecting := strings.EqualFold(state, "connecting")

		// #1064: a quarantined server contributes no available tools.
		// tool_count is therefore ALREADY zeroed here rather than left
		// for a consumer to gate — `quarantined` below says why it is
		// zero, it does not license a second subtraction.
		availableToolCount := status.ToolCount
		if status.Quarantined {
			availableToolCount = 0
		}

		entry := map[string]interface{}{
			"enabled":      status.Enabled,
			"state":        state,
			"connected":    status.Connected,
			"connecting":   connecting,
			"retry_count":  status.RetryCount,
			"should_retry": false,
			"name":         status.Name,
			"tool_count":   availableToolCount,
			// Per-entry quarantine bit. Every consumer that recomputes
			// the sibling `quarantined_servers` scalar from the entries
			// — httpapi.filterUpstreamStatsServers on the scoped-caller
			// path, contracts.ConvertUpstreamStatsToServerStats — reads
			// exactly this key. Neither producer emitted it, so both
			// counted 0 unconditionally and a scoped caller's security
			// surface read falsely clean even when one of its OWN
			// allowed servers was quarantined.
			"quarantined": status.Quarantined,
		}

		if entry["name"] == "" {
			entry["name"] = name
		}

		if status.Config != nil {
			if status.Config.URL != "" {
				entry["url"] = status.Config.URL
			}
			if status.Config.Protocol != "" {
				entry["protocol"] = status.Config.Protocol
			}
		}

		if connInfo != nil {
			entry["retry_count"] = connInfo.RetryCount
			if connInfo.LastError != nil {
				entry["last_error"] = connInfo.LastError.Error()
			}
			if !connInfo.LastRetryTime.IsZero() {
				entry["last_retry_time"] = connInfo.LastRetryTime
			}
			if connInfo.ServerName != "" {
				entry["server_name"] = connInfo.ServerName
			}
			if connInfo.ServerVersion != "" {
				entry["server_version"] = connInfo.ServerVersion
			}
		} else {
			if status.LastError != "" {
				entry["last_error"] = status.LastError
			}
			if status.LastErrorTime != nil {
				entry["last_retry_time"] = *status.LastErrorTime
			}
		}

		if status.Connected {
			connectedCount++
		}
		if connecting {
			connectingCount++
		}
		if status.Quarantined {
			quarantinedCount++
		}
		if config.ServerContributesTools(status.Enabled, status.Quarantined) {
			totalTools += status.ToolCount
		}

		serverStats[name] = entry
	}

	return oauth.RedactUpstreamStats(map[string]interface{}{
		"connected_servers":   connectedCount,
		"connecting_servers":  connectingCount,
		"quarantined_servers": quarantinedCount,
		"total_servers":       len(snapshot.Servers),
		"servers":             serverStats,
		"total_tools":         totalTools,
	}, reveal)
}

// GetUpstreamStats returns statistics about upstream servers
func (s *Server) GetUpstreamStats() map[string]interface{} {
	// Issue #1148, round 8. This is the SECOND implementation of
	// `upstream_stats` and the one that actually runs: round 4 masked
	// upstream.Manager.GetStats, which is only the fallback below, so the
	// StateView path served `url` and `last_error` verbatim on
	// GET /api/v1/status and on every SSE status event. Both implementations
	// now hand their map to the one shared rule at this boundary.
	//
	// Issue #1167: the reveal_secret_headers opt-out is GONE from this
	// producer. GetUpstreamStats takes no ctx and its caller
	// httpapi.handleGetStatus used to discard the *http.Request outright, so
	// there is no caller here to AND the flag with - and with the flag on, a
	// scoped agent token polling /api/v1/status received every server's raw
	// url and last_error. Masking unconditionally is the only shape that
	// cannot fail open. An operator with the flag on loses nothing they
	// cannot read on a gated door: GET /api/v1/servers and GET /api/v1/config
	// still hand an authenticated admin the real values.
	const reveal = false

	if supervisor := s.runtime.Supervisor(); supervisor != nil {
		if view := supervisor.StateView(); view != nil {
			return upstreamStatsFromSnapshot(view.Snapshot(), reveal)
		}
	}

	// The fallback masks its own entries (upstream.Manager.GetStats applies the
	// same oauth.RedactUpstreamStatsEntry rule with the same reveal gate), so
	// this path is already redacted by the time it gets here.
	stats := s.runtime.UpstreamManager().GetStats()

	// Enhance stats with tool counts per server when falling back
	if servers, ok := stats["servers"].(map[string]interface{}); ok {
		quarantined := s.quarantinedServerNames()
		for id, serverInfo := range servers {
			if serverMap, ok := serverInfo.(map[string]interface{}); ok {
				// #1064: getServerToolCount reads the managed client's tool-count
				// cache, which no quarantine path invalidates, so it would hand
				// back the pre-quarantine number. Gate it on the config instead.
				if quarantined[id] {
					serverMap["tool_count"] = 0
					continue
				}
				serverMap["tool_count"] = s.getServerToolCount(id)
			}
		}
	}

	return stats
}

// GetAllServers returns information about all upstream servers for tray UI.
// Phase 6: Uses lock-free StateView for instant responses (<1ms) even during tool indexing.
func (s *Server) GetAllServers() ([]map[string]interface{}, error) {
	s.logger.Debug("GetAllServers called (Phase 6: using StateView)")

	// Phase 6: Use Supervisor's StateView for lock-free, instant reads
	supervisor := s.runtime.Supervisor()
	if supervisor == nil {
		s.logger.Warn("GetAllServers: supervisor not available, falling back to storage")
		return s.getAllServersLegacy()
	}

	stateView := supervisor.StateView()
	if stateView == nil {
		s.logger.Warn("GetAllServers: StateView not available, falling back to storage")
		return s.getAllServersLegacy()
	}

	// Get snapshot - this is lock-free and instant
	snapshot := stateView.Snapshot()
	s.logger.Debug("StateView snapshot retrieved", zap.Int("count", len(snapshot.Servers)))

	// Reuse the runtime projection's health (as handleListUpstreams does,
	// #1525). The input rebuilt below carries no OAuth token status or
	// expiry, so on its own it reports a connected OAuth server with a valid
	// stored token as "Authentication required". The projection reads its own
	// snapshot, so its health is only adopted when its admin state (enabled,
	// quarantined) matches this snapshot's row; otherwise the row keeps the
	// locally calculated health and never mixes two admin states.
	type projectedHealth struct {
		health      *contracts.HealthStatus
		enabled     bool
		quarantined bool
	}
	runtimeHealth := make(map[string]projectedHealth)
	if projected, err := s.runtime.GetAllServers(); err == nil {
		for _, entry := range projected {
			name, _ := entry["name"].(string)
			hs, ok := entry["health"].(*contracts.HealthStatus)
			if !ok || hs == nil {
				continue
			}
			enabled, enabledOK := entry["enabled"].(bool)
			quarantined, quarantinedOK := entry["quarantined"].(bool)
			if !enabledOK || !quarantinedOK {
				continue
			}
			runtimeHealth[name] = projectedHealth{health: hs, enabled: enabled, quarantined: quarantined}
		}
	}

	result := make([]map[string]interface{}, 0, len(snapshot.Servers))
	for _, serverStatus := range snapshot.Servers {
		// Convert StateView ServerStatus to API response format
		connected := serverStatus.Connected
		connecting := serverStatus.State == "connecting"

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

		// Extract created time and config fields from stateview or fall back to storage
		var created time.Time
		var url, command, protocol, workingDir string
		var args []string
		cfg := serverStatus.Config
		if cfg == nil {
			// Stateview Config is nil — fall back to storage for config fields
			if storageManager := s.runtime.StorageManager(); storageManager != nil {
				if stored, err := storageManager.GetUpstreamServer(serverStatus.Name); err == nil && stored != nil {
					cfg = stored
				}
			}
		}
		if cfg != nil {
			created = cfg.Created
			url = cfg.URL
			command = cfg.Command
			args = cfg.Args
			workingDir = cfg.WorkingDir
			protocol = cfg.Protocol
		}

		// Calculate unified health status (Spec 013: Health is single source of truth)
		healthInput := health.HealthCalculatorInput{
			Name:        serverStatus.Name,
			Enabled:     serverStatus.Enabled,
			Quarantined: serverStatus.Quarantined,
			State:       status,
			Connected:   connected,
			LastError:   serverStatus.LastError,
			ToolCount:   serverStatus.ToolCount,
			// Extract missing secret and OAuth config error from last error
			MissingSecret:  health.ExtractMissingSecret(serverStatus.LastError),
			OAuthConfigErr: health.ExtractOAuthConfigError(serverStatus.LastError),
			// Gates the "Edit URL" remedy: a stdio server emits the same address
			// phrases from its own failed network calls but has no URL field to
			// send the user to. Read from the `url` resolved above — NOT from
			// serverStatus.Config, which is nil whenever the stateview has no
			// entry and the config came from the storage fallback. Every
			// CalculateHealth call site must supply this or the surfaces
			// disagree about how to fix the same server.
			HasEndpointURL: url != "",
			// GH #1145: automatic reconnection given up for good. Supplied at
			// every CalculateHealth call site or the surfaces disagree.
			RetryStopped:       serverStatus.RetryStopped,
			RetryStoppedCode:   serverStatus.RetryStoppedCode,
			RetryStoppedReason: serverStatus.RetryStoppedReason,
			RetryCount:         serverStatus.RetryCount,
		}

		// Check if OAuth is required for this server
		if serverStatus.Config != nil && serverStatus.Config.OAuth != nil {
			healthInput.OAuthRequired = true
		}

		// Spec 113-d: rolling tool-call failure rate (same source at all sites).
		if um := s.runtime.UpstreamManager(); um != nil {
			healthInput.CallsInWindow, healthInput.CallFailuresInWindow, healthInput.DominantCallFailureKind =
				um.CallStats(serverStatus.Name)
		}

		healthInput.NetworkFailure, healthInput.NetworkGaveUp, healthInput.NextRetryAt = s.runtime.NetworkRetryState(serverStatus.Name)
		if um := s.runtime.UpstreamManager(); um != nil {
			if w := um.ServiceWait(serverStatus.Name); w != nil {
				healthInput.WaitingForService, healthInput.ServiceWaitDetail, healthInput.ServiceWaitProblem = w.Service, w.Detail, w.Problem
			}
		}
		// T032: Wire refresh state into health calculation (Spec 023).
		// Read through the runtime seam so a stale schedule for a server that
		// no longer uses OAuth is not reported here either (GH #1172).
		if refreshState := s.runtime.HealthRefreshState(serverStatus.Name, cfg); refreshState != nil {
			healthInput.RefreshState = health.RefreshState(refreshState.State)
			healthInput.RefreshRetryCount = refreshState.RetryCount
			healthInput.RefreshLastError = refreshState.LastError
			healthInput.RefreshNextAttempt = refreshState.NextAttempt
		}

		var healthStatus *contracts.HealthStatus
		if ph, ok := runtimeHealth[serverStatus.Name]; ok &&
			ph.enabled == serverStatus.Enabled && ph.quarantined == serverStatus.Quarantined {
			healthStatus = ph.health
		} else {
			// No matching runtime projection for this server: keep the
			// conservative connection-based calculation.
			healthStatus = health.CalculateHealth(healthInput, health.DefaultHealthConfig())
		}

		// #1064: quarantined tools are not available -- see the same guard in
		// Runtime.GetAllServers. GetQuarantinedServers below deliberately keeps
		// the real count: that view exists to tell a reviewer how many tools
		// await approval.
		availableToolCount := serverStatus.ToolCount
		if serverStatus.Quarantined {
			availableToolCount = 0
		}

		serverMap := map[string]interface{}{
			"name":            serverStatus.Name,
			"url":             url,
			"command":         command,
			"args":            args,
			"working_dir":     workingDir,
			"protocol":        protocol,
			"enabled":         serverStatus.Enabled,
			"quarantined":     serverStatus.Quarantined,
			"created":         created,
			"connected":       connected,
			"connecting":      connecting,
			"tool_count":      availableToolCount,
			"last_error":      serverStatus.LastError,
			"status":          status,
			"should_retry":    false, // Managed by Actor internally now
			"retry_count":     serverStatus.RetryCount,
			"last_retry_time": nil,          // Actor tracks this internally
			"health":          healthStatus, // Spec 013: Health is source of truth
		}

		// Spec 086: surface the per-server trust tier on the tray/legacy-REST
		// projection too, so the httpapi fallback path (which runs this map
		// through contracts.ConvertGenericServersToTyped) reads back the same
		// mode as the management-service path. Raw value; omitted when unset.
		if cfg != nil && cfg.TrustMode != "" {
			serverMap["trust_mode"] = cfg.TrustMode
		}
		if cfg != nil && cfg.ToolArgumentErrorMode != "" {
			serverMap["tool_argument_error_mode"] = cfg.ToolArgumentErrorMode
		}

		// GH #1145: automatic reconnection permanently given up. This is the
		// projection the REST API actually serves (internal/server.Server is the
		// httpapi controller), so omitting it here would leave the health text as
		// the only trace of a parked server. Emitted only when set, so the
		// payload shape is unchanged for every other server.
		if serverStatus.RetryStopped {
			serverMap["retry_stopped"] = true
			serverMap["retry_stopped_code"] = serverStatus.RetryStoppedCode
			serverMap["retry_stopped_reason"] = serverStatus.RetryStoppedReason
		}

		// Spec 039: Add security scan summary if available
		if scanSvc := s.securityScannerSvc(); scanSvc != nil {
			scanSummary := scanSvc.GetScanSummary(context.Background(), serverStatus.Name)
			if scanSummary != nil {
				serverMap["security_scan"] = scanSummary
			}
		}

		// Spec 044: include structured diagnostic error + stable error code.
		if serverStatus.Diagnostic != nil {
			d := serverStatus.Diagnostic
			diagMap := map[string]interface{}{
				"code":        string(d.Code),
				"severity":    string(d.Severity),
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

		result = append(result, serverMap)
	}

	s.logger.Debug("GetAllServers completed", zap.Int("server_count", len(result)))
	return result, nil
}

// getAllServersLegacy is the old storage-based implementation, kept as fallback.
// This should rarely be called after Phase 6 integration.
func (s *Server) getAllServersLegacy() ([]map[string]interface{}, error) {
	s.logger.Warn("Using legacy storage-based GetAllServers (slow path)")

	// Check if storage manager is available
	if s.runtime.StorageManager() == nil {
		s.logger.Warn("getAllServersLegacy: storage manager is nil")
		return []map[string]interface{}{}, nil
	}

	servers, err := s.runtime.StorageManager().ListUpstreamServers()
	if err != nil {
		// Handle database closed gracefully
		if strings.Contains(err.Error(), "database not open") || strings.Contains(err.Error(), "closed") {
			s.logger.Debug("Database not available for getAllServersLegacy, returning empty list")
			return []map[string]interface{}{}, nil
		}
		s.logger.Error("ListUpstreamServers failed", zap.Error(err))
		return nil, err
	}

	var result []map[string]interface{}
	for _, server := range servers {
		// Get connection status from upstream manager
		var connected bool
		var connecting bool
		var lastError string
		var toolCount int
		var status string

		if s.runtime.UpstreamManager() != nil {
			if client, exists := s.runtime.UpstreamManager().GetClient(server.Name); exists {
				connectionStatus := client.GetConnectionStatus()
				if c, ok := connectionStatus["connected"].(bool); ok {
					connected = c
				}
				if c, ok := connectionStatus["connecting"].(bool); ok {
					connecting = c
				}
				if e, ok := connectionStatus["last_error"].(string); ok {
					lastError = e
				}
				if st, ok := connectionStatus["state"].(string); ok && st != "" {
					status = st
				}
				if connected {
					toolCount = 0 // Skip slow tool count during indexing
					status = "ready"
				}
			}
		}

		if status == "" {
			if server.Enabled {
				if connecting {
					status = "connecting"
				} else {
					status = "disconnected"
				}
			} else {
				status = "disabled"
			}
		}

		serverMap := map[string]interface{}{
			"name":            server.Name,
			"url":             server.URL,
			"command":         server.Command,
			"protocol":        server.Protocol,
			"enabled":         server.Enabled,
			"quarantined":     server.Quarantined,
			"created":         server.Created,
			"connected":       connected,
			"connecting":      connecting,
			"tool_count":      toolCount,
			"last_error":      lastError,
			"status":          status,
			"should_retry":    false,
			"retry_count":     0,
			"last_retry_time": nil,
		}

		// Spec 086: per-server trust tier in parity with the StateView path.
		if server.TrustMode != "" {
			serverMap["trust_mode"] = server.TrustMode
		}
		if server.ToolArgumentErrorMode != "" {
			serverMap["tool_argument_error_mode"] = server.ToolArgumentErrorMode
		}

		result = append(result, serverMap)
	}

	return result, nil
}

// GetQuarantinedServers returns information about quarantined servers for tray UI
func (s *Server) GetQuarantinedServers() ([]map[string]interface{}, error) {
	s.logger.Debug("GetQuarantinedServers called (Phase 7.1: using StateView)")

	// Phase 7.1: Use StateView for lock-free read
	supervisor := s.runtime.Supervisor()
	if supervisor == nil {
		s.logger.Warn("Supervisor not available, returning empty list")
		return []map[string]interface{}{}, nil
	}

	snapshot := supervisor.StateView().Snapshot()

	result := make([]map[string]interface{}, 0)
	for _, serverStatus := range snapshot.Servers {
		if !serverStatus.Quarantined {
			continue
		}

		// Extract config fields
		var created time.Time
		var url, command, protocol string
		if serverStatus.Config != nil {
			created = serverStatus.Config.Created
			url = serverStatus.Config.URL
			command = serverStatus.Config.Command
			protocol = serverStatus.Config.Protocol
		}

		result = append(result, map[string]interface{}{
			"name":        serverStatus.Name,
			"url":         url,
			"command":     command,
			"protocol":    protocol,
			"enabled":     serverStatus.Enabled,
			"quarantined": true,
			"created":     created,
			"connected":   serverStatus.Connected,
			"tool_count":  serverStatus.ToolCount,
		})

		s.logger.Debug("Added quarantined server to result",
			zap.String("server", serverStatus.Name))
	}

	s.logger.Debug("GetQuarantinedServers completed",
		zap.Int("total_result_count", len(result)))

	return result, nil
}

// UnquarantineServer removes a server from quarantine via tray UI
func (s *Server) UnquarantineServer(serverName string) error {
	return s.QuarantineServer(serverName, false)
}

// AddServer adds a new upstream server to the configuration.
// New servers are quarantined by default for security.
//
// Spec 116: the add is one config commit — the live config, storage and the
// file all hold the server when this returns.
func (s *Server) AddServer(ctx context.Context, serverConfig *config.ServerConfig) error {
	return s.addServer(ctx, serverConfig, nil)
}

// addServer is AddServer that also adds the services the server needs, in the
// same config commit (a recipe add).
func (s *Server) addServer(ctx context.Context, serverConfig *config.ServerConfig, svcs []config.ServiceConfig) error {
	s.logger.Info("Adding upstream server",
		zap.String("name", serverConfig.Name),
		zap.String("protocol", serverConfig.Protocol),
		zap.Bool("enabled", serverConfig.Enabled),
		zap.Bool("quarantined", serverConfig.Quarantined))

	// Set creation timestamp
	serverConfig.Created = time.Now()

	// Create-only: refuses an existing name (runtime config or storage) and
	// commits it atomically. A failed add touches nothing.
	committed, err := s.createServerCommitted(serverConfig, svcs)
	if err != nil {
		return err
	}

	// Notify about upstream server change
	s.OnUpstreamServerChange()

	s.grantNewServerInspectionExemption(serverConfig)

	// Issue #1698: the REST door records the add as the MCP door does, naming
	// the caller the request context carries. The row describes the entry as
	// this commit published it (the admission gate may have quarantined it),
	// with the same redaction as the MCP row: `url` routinely carries a
	// credential in its query string.
	s.runtime.EmitActivityConfigChangeCtx(ctx, "server_added", serverConfig.Name, nil, nil, serverAddedValues(committed))

	s.logger.Info("Server added successfully",
		zap.String("name", serverConfig.Name))

	return nil
}

// grantNewServerInspectionExemption lets a newly admitted quarantined server be
// connected for review. Without it the supervisor's quarantine policy keeps the
// server disconnected (or tears down the connection the add just made), so no
// tool definition is captured and the admission scan churns through restarts.
// Every create door (REST, MCP `upstream_servers add`, registry add) must call
// it after the create commit.
func (s *Server) grantNewServerInspectionExemption(serverConfig *config.ServerConfig) {
	if serverConfig == nil || !serverConfig.Quarantined {
		return
	}
	supervisor := s.runtime.Supervisor()
	if supervisor == nil {
		return
	}
	// 1 hour covers the initial tool review.
	if err := supervisor.RequestInspectionExemption(serverConfig.Name, 1*time.Hour); err != nil {
		s.logger.Warn("Failed to grant inspection exemption for new quarantined server",
			zap.String("server", serverConfig.Name),
			zap.Error(err))
		return
	}
	s.logger.Info("Granted inspection exemption for new quarantined server — tools will be discoverable for review",
		zap.String("server", serverConfig.Name))
}

// applyServerUpdates applies a partial update to existing in place: the
// non-zero/non-nil fields of updates, plus the always-applied Enabled and
// ReconnectOnUse (the REST handler resolves them against the existing server
// first). It is the field logic UpdateServer and PatchServer share.
func applyServerUpdates(existing, updates *config.ServerConfig) {
	if updates.URL != "" {
		existing.URL = updates.URL
	}
	if updates.Command != "" {
		existing.Command = updates.Command
	}
	if updates.Args != nil {
		existing.Args = updates.Args
	}
	if updates.Env != nil {
		existing.Env = updates.Env
	}
	if updates.Headers != nil {
		existing.Headers = updates.Headers
	}
	if updates.WorkingDir != "" {
		existing.WorkingDir = updates.WorkingDir
	}
	if updates.Protocol != "" {
		existing.Protocol = updates.Protocol
	}
	// Enabled and ReconnectOnUse are always applied: the REST handler resolves
	// them against the existing server before calling UpdateServer.
	existing.Enabled = updates.Enabled
	existing.ReconnectOnUse = updates.ReconnectOnUse
	// Quarantine is applied only when the caller stated it (the REST PATCH
	// handler marks the explicit bit when the body carries `quarantined`).
	// Otherwise the live value stands: `updates.Quarantined` can be a stale
	// false copied from a config snapshot, which must never un-quarantine.
	if updates.QuarantineExplicitlySet() {
		existing.Quarantined = updates.Quarantined
		existing.MarkQuarantineExplicitlySet(true)
	}

	// AutoApproveToolChanges is a tri-state *bool (MCP-2940): nil means
	// "leave unchanged" so callers that don't touch it (e.g. config-to-secret)
	// don't reset it. A non-nil pointer (including a pointer to false) is
	// applied. The PATCH handler preserves the existing pointer when the
	// request omits the field, so this nil-guard is the second half of the
	// nil-preserve contract.
	if updates.AutoApproveToolChanges != nil {
		existing.AutoApproveToolChanges = updates.AutoApproveToolChanges
	}

	// ForwardHeaders (Spec 112): nil means "leave unchanged"; a non-nil slice
	// replaces the allowlist and an empty one clears it. The PATCH handler
	// preserves the existing slice when the request omits the field.
	if updates.ForwardHeaders != nil {
		existing.ForwardHeaders = append([]string{}, updates.ForwardHeaders...)
	}
	// DependsOn: same nil-means-unchanged rule.
	if updates.DependsOn != nil {
		existing.DependsOn = append([]string{}, updates.DependsOn...)
	}

	// TrustMode (spec 086) is a plain string: empty means "leave unchanged"; a
	// non-empty value is applied. The PATCH handler preserves the existing value
	// when the request omits the field, so this empty-guard is the second half of
	// the leave-unchanged contract.
	if updates.TrustMode != "" {
		existing.TrustMode = updates.TrustMode
	}
	if updates.ToolArgumentErrorMode != "" {
		existing.ToolArgumentErrorMode = updates.ToolArgumentErrorMode
	}

	// InitTimeout (MCP-3322) is a tri-state *Duration: nil means "leave
	// unchanged"; a non-nil pointer is applied. The PATCH handler preserves the
	// existing pointer when the request omits the field, so this nil-guard is
	// the second half of the nil-preserve contract.
	if updates.InitTimeout != nil {
		existing.InitTimeout = updates.InitTimeout
	}

	// F9 / Spec 093: tri-state pointers the PATCH handler resolves against the
	// existing server; nil means "leave unchanged".
	if updates.ExposePrompts != nil {
		existing.ExposePrompts = updates.ExposePrompts
	}
	if updates.ExposeResources != nil {
		existing.ExposeResources = updates.ExposeResources
	}
	if updates.ExposeSkills != nil {
		existing.ExposeSkills = updates.ExposeSkills
	}
	if updates.ClientFeatures != nil {
		existing.ClientFeatures = append([]string{}, updates.ClientFeatures...)
	}
	if updates.MaxConcurrentRequests != nil {
		existing.MaxConcurrentRequests = updates.MaxConcurrentRequests
	}
	if updates.QueueSize != nil {
		existing.QueueSize = updates.QueueSize
	}
	if updates.QueueTimeout != nil {
		existing.QueueTimeout = updates.QueueTimeout
	}

	// Isolation is PATCH-semantic: nil means "leave unchanged"; a present
	// struct REPLACES the override set wholesale.
	//
	// The old field-by-field non-zero merge here could not express a clear —
	// an empty image or a nil `enabled` was indistinguishable from "not
	// supplied" — which is half of why an inheriting server could never be
	// restored once something wrote an explicit opt-out (GH #1142). The REST
	// handler resolves the patch against the live overrides
	// (IsolationRequest.resolve) and hands over a complete struct, so replacing
	// is both correct and the only way clears can work.
	if updates.Isolation != nil {
		existing.Isolation = config.CopyIsolationConfig(updates.Isolation)
	}

	// OAuth is PATCH-semantic like isolation: nil leaves it unchanged, a
	// present block (resolved and validated by the REST handler) REPLACES it,
	// and a removal mark deletes it.
	if updates.OAuthRemoved() {
		existing.OAuth = nil
	} else if updates.OAuth != nil {
		o := *updates.OAuth
		existing.OAuth = &o
	}
}

// UpdateServer applies partial updates to an existing upstream server
// configuration. Spec 116: one config commit, applied to the LIVE entry read
// inside the commit lock (so config-only fields such as Shared and AuthBroker
// survive, and a server removed concurrently is "not found").
func (s *Server) UpdateServer(ctx context.Context, serverName string, updates *config.ServerConfig) error {
	return s.PatchServer(ctx, serverName, func(*config.ServerConfig) (*config.ServerConfig, error) {
		return updates, nil
	})
}

// PatchServer is UpdateServer whose partial update is resolved inside the
// commit, against a copy of the live entry (Spec 116 FR-006): resolve sees the
// current server and returns the update to apply. The REST PATCH handler
// resolves omitted fields, map merges, isolation and forward-header validation
// this way, so a PATCH parked before the commit cannot revert a newer write.
// An error from resolve aborts the commit with nothing written.
func (s *Server) PatchServer(ctx context.Context, serverName string, resolve func(cur *config.ServerConfig) (*config.ServerConfig, error)) error {
	s.logger.Info("Updating upstream server", zap.String("name", serverName))

	// The entry before this update, for the config_change row (issue #1698):
	// captured inside the commit, compared after it against the PUBLISHED
	// entry, so a quarantine the admission gate applied in the same commit is
	// part of the recorded delta.
	var before, applied *config.ServerConfig
	res, err := s.runtime.Commit("update_server", func(tx *runtime.CommitTx) error {
		return tx.UpdateServer(serverName, func(cur *config.ServerConfig) error {
			updates, err := resolve(config.CopyServerConfig(cur))
			if err != nil {
				return err
			}
			if updates == nil {
				return nil
			}
			before = config.CopyServerConfig(cur)
			applyServerUpdates(cur, updates)
			// Spec 116 review R2.1: the concurrency overrides are validated
			// against the LIVE global defaults before anything is persisted,
			// so the commit can never write an entry the next start refuses.
			if errs := tx.Config().ValidateServerConcurrency(cur); len(errs) > 0 {
				return &config.InvalidServerUpdateError{Server: serverName, Errors: errs}
			}
			applied = config.CopyServerConfig(cur)
			return nil
		})
	})
	if err != nil {
		if errors.Is(err, runtime.ErrServerNotFound) {
			return fmt.Errorf("server '%s' not found", serverName)
		}
		return err
	}

	// Notify about change
	s.OnUpstreamServerChange()

	var changedFields []string
	var previousValues, newValues map[string]interface{}
	if before != nil {
		after := applied
		if res != nil && res.Snapshot != nil {
			if live := res.Snapshot.GetServer(serverName); live != nil {
				after = live
			}
		}
		changedFields, previousValues, newValues = serverConfigDelta(before, after)
	}
	if len(changedFields) > 0 {
		s.runtime.EmitActivityConfigChangeCtx(ctx, "server_updated", serverName, changedFields,
			redactActivityConfigValues(previousValues), redactActivityConfigValues(newValues))
	}

	s.logger.Info("Server updated successfully", zap.String("name", serverName))

	return nil
}

// RemoveServer removes an upstream server from the configuration.
// This stops the server if running and removes it from storage.
//
// Spec 116: the removal is one config commit — the live config, the storage
// row and its whole purge set (PR2: tool and prompt approvals, OAuth state,
// scan results, baseline, history), the file and the search index lose the
// server together, the refresh schedule and other in-memory state are dropped,
// and the manager instance is unregistered before this returns. There is no
// cleanup after the commit for a crash or a concurrent writer to skip.
func (s *Server) RemoveServer(ctx context.Context, serverName string) error {
	s.logger.Info("Removing upstream server", zap.String("name", serverName))

	purged, err := s.removeServerFromConfig(serverName)
	if err != nil {
		if errors.Is(err, runtime.ErrServerNotFound) {
			return fmt.Errorf("server '%s' not found", serverName)
		}
		return fmt.Errorf("failed to remove server from storage: %w", err)
	}

	// Notify about upstream server change
	s.OnUpstreamServerChange()

	// Issue #1698: the REST door records the removal (and what it purged, Spec
	// 116 PR2) as the MCP door does, naming the caller.
	s.runtime.EmitActivityServerRemovedCtx(ctx, serverName, purged.Deleted)

	s.logger.Info("Server removed successfully",
		zap.String("name", serverName),
		zap.Int("purged_records", purged.Total()))

	return nil
}

// RenameServer renames an upstream server, moving its approvals, quarantine
// state, OAuth login and every reference to it (runtime.RenameServer).
func (s *Server) RenameServer(ctx context.Context, from, to string) (*runtime.RenameServerResult, error) {
	res, err := s.runtime.RenameServer(from, to)
	if err != nil {
		return nil, err
	}
	s.OnUpstreamServerChange()
	s.runtime.EmitActivityServerRenamedCtx(ctx, from, to, res.Purged)
	s.logger.Info("Server renamed", zap.String("from", from), zap.String("to", to), zap.Any("moved", res.Moved))
	return res, nil
}

// EnableServer enables/disables a server and ensures all state is synchronized.
// It acts as the entry point for changes originating from the UI or API.
func (s *Server) EnableServer(serverName string, enabled bool) error {
	return s.runtime.EnableServer(serverName, enabled)
}

// RestartServer restarts an upstream server
func (s *Server) RestartServer(serverName string) error {
	return s.runtime.RestartServer(serverName)
}

// RestartServerCtx is RestartServer carrying the request context (issue
// #1698; management.RuntimeOperations).
func (s *Server) RestartServerCtx(ctx context.Context, serverName string) error {
	return s.runtime.RestartServerCtx(ctx, serverName)
}

// DiscoverServerTools triggers manual tool discovery for a specific server.
// This backs the explicit REST operator actions (POST .../discover-tools and
// its .../refresh alias), so it uses the AUTHORITATIVE refresh path (issue
// #873): a server that now reports zero tools has its stale index entries
// removed rather than silently retained.
func (s *Server) DiscoverServerTools(ctx context.Context, serverName string) error {
	s.logger.Info("Manual tool discovery requested", zap.String("server", serverName))
	return s.runtime.RefreshServerTools(ctx, serverName)
}

// ForceReconnectAllServers triggers reconnection attempts for all managed servers.
func (s *Server) ForceReconnectAllServers(reason string) error {
	s.logger.Info("HTTP API requested force reconnect for all upstream servers",
		zap.String("reason", reason))
	return s.runtime.ForceReconnectAllServers(reason)
}

// QuarantineServer quarantines/unquarantines a server
func (s *Server) QuarantineServer(serverName string, quarantined bool) error {
	return s.runtime.QuarantineServer(serverName, quarantined)
}

// QuarantineServerCtx is QuarantineServer naming the caller of ctx on the
// quarantine_change row (issue #1698; the REST door's optional capability).
func (s *Server) QuarantineServerCtx(ctx context.Context, serverName string, quarantined bool) error {
	return s.runtime.QuarantineServerCtx(ctx, serverName, quarantined)
}

// QuarantineServerAtCtx is QuarantineServerAt naming the caller of ctx.
func (s *Server) QuarantineServerAtCtx(ctx context.Context, serverName string, quarantined bool, expectedIncarnation int64) error {
	return s.runtime.QuarantineServerAtCtx(ctx, serverName, quarantined, expectedIncarnation)
}

// EnableServerCtx is EnableServer naming the caller of ctx (issue #1698;
// management.RuntimeOperations).
func (s *Server) EnableServerCtx(ctx context.Context, serverName string, enabled bool) error {
	return s.runtime.EnableServerCtx(ctx, serverName, enabled)
}

// getServerToolCount returns the number of tools for a specific server
// Returns cached tool count only (non-blocking) to avoid stalling SSE/API responses
// quarantinedServerNames returns the set of configured server names currently in
// quarantine. Used to gate cached tool counts on the GetUpstreamStats fallback
// path, where neither the manager stats entry nor getServerToolCount has access
// to the server config. Issue #1064.
func (s *Server) quarantinedServerNames() map[string]bool {
	out := make(map[string]bool)
	cfg := s.runtime.Config()
	if cfg == nil {
		return out
	}
	for _, srv := range cfg.Servers {
		if srv != nil && srv.Quarantined {
			out[srv.Name] = true
		}
	}
	return out
}

func (s *Server) getServerToolCount(serverID string) int {
	client, exists := s.runtime.UpstreamManager().GetClient(serverID)
	if !exists {
		return 0
	}

	// Get the cached tool count directly without any blocking calls
	// This is safe to call from SSE/API handlers as it only reads from cache
	count := client.GetCachedToolCountNonBlocking()

	return count
}

// StartServer starts the server if it's not already running
func (s *Server) StartServer(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.running {
		return fmt.Errorf("server is already running")
	}

	// CRITICAL: Validate data directory security BEFORE starting background goroutine
	// This ensures permission errors are returned synchronously with proper exit codes
	cfg := s.runtime.Config()
	if cfg != nil && cfg.DataDir != "" {
		if err := ValidateDataDirectory(cfg.DataDir, s.logger); err != nil {
			s.logger.Error("Data directory security validation failed",
				zap.Error(err),
				zap.String("fix", fmt.Sprintf("chmod 0700 %s", cfg.DataDir)))
			return &PermissionError{Path: cfg.DataDir, Err: err}
		}
	}

	// Cancel the old context before creating a new one to avoid race conditions
	if s.serverCancel != nil {
		s.serverCancel()
	}

	s.serverCtx, s.serverCancel = context.WithCancel(ctx)
	// Spec 132: a fresh browser-login stream-tracking lifecycle for this run.
	s.resetOAuthStreams()

	// MCP-32: project runtime events onto Prometheus metrics while running.
	if s.observability != nil && s.observability.Metrics() != nil {
		go s.runMetricsBridge(s.serverCtx, s.observability.Metrics())
	}

	runCtx := s.serverCtx
	go func() {
		var serverError error

		defer func() {
			// After StopServer and a new StartServer in the same process this
			// run can finish after the next one has started. The state below
			// then belongs to that newer run: leave it alone.
			s.mu.Lock()
			if s.serverCtx != runCtx {
				s.mu.Unlock()
				return
			}
			s.running = false
			s.listenAddr = ""
			s.mu.Unlock()
			s.runtime.SetRunning(false)

			// Only send "Stopped" status if there was no error
			// If there was an error, the error status should remain.
			// errors.Is: graceful cancellation may arrive wrapped
			// (e.g. "MCP Streamable HTTP server error: context canceled").
			if serverError == nil || errors.Is(serverError, context.Canceled) {
				s.updateStatus(runtime.PhaseStopped, "Server has stopped")
			}
		}()

		s.mu.Lock()
		s.running = true
		s.mu.Unlock()
		s.runtime.SetRunning(true)

		// Notify about server start
		s.updateStatus(runtime.PhaseStarting, "Server is starting...")

		serverError = s.Start(runCtx)
		if serverError != nil && !errors.Is(serverError, context.Canceled) {
			s.logger.Error("Server error during background start", zap.Error(serverError))
			s.updateStatus(runtime.PhaseError, fmt.Sprintf("Server error: %v", serverError))
			// Deliver the fatal error to ServeErr() so the process can
			// exit (e.g. exit code 2 on port conflict) instead of
			// lingering with no listeners. Non-blocking: buffered cap 1
			// tolerates restarts when nobody is draining the channel.
			select {
			case s.serveErrCh <- serverError:
			default:
			}
		}
	}()

	return nil
}

// ServeErr delivers a fatal serve failure: a startup bind error (e.g.
// *PortInUseError) or a serve-loop death after start. Graceful shutdown
// (context cancellation, http.ErrServerClosed) never fires it.
func (s *Server) ServeErr() <-chan error {
	return s.serveErrCh
}

// StopServer stops the server if it's running
func (s *Server) StopServer() error {
	return s.stopServer(nil)
}

// serverRun names one StartServer run by the context it was started with.
type serverRun struct{ ctx context.Context }

// stopServer stops the server. With a non-nil run it stops only that run and
// does nothing when a newer run is current.
func (s *Server) stopServer(run *serverRun) error {
	s.logger.Info("STOPSERVER CALLED - STARTING SHUTDOWN SEQUENCE")
	_ = s.logger.Sync()

	s.mu.Lock()
	// Check if Shutdown() has already been called - prevent duplicate shutdown
	if s.shutdown {
		s.mu.Unlock()
		s.logger.Debug("Server shutdown already in progress via Shutdown(), skipping StopServer")
		return nil
	}
	if run != nil && s.serverCtx != run.ctx {
		s.mu.Unlock()
		s.logger.Debug("Server stop requested for a previous run, a newer run is current")
		return nil
	}
	if !s.running {
		s.mu.Unlock()
		// Return nil instead of error to prevent race condition logs
		s.logger.Debug("Server stop requested but server is not running")
		return nil
	}

	// Capture httpServer reference while holding the lock, and the run being
	// stopped: a StartServer that lands while this stop is still cleaning up
	// installs a new context, which the tail below must not cancel or unmark.
	httpServer := s.httpServer
	stoppingCtx, stoppingCancel := s.serverCtx, s.serverCancel
	// The run whose browser-login watcher is joined after the HTTP shutdown,
	// read with httpServer: StartServer resets it under s.mu.
	oauthRun := s.oauthRunGen()
	s.mu.Unlock()

	// Notify about server stopping
	s.logger.Info("STOPSERVER - Server is running, proceeding with stop")
	_ = s.logger.Sync()

	s.updateStatus(runtime.PhaseStopping, "Server is stopping...")

	// STEP 1: Gracefully shutdown HTTP server FIRST to stop accepting new connections
	// This must happen before we disconnect upstream servers to prevent new requests
	if httpServer != nil {
		s.logger.Info("STOPSERVER - Shutting down HTTP server gracefully")
		_ = s.logger.Sync()

		shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdown.HTTPServer)
		defer cancel()

		if err := httpServer.Shutdown(shutdownCtx); err != nil {
			s.logger.Warn("STOPSERVER - HTTP server forced shutdown due to timeout", zap.Error(err))
			// Force close if graceful shutdown times out
			if closeErr := httpServer.Close(); closeErr != nil {
				s.logger.Error("STOPSERVER - Failed to force close HTTP server", zap.Error(closeErr))
			}
		} else {
			s.logger.Info("STOPSERVER - HTTP server shutdown completed gracefully")
		}
		_ = s.logger.Sync()
	}

	// Spec 132: join the browser-login watcher. Only now: the HTTP shutdown
	// above lets their calls finish and ends their streams like any other.
	s.stopOAuthStreamsOfRun(oauthRun)

	// Issue #2247: the listener has drained; write the refusals the log
	// still holds back.
	if s.remote != nil {
		s.remote.refusals.flushAll()
	}

	// STEP 2: Disconnect upstream servers AFTER HTTP server is shut down
	// This ensures no new requests can come in while we're disconnecting
	// Use a FRESH context (not the cancelled server context) for cleanup
	s.logger.Info("STOPSERVER - Disconnecting upstream servers with parallel cleanup")
	_ = s.logger.Sync()

	// NEW: Create dedicated cleanup context with generous timeout (45 seconds)
	cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cleanupCancel()

	// NEW: Use ShutdownAll for parallel cleanup with proper container verification
	if err := s.runtime.UpstreamManager().ShutdownAll(cleanupCtx); err != nil {
		s.logger.Error("STOPSERVER - Failed to shutdown upstream servers", zap.Error(err))
		_ = s.logger.Sync()
	} else {
		s.logger.Info("STOPSERVER - Successfully shutdown all upstream servers")
		_ = s.logger.Sync()
	}

	// NEW: Verify all containers stopped with retry loop (instead of arbitrary 3s sleep).
	// Gated on Docker isolation actually being in use — otherwise the `docker ps`
	// probe + verifyContainersCleanedUp loop are pure waste (and add ~17s per
	// Stop in test processes). No isolation ⇒ no managed containers ⇒ nothing to verify.
	if s.runtime.UpstreamManager().UsesDockerIsolation() && s.runtime.UpstreamManager().HasDockerContainers() {
		s.logger.Warn("STOPSERVER - Docker containers still running, verifying cleanup...")
		_ = s.logger.Sync()
		s.verifyContainersCleanedUp(cleanupCtx)
	} else {
		s.logger.Info("STOPSERVER - All Docker containers cleaned up successfully")
		_ = s.logger.Sync()
	}

	// STEP 3: Cancel the server context to signal other components
	s.logger.Info("STOPSERVER - Cancelling server context")
	_ = s.logger.Sync()
	if stoppingCancel != nil {
		stoppingCancel()
	}
	s.mu.Lock()
	if s.serverCtx != stoppingCtx {
		// A newer run started while this one was being stopped; its state is
		// not this stop's to clear.
		s.mu.Unlock()
		s.logger.Info("STOPSERVER - A newer run started during the stop, leaving its state alone")
		return nil
	}

	// Set running to false immediately after server is shut down
	s.running = false
	s.listenAddr = ""
	s.mu.Unlock()
	s.runtime.SetRunning(false)

	// Notify about server stopped with explicit status update
	s.updateStatus(runtime.PhaseStopped, "Server has been stopped")

	s.logger.Info("STOPSERVER - All operations completed successfully")
	_ = s.logger.Sync() // Final log flush

	return nil
}

// verifyContainersCleanedUp verifies all Docker containers have stopped and forces cleanup if needed
func (s *Server) verifyContainersCleanedUp(ctx context.Context) {
	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()

	maxAttempts := 15 // 15 seconds total
	for attempt := 0; attempt < maxAttempts; attempt++ {
		select {
		case <-ctx.Done():
			s.logger.Error("STOPSERVER - Cleanup verification timeout", zap.Error(ctx.Err()))
			_ = s.logger.Sync()
			// Force cleanup as last resort
			s.runtime.UpstreamManager().ForceCleanupAllContainers()
			return
		case <-ticker.C:
			if !s.runtime.UpstreamManager().HasDockerContainers() {
				s.logger.Info("STOPSERVER - All containers cleaned up successfully",
					zap.Int("attempts", attempt+1))
				_ = s.logger.Sync()
				return
			}
			s.logger.Debug("STOPSERVER - Waiting for container cleanup...",
				zap.Int("attempt", attempt+1),
				zap.Int("max_attempts", maxAttempts))
		}
	}

	// Timeout reached - force cleanup
	s.logger.Error("STOPSERVER - Some containers failed to stop gracefully - forcing cleanup")
	_ = s.logger.Sync()
	s.runtime.UpstreamManager().ForceCleanupAllContainers()

	// Give force cleanup a moment to complete
	time.Sleep(2 * time.Second)

	if s.runtime.UpstreamManager().HasDockerContainers() {
		s.logger.Error("STOPSERVER - WARNING: Some containers may still be running after force cleanup")
		_ = s.logger.Sync()
	} else {
		s.logger.Info("STOPSERVER - Force cleanup succeeded - all containers removed")
		_ = s.logger.Sync()
	}
}

func resolveDisplayAddress(actual, requested string) string {
	host, port, err := net.SplitHostPort(actual)
	if err != nil {
		return actual
	}

	if host == "" || host == "::" || host == "0.0.0.0" {
		if reqHost, _, reqErr := net.SplitHostPort(requested); reqErr == nil {
			if reqHost != "" && reqHost != "::" && reqHost != "0.0.0.0" {
				host = reqHost
			} else {
				host = "127.0.0.1"
			}
		} else {
			host = "127.0.0.1"
		}
	}

	return net.JoinHostPort(host, port)
}

// withHSTS adds HTTP Strict Transport Security headers
func withHSTS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains; preload")
		next.ServeHTTP(w, r)
	})
}

// profileMiddleware is an http.Handler middleware registered at /mcp/p/.
// It resolves the profile slug from the URL path, looks up the profile in the
// current config snapshot (lock-free, hot-reload safe), builds a ProfileScope,
// injects it into the request context, then delegates to the retrieve_tools-mode
// MCP handler (next). Auth has already run at this point via mcpAuthMiddleware.
//
// Scoped callers (auth.IsScopedCaller — in practice agent tokens: the only
// non-admin identity mcpAuthMiddleware mints on /mcp*; the server edition's
// user contexts are minted on the REST router only) are admitted only through
// a profile the same selectable-profile rule set_profile applies (reach ∩
// token, pin honoured, zero-reach pin refused — Spec 105 FR-004, research
// D1), evaluated for the requested slug alone (profileIndex.selectable) so
// the refusal's cost is independent of the fleet's population. Every other outcome
// — slug missing, profile deleted, configured but not selectable, pin
// mismatch, empty fleet, slug-less /mcp/p — is answered by ONE constructor
// (profileNotSelectable) so status, body and timing class cannot tell them
// apart; the "no profiles configured" branch deliberately runs AFTER this gate.
//
// Administrator-shaped callers (API key, socket, anonymous back-compat) keep
// the pre-105 branches unchanged (SC-005):
//   - No profiles configured at all → 404 {"error":"no profiles configured"}
//   - Slug not found               → 404 {"error":"unknown profile '<slug>'","available":[...]}
func (s *Server) profileMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Over a live runtime the (index, snapshot) pair must match this
		// request's own runtime.Config() read exactly — Acquire, never a
		// separate read-then-match. The cache's unconditional latest pair
		// can sit one publication AHEAD of runtime.Config() for the
		// microseconds between the pre-publish observer warming it and
		// configsvc storing it (round 7/8: admitting against that ahead
		// snapshot let a scoped caller's effective scope split from what
		// resolveActiveProfileIn would independently resolve moments later
		// against the still-published one). Reading runtime.Config() once
		// and matching it afterward has its own window: a request paused
		// between those two steps across two publications misses both
		// prepared pairs and falls back to For, building the whole fleet
		// inline for a scoped caller's refusal (round 11 MUST-FIX). Acquire
		// closes it by re-reading runtime.Config() on every retry instead of
		// freezing one read that may already be stale by the time it is
		// matched. A bare Server with no runtime (tests) has no
		// runtime.Config() to match, so it falls back to whatever the warm
		// path last set.
		var profiles *profileIndex
		if s.runtime != nil {
			profiles = s.profileIndexes.Acquire(s.runtime.Config)
		} else {
			profiles = s.profileIndexes.Current()
			if profiles == nil {
				profiles = s.profileIndexes.For(s.runtimeConfig())
			}
		}
		s.serveProfileURL(w, r, profiles, next)
	})
}

// runtimeConfig returns the runtime's current config snapshot, or nil on a
// Server built without a runtime (bare test servers).
func (s *Server) runtimeConfig() *config.Config {
	if s.runtime == nil {
		return nil
	}
	return s.runtime.Config()
}

// warmProfileIndex builds the profile index for the runtime's current config
// snapshot ahead of any request. The index is fleet-sized to build (one
// insertion per profile, one reach bitset per profile) and constant to use;
// leaving the build to the first /mcp/p/<slug> request after startup or a
// reload made that one request's refusal cost 4 096 insertions over a hidden
// fleet and none over an empty one (codex review, PR D round 3). Called at
// construction — the initial snapshot is stored without running observers —
// and on every config event as belt-and-braces; the structural guarantee is
// the configsvc pre-publish observer wired in NewServer, which indexes every
// later snapshot before it is stored, so no request lands in a
// publication-to-event window (round 5, prior item P), and every request
// takes the index and its snapshot as one pair (round 6).
func (s *Server) warmProfileIndex() {
	if s.runtime == nil {
		return
	}
	s.profileIndexes.warmCurrent(s.runtime.Config())
}

// serveProfileURL is profileMiddleware over ONE (index, snapshot) pair — the
// whole gate after the pair is taken, so it can be exercised against any
// fleet shape without a runtime behind it (the fleet-parity tests build a
// bare Server; a live runtime over thousands of profiles spends the test
// building per-profile indexes in the background). The snapshot it decides
// over is the one the index was built from, profiles.cfg; it never reads
// the live config. Same split as resolveActiveProfile / resolveActiveProfileIn.
func (s *Server) serveProfileURL(w http.ResponseWriter, r *http.Request, profiles *profileIndex, next http.Handler) {
	// Strip the /mcp/p/ prefix to obtain the slug. Computed before profiles
	// is dereferenced: a nil profiles (Acquire's bounded retries exhausted,
	// below) still needs it to log and refuse a scoped caller uniformly.
	slug := strings.TrimPrefix(r.URL.Path, "/mcp/p/")
	slug = strings.TrimPrefix(slug, "/mcp/p") // handle /mcp/p with no trailing slash
	slug = strings.Trim(slug, "/")
	// An active client binding can turn an otherwise unprofiled anonymous
	// caller into a deny-all BindingGuarded resolution. Compute it before the
	// publication-gap branch too, so that branch cannot restore URL probing.
	bindingGuardedAnonymous := anonymousProfileCaller(r.Context()) && s.mcpProxy != nil &&
		s.mcpProxy.ResolveProfileV3(r.Context(), profiles).BindingGuarded

	if profiles == nil {
		// Acquire could not pair this request's own runtime.Config() read
		// with a prepared index within its bounded retry budget — a
		// publication storm outran the loop faster than it could catch up
		// (structurally rare: the pre-publish observer means Acquire matches
		// on its first iteration in the overwhelmingly common case). A
		// scoped caller fails closed here, O(1): the uniform refusal never
		// depends on a slug lookup or the fleet's population, so it stays
		// non-disclosing even without a paired snapshot to evaluate against
		// (Spec 105 PR D review round 11, MUST-FIX). An administrator-shaped
		// caller is not timing-contract-bound (SC-005) and falls back to a
		// fresh build over the live config, matching pre-105 behaviour.
		if auth.IsScopedCaller(r.Context()) || bindingGuardedAnonymous {
			var agentName string
			if ac := auth.AuthContextFromContext(r.Context()); ac != nil {
				agentName = ac.AgentName
			}
			s.logger.Info("profile URL refused for scoped caller",
				zap.String("agent_name", agentName),
				zap.String("profile", slug),
				zap.String("remote_addr", r.RemoteAddr))
			profileNotSelectable(w, slug)
			return
		}
		profiles = s.profileIndexes.For(s.runtimeConfig())
		bindingGuardedAnonymous = anonymousProfileCaller(r.Context()) && s.mcpProxy != nil &&
			s.mcpProxy.ResolveProfileV3(r.Context(), profiles).BindingGuarded
	}
	cfg := profiles.cfg
	if bindingGuardedAnonymous {
		// ResolveProfileV3 represents this anonymous request with a deny-all
		// scope. selectable intentionally treats administrator-shaped callers
		// as selectable, so applying it here would re-open the URL inventory.
		// Refuse before the slug lookup, exactly like every other inaccessible
		// profile outcome.
		s.logger.Info("profile URL refused for scoped caller",
			zap.String("profile", slug),
			zap.String("remote_addr", r.RemoteAddr))
		profileNotSelectable(w, slug)
		return
	}
	confinedAnonymous := anonymousProfileCaller(r.Context()) && cfg != nil && cfg.AnonymousProfile != ""

	// One slug → profile index per snapshot (built before the snapshot was
	// published, see warmProfileIndex): the gate below and the lookup after
	// it resolve the slug directly, so neither the refusal nor the admission
	// walks cfg.Profiles.

	// Spec 105 FR-004: the selectable-profile gate for confined callers. It
	// evaluates the requested profile (and the pin) ONLY — never the
	// selectable list, whose cost is fleet-sized (profileIndex.selectable).
	if auth.IsScopedCaller(r.Context()) || confinedAnonymous {
		if !profiles.selectable(r.Context(), slug) {
			// Silent towards the agent, not towards the operator: the gate
			// answers before the logging handler mounted inside it, so this
			// line is the only trace a token probing the slug space leaves.
			var agentName string
			if ac := auth.AuthContextFromContext(r.Context()); ac != nil {
				agentName = ac.AgentName
			}
			s.logger.Info("profile URL refused for scoped caller",
				zap.String("agent_name", agentName),
				zap.String("profile", slug),
				zap.String("remote_addr", r.RemoteAddr))
			profileNotSelectable(w, slug)
			return
		}
	} else if cfg == nil || len(cfg.Profiles) == 0 {
		// FR-008: no profiles configured (administrator affordance).
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "no profiles configured",
		})
		return
	}

	// Look up profile by slug (lock-free snapshot). A confined caller that
	// passed the gate always resolves here — the predicate only admits
	// configured profiles. The position is kept, not just the *ProfileConfig,
	// so the effective-server computation below can reuse this exact
	// resolution instead of resolving the slug a third time through the
	// lookup-hook seam (round 14 MUST-FIX; TestProfileMiddleware_Gate-
	// TouchesOnlyRequestedSlugAndPin bounds admission to slug-twice-plus-pin).
	candidate := profiles.position(slug)
	found := profiles.profileAt(candidate)

	// FR-009: slug not found — administrator callers only, with the
	// discovery affordance.
	if found == nil {
		available := make([]string, 0, len(cfg.Profiles))
		for _, p := range cfg.Profiles {
			available = append(available, p.Name)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"error":     fmt.Sprintf("unknown profile '%s'", slug),
			"available": available,
		})
		return
	}

	// Build scope from the effective server set (unknown-server warn-skip
	// applied). A scoped caller already passed the reach gate above for
	// exactly this profile: render ITS view through the index's
	// O(len(allowed))-cost EffectiveServersFor rather than
	// config.EffectiveServers, which rebuilds a fleet-sized set on every
	// call — an admitted READ must never cost the hidden server population
	// any more than the refusal above does (Spec 105 PR D review round 14
	// MUST-FIX). Administrators (and absent contexts) keep the unchanged,
	// fleet-proportional EffectiveServers path: SC-005 makes no timing
	// promise for them, and they already pay this cost on every other
	// admin-shaped read.
	var effectiveServers []string
	if auth.IsScopedCaller(r.Context()) {
		var allowed []string
		if ac := auth.AuthContextFromContext(r.Context()); ac != nil {
			allowed = ac.AllowedServers
		}
		effectiveServers = profiles.effectiveServersForCandidate(candidate, allowed)
	} else {
		effectiveServers = found.EffectiveServers(cfg)
	}
	scope := profile.NewProfileScope(found.Name, effectiveServers)
	ctx := profile.WithProfileScope(r.Context(), scope)
	// Pin the request to the exact (index, snapshot) PAIR admission decided
	// with — profiles itself, not merely its cfg — so every downstream
	// profile read on this request, resolveActiveProfile's pin tier and
	// set_profile's own admission alike, decides over that same pair rather
	// than an independent Published()/runtime.Config() read that a reload
	// landing mid-request could have already moved past it (round 8; round 9
	// MUST-FIX 1 extended this to set_profile, which previously ignored the
	// injected context entirely).
	ctx = withProfileRequestIndex(ctx, profiles)
	next.ServeHTTP(w, r.WithContext(ctx))
}

// profileNotSelectable writes the single refusal a scoped caller receives from
// the profile URL whenever the requested slug is not one it may select. The
// body echoes the caller's own slug (not a disclosure) and never carries an
// `available` list or the pin, so a missing, deleted, unreachable or
// pin-mismatched profile — and an empty fleet — are indistinguishable
// (Spec 105 FR-004).
func profileNotSelectable(w http.ResponseWriter, slug string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusNotFound)
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"error": fmt.Sprintf("unknown profile '%s'", slug),
	})
}

// startCustomHTTPServer creates a custom HTTP server that handles MCP endpoints
// It supports both TCP (for browsers) and Unix socket/named pipe (for tray) listeners
// registerHTTPHandlers forwards the REST API, SSE events, health endpoints,
// and the observability /metrics endpoint from the outer http.ServeMux to the
// httpapi chi router (httpAPIServer).
//
// MCP-3135: /metrics is registered on the chi router (httpapi.setupRoutes), but
// the outer mux must explicitly forward it — otherwise GET /metrics returns 404
// even when metrics are enabled. The forward is gated on metrics actually being
// enabled so a disabled deployment keeps /metrics unrouted (404).
func (s *Server) registerHTTPHandlers(mux routeRegistrar, httpAPIServer http.Handler) {
	mux.Handle("/api/", httpAPIServer)
	// /events is a long-lived SSE stream: it must escape http.Server.WriteTimeout
	// (and, being a GET, ReadTimeout) or the connection dies mid-stream (GH #965).
	mux.Handle("/events", s.streamingNoDeadline(httpAPIServer))
	// POST /api/v1/code/exec runs caller-supplied code for up to its own
	// timeout_ms budget (600s), well past both http.Server deadlines: at 120s
	// by default WriteTimeout destroys the response and ReadTimeout cancels the
	// request context mid-execution. Unlike the streaming routes this one is a
	// bounded POST, so it gets a wider deadline rather than none at all.
	mux.Handle(codeExecAPIPath, s.extendedDeadline(codeExecRequestDeadline, httpAPIServer))

	// Mount health endpoints directly on main mux at root level
	healthEndpoints := []string{"/healthz", "/readyz", "/livez", "/ready", "/health"}
	for _, endpoint := range healthEndpoints {
		mux.Handle(endpoint, httpAPIServer)
	}

	s.logger.Info("Registered REST API endpoints", zap.Strings("api_endpoints", []string{"/api/v1/*", "/events"}))
	s.logger.Info("Registered health endpoints", zap.Strings("health_endpoints", healthEndpoints))

	// MCP-32/MCP-3135: forward /metrics to the chi router only when the
	// Prometheus exporter is enabled. Without this the handler registered in
	// httpapi.setupRoutes is unreachable through the outer mux.
	if s.observability != nil && s.observability.Metrics() != nil {
		mux.Handle("/metrics", httpAPIServer)
		s.logger.Info("Registered metrics endpoint", zap.String("endpoint", "/metrics"))
	}
}

const (
	// codeExecAPIPath is the REST code-execution endpoint, the one route whose
	// handler legitimately outlives the process-wide http.Server deadlines.
	codeExecAPIPath = "/api/v1/code/exec"

	// codeExecRequestDeadline is the wall-clock budget that route gets: the
	// longest timeout_ms the code_execution tool accepts (600s) plus slack for
	// reading the request and writing the reply. It matches the router-level
	// budget in internal/httpapi so neither layer is the one that ends a
	// legal execution.
	codeExecRequestDeadline = 630 * time.Second
)

// extendedDeadline widens the per-request read and write deadlines a route
// inherits from http.Server.ReadTimeout/WriteTimeout, for handlers that
// legitimately run longer than the process-wide defaults.
//
// Unlike streamingNoDeadline this sets an absolute deadline instead of
// clearing it: the routes that need it are bounded requests, so they stay
// bounded — including a deployment that disabled the deadlines entirely, where
// this caps the route at d. It must likewise be the OUTERMOST wrapper on a
// route (http.NewResponseController only unwraps ResponseWriters implementing
// Unwrap), and a controller error is logged at Debug and ignored: failing to
// relax a deadline must never fail the request.
func (s *Server) extendedDeadline(d time.Duration, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		deadline := time.Now().Add(d)
		rc := http.NewResponseController(w)
		if err := rc.SetWriteDeadline(deadline); err != nil {
			s.logger.Debug("Could not extend the write deadline for a long-running route",
				zap.String("path", oauth.LogSafeRequestPath(r.URL.Path)),
				zap.Error(err))
		}
		if err := rc.SetReadDeadline(deadline); err != nil {
			s.logger.Debug("Could not extend the read deadline for a long-running route",
				zap.String("path", oauth.LogSafeRequestPath(r.URL.Path)),
				zap.Error(err))
		}
		next.ServeHTTP(w, r)
	})
}

// requestShutdownGrace is how long http.Server.Shutdown lets in-flight requests finish before
// their context is cancelled.
const requestShutdownGrace = shutdown.CallGrace

// cancelRequestsOnShutdown makes srv.Shutdown cancel the requests still open once only event
// streams are left, and after grace at the latest. Event streams never end on their own, so
// Shutdown would wait for them; while a call is running they stay open, since they can carry
// messages for it. This applies on every OS. Tool calls run on the request context, so one still
// running when grace expires is cancelled too (Docker cleanup in runtime.Close is not on this
// context and still runs afterwards).
func cancelRequestsOnShutdown(srv *http.Server, grace time.Duration) {
	ctx, cancel := context.WithCancel(context.Background())
	var (
		mu       sync.Mutex
		calls    int // requests in progress, event streams excluded
		stopping bool
	)
	update := func(delta int, stop bool) {
		mu.Lock()
		defer mu.Unlock()
		calls += delta
		stopping = stopping || stop
		if stopping && calls == 0 {
			cancel()
		}
	}

	next := srv.Handler
	srv.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// MCP POSTs accept text/event-stream too, but they are calls.
		if r.Method != http.MethodGet || !strings.Contains(r.Header.Get("Accept"), "text/event-stream") {
			update(1, false)
			defer update(-1, false)
		}
		next.ServeHTTP(w, r)
	})
	srv.BaseContext = func(net.Listener) context.Context { return ctx }
	srv.RegisterOnShutdown(func() {
		time.AfterFunc(grace, cancel)
		update(0, true)
	})
}

// httpServerTimeouts resolves the Read/Write/Idle deadlines applied to the
// main http.Server (GH #965). Extracted as a pure function so the policy is
// unit-testable without binding a socket. A nil config yields the built-in
// defaults (120s read / 120s write / 180s idle). The write deadline is a
// wall-clock cap on a whole response, so the streaming routes opt out of it
// per-request via streamingNoDeadline rather than the process disabling it
// globally. ReadHeaderTimeout is NOT configurable and stays at 60s: it is the
// deadline that actually defends against slowloris, and nothing legitimate
// needs it relaxed.
func httpServerTimeouts(cfg *config.Config) (read, write, idle time.Duration) {
	if cfg == nil {
		cfg = &config.Config{} // all-nil pointers → the built-in defaults
	}
	return cfg.ResolveHTTPReadTimeout(), cfg.ResolveHTTPWriteTimeout(), cfg.ResolveHTTPIdleTimeout()
}

// streamingNoDeadline clears the per-request write deadline (and, for
// body-less GET/HEAD streams, the read deadline) inherited from
// http.Server.WriteTimeout/ReadTimeout, so long tool calls and long-lived SSE
// streams are never truncated mid-response (GH #965).
//
// Only the streaming routes are wrapped — the MCP endpoints and /events. Every
// other route (REST, Web UI, health, /metrics) keeps the configured write
// deadline, which is what protects a non-loopback deployment from slow readers.
// The read deadline is cleared for GET/HEAD only: those have no request body,
// whereas a POST must keep its read deadline so a slow-body upload stays
// bounded.
//
// This must be the OUTERMOST wrapper on a route: http.NewResponseController
// unwraps only ResponseWriters that implement Unwrap() http.ResponseWriter, so
// running it before any logging/auth wrappers guarantees it reaches the real
// connection. A controller error (e.g. http.ErrNotSupported behind a
// non-cooperating ResponseWriter) is logged at Debug and otherwise ignored:
// failing to relax a deadline must never fail the request.
func (s *Server) streamingNoDeadline(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rc := http.NewResponseController(w)
		if err := rc.SetWriteDeadline(time.Time{}); err != nil {
			s.logger.Debug("Could not clear the write deadline for a streaming route",
				zap.String("path", oauth.LogSafeRequestPath(r.URL.Path)),
				zap.Error(err))
		}
		if r.Method == http.MethodGet || r.Method == http.MethodHead {
			if err := rc.SetReadDeadline(time.Time{}); err != nil {
				s.logger.Debug("Could not clear the read deadline for a streaming route",
					zap.String("path", oauth.LogSafeRequestPath(r.URL.Path)),
					zap.Error(err))
			}
		}
		next.ServeHTTP(w, r)
	})
}

// clientFacingStreamableOptions returns the options every client-facing
// Streamable HTTP transport must be built with. It exists so the set cannot
// drift between the six Streamable HTTP endpoints (/mcp, /mcp/all, /mcp/code,
// /mcp/call, /mcp/p/<slug> and /mcp/s/<server>) — a pin applied to five of six would leave one
// door open on a different protocol era.
//
// SCOPE, precisely: this covers the Streamable HTTP surfaces. mcp-go offers no
// equivalent option for stdio (server/stdio.go exposes only error-logger,
// context-func and worker-pool options), and the protocol era is decided per
// request from params._meta by the shared handler, with the version gate living
// inside the Streamable HTTP transport. The stdio surface is therefore pinned
// separately, by rejectUnservedProtocolOnStdio (mcp.go), which reads the SAME
// set — clientFacingProtocolVersions — so lifting the pin lifts both at once
// (spec 058 T036a). Stdio is not reachable by default anyway, since an empty
// listen address is rewritten to the HTTP default during config validation.
//
// The options are deliberately not configurable:
//
//   - DisableLocalhostProtection: mcp-go's built-in DNS-rebinding protection is
//     replaced by hostValidationMiddleware, which applies the same check but
//     honors the trusted_hosts allowlist for reverse-proxy deployments (#898).
//
//   - StreamableHTTPProtocolVersions, pinned to the legacy set: mcp-go v1.0.0
//     serves MCP 2026-07-28 on the same endpoint, and that era binds no session
//     id. Spec 058 FR-028 keeps the client-facing surface on the legacy versions
//     until the stateless work (spec 058 US3) has landed, because session-keyed
//     behavior — profile selection above all — silently degrades without it.
//     Lifting this pin is a deliberate, separately verified change; it is a
//     function rather than a package variable so it cannot be flipped at
//     runtime or from a test.
//
//   - WithHTTPContextFunc (Spec 112): captures the allowlist-eligible client
//     headers of each POST into the request context so they can be forwarded
//     to upstream tools/call. cfgProvider supplies the live config; nil
//     disables capture. This is the single capture point, which is why it
//     lives in this shared option set.
func clientFacingStreamableOptions(cfgProvider func() *config.Config) []server.StreamableHTTPOption {
	return []server.StreamableHTTPOption{
		server.WithDisableLocalhostProtection(true),
		server.WithStreamableHTTPProtocolVersions(clientFacingProtocolVersions()...),
		server.WithHTTPContextFunc(captureClientHeaders(cfgProvider)),
	}
}

// clientFacingProtocolVersions is the ONE definition of the protocol eras the
// client-facing surfaces serve (Spec 058 FR-028): the legacy set, until the
// stateless work has landed and T041 lifts the pin. Both the Streamable HTTP
// transport option above and the stdio guard (rejectUnservedProtocolOnStdio)
// read it, so the two surfaces cannot disagree about what is served. A
// function, not a variable, for the same reason as its caller: it must not be
// flippable at runtime or from a test.
func clientFacingProtocolVersions() []string {
	return mcp.LegacyProtocolVersions()
}

// liveConfig returns the runtime's current config, tolerating a nil runtime.
func (s *Server) liveConfig() *config.Config {
	if s == nil || s.runtime == nil {
		return nil
	}
	return s.runtime.Config()
}

func (s *Server) startCustomHTTPServer(ctx context.Context, streamableServer *server.StreamableHTTPServer) error {
	cfg := s.runtime.Config()
	if cfg == nil {
		return fmt.Errorf("configuration not available")
	}

	// CRITICAL: Validate data directory security before starting
	if err := ValidateDataDirectory(cfg.DataDir, s.logger); err != nil {
		s.logger.Error("Data directory security validation failed",
			zap.Error(err),
			zap.String("fix", fmt.Sprintf("chmod 0700 %s", cfg.DataDir)))
		return &PermissionError{Path: cfg.DataDir, Err: err}
	}

	// Create listener manager
	listenerManager := NewListenerManager(&ListenerConfig{
		DataDir:      cfg.DataDir,
		TrayEndpoint: cfg.TrayEndpoint, // From config/CLI/env or auto-detect
		TCPAddress:   cfg.Listen,
		Logger:       s.logger,
	})

	// Create TCP listener (for browsers and remote clients)
	tcpListener, err := listenerManager.CreateTCPListener()
	if err != nil {
		return err
	}

	// Create tray listener (Unix socket or named pipe) if enabled
	var trayListener *Listener
	if cfg.EnableSocket {
		trayListener, err = listenerManager.CreateTrayListener()
		if err != nil {
			socketPath := cfg.TrayEndpoint
			if socketPath == "" {
				socketPath = filepath.Join(cfg.DataDir, "mcpproxy.sock")
			}
			s.logger.Warn("Failed to create tray/CLI socket listener; tray and CLI will fall back to TCP (API key required)",
				zap.Error(err),
				zap.String("socket_path", socketPath))
			// Continue without tray listener - tray and CLI fall back to TCP
		}
	} else {
		s.logger.Info("Socket communication disabled by configuration, clients will use TCP")
	}

	// Store listener manager for cleanup
	s.mu.Lock()
	s.listenerManager = listenerManager
	s.mu.Unlock()

	mux := http.NewServeMux()
	// Spec 145 FR-008: every pattern of the main router is registered
	// through this inventory, which the remote route walk enumerates.
	routes := newRouteInventory(mux)

	// Create a logging wrapper for debugging client connections
	loggingHandler := s.mcpLoggingHandler

	// Standard MCP endpoint according to the specification
	// Wrap with auth middleware to inject AuthContext for agent token scope enforcement.
	// hostValidationMiddleware (outermost security wrapper) replaces mcp-go's DNS-rebinding
	// protection — disabled on every StreamableHTTPServer below — adding the
	// trusted_hosts allowlist for reverse-proxy deployments (GH #898).
	//
	// streamingNoDeadline is the OUTERMOST wrapper on every MCP route so a tool
	// call slower than http.Server.WriteTimeout is not truncated (GH #965).
	// Spec 107 T050: tag every MCP-mount request with {ClientIP, Mount: mcp}
	// for the audit line (the mount is fixed here, never by a header).
	tagMeta := httpapi.TagRequestMeta(reqcontext.MountMCP, s.trustedProxiesProvider())
	tagMCP := func(next http.Handler) http.Handler { return tagMeta(s.tagClientAddress(next)) }
	sweepCtx, stopSweep := context.WithCancel(ctx)
	defer stopSweep()
	go s.idleSessions.run(sweepCtx)
	mcpTransport := s.defaultMCPTransport(streamableServer)
	mcpHandler := s.streamingNoDeadline(s.hostValidationMiddleware(tagMCP(s.mcpAuthMiddleware(loggingHandler(clientFacingEraGuard(mcpTransport))))))
	routes.Handle("/mcp", mcpHandler)
	routes.Handle("/mcp/", mcpHandler) // Handle trailing slash

	// Routing mode dedicated endpoints (Spec 031)
	// Each endpoint always serves its specific routing mode regardless of config.
	// /mcp/all → direct mode (all tools with serverName__toolName naming)
	directStreamable := server.NewStreamableHTTPServer(s.mcpProxy.GetMCPServerForMode(config.RoutingModeDirect),
		clientFacingStreamableOptions(s.liveConfig)...)
	directHandler := s.streamingNoDeadline(s.hostValidationMiddleware(tagMCP(s.mcpAuthMiddleware(loggingHandler(clientFacingEraGuard(s.idleSessions.guard(directStreamable, s.withResourceSubscriptions(directStreamable), nil)))))))
	routes.Handle("/mcp/all", directHandler)
	routes.Handle("/mcp/all/", directHandler)

	// /mcp/code → code_execution mode (JS orchestration)
	codeExecStreamable := server.NewStreamableHTTPServer(s.mcpProxy.GetMCPServerForMode(config.RoutingModeCodeExecution),
		clientFacingStreamableOptions(s.liveConfig)...)
	codeExecHandler := s.streamingNoDeadline(s.hostValidationMiddleware(tagMCP(s.mcpAuthMiddleware(loggingHandler(clientFacingEraGuard(s.idleSessions.guard(codeExecStreamable, s.withResourceSubscriptions(codeExecStreamable), nil)))))))
	routes.Handle("/mcp/code", codeExecHandler)
	routes.Handle("/mcp/code/", codeExecHandler)

	// /mcp/call → retrieve_tools mode (focused: retrieve_tools + call_tool_read/write/destructive)
	callToolStreamable := server.NewStreamableHTTPServer(s.mcpProxy.GetMCPServerForMode(config.RoutingModeRetrieveTools),
		clientFacingStreamableOptions(s.liveConfig)...)
	callToolHandler := s.streamingNoDeadline(s.hostValidationMiddleware(tagMCP(s.mcpAuthMiddleware(loggingHandler(clientFacingEraGuard(s.idleSessions.guard(callToolStreamable, s.withResourceSubscriptions(callToolStreamable), nil)))))))
	routes.Handle("/mcp/call", callToolHandler)
	routes.Handle("/mcp/call/", callToolHandler)

	// /mcp/p/<slug> → profile-scoped retrieve_tools mode (Spec 057)
	// Profile resolution is done by profileMiddleware which runs AFTER mcpAuthMiddleware
	// so that agent-token scope can compose downstream with the profile scope.
	profileStreamable := server.NewStreamableHTTPServer(s.mcpProxy.GetMCPServerForMode(config.RoutingModeRetrieveTools),
		clientFacingStreamableOptions(s.liveConfig)...)
	profileHandler := s.streamingNoDeadline(s.hostValidationMiddleware(tagMCP(markOwnSetLevelGuard(s.mcpAuthMiddleware(s.profileMiddleware(setLevelSessionGuard(s.knownMCPSession, loggingHandler(clientFacingEraGuard(s.idleSessions.guard(profileStreamable, s.withResourceSubscriptions(profileStreamable), nil))))))))))
	routes.Handle("/mcp/p/", profileHandler)
	routes.Handle("/mcp/p", profileHandler)

	// /mcp/s/<server> → one upstream's tools under their own names, with the
	// upstream's own instructions (mcp_single_server.go). The same auth,
	// host-validation and streaming wrappers as every other MCP route.
	singleServerHandler := s.streamingNoDeadline(s.hostValidationMiddleware(tagMCP(markOwnSetLevelGuard(s.mcpAuthMiddleware(loggingHandler(http.HandlerFunc(s.serveSingleServer)))))))
	routes.Handle("/mcp/s/", singleServerHandler)

	s.logger.Info("Registered routing mode MCP endpoints",
		zap.String("default_mode", cfg.RoutingMode),
		zap.Strings("endpoints", []string{"/mcp/all", "/mcp/code", "/mcp/call", "/mcp/p/<slug>", "/mcp/s/<server>"}))

	// Legacy endpoints for backward compatibility
	routes.Handle("/v1/tool_code", mcpHandler)
	routes.Handle("/v1/tool-code", mcpHandler) // Alias for python client

	// API v1 endpoints with chi router for REST API and SSE.
	// MCP-32: pass the observability manager so /metrics is served (and HTTP
	// request metrics/tracing middleware applied) when enabled.
	httpAPIServer := httpapi.NewServer(s, s.logger.Sugar(), s.observability)
	// Spec 108-f: the profiles service behind /profiles and /access/explain
	// (both editions: profiles are admin-owned config in either).
	httpAPIServer.SetProfilesService(s.runtime.ProfilesService())
	// Spec 149 slice 3: /api/v1/policy.
	httpAPIServer.SetPolicyService(s.runtime)
	httpAPIServer.SetServicesService(s.runtime.ServicesService())
	// Spec 145 FR-025a: `mcpproxy oauth remote reset`.
	httpAPIServer.SetRemoteOAuthReset(s.ResetRemoteOAuth)
	httpAPIServer.SetRemoteOAuthService(s.runtime.RemoteOAuthService())
	// Spec 145 FR-035: doctor and the status door read the ingress state.
	if s.remote != nil {
		s.runtime.RemoteOAuthService().SetIngressProbe(s.remote.ingressProbe)
	}
	// Spec 108-h: the `profiles` admin MCP tool reads the same admin views the
	// REST routes do (one implementation, FR-037).
	s.mcpProxy.SetAdminViews(httpAPIServer)
	// Wire agent token management (Spec 028)
	if sm := s.runtime.StorageManager(); sm != nil {
		cfg := s.runtime.Config()
		dataDir := ""
		if cfg != nil {
			dataDir = cfg.DataDir
		}
		httpAPIServer.SetTokenStore(sm, dataDir)
	}
	// Spec 115: POST/DELETE /api/v1/tokens and POST /api/v1/clients go
	// through the same credential lifecycle service as the MCP `credentials`
	// tool (one screen, one audit record kind, one live event).
	if cs := s.runtime.CredentialsService(); cs != nil {
		httpAPIServer.SetCredentialsService(cs)
	}
	// Wire the sensitive-data masker so an activity record the detector flagged
	// never serves the credential it flagged (Spec 026). Same config as the
	// detector the activity service scans with, so the two can never disagree
	// about which categories count.
	//
	// Installed unconditionally, including when detection is currently off:
	// records flagged while it was on are still in the log, and turning the
	// feature off must not start serving their credentials in cleartext.
	if cfg := s.runtime.Config(); cfg != nil {
		httpAPIServer.SetSensitiveMasker(security.NewDetector(cfg.SensitiveDataDetection))
	}
	// Wire feedback submitter (Spec 036)
	if ts := s.runtime.TelemetryService(); ts != nil {
		httpAPIServer.SetFeedbackSubmitter(ts)
		// Spec 042: Tier 2 counter registry — surface and REST endpoint
		// middlewares record into this.
		httpAPIServer.SetTelemetryRegistry(ts.Registry())
	}
	// Spec 042: provide live telemetry service to /api/v1/telemetry/payload
	// handler via a closure so `mcpproxy telemetry show-payload` can render
	// the next heartbeat with runtime stats attached.
	httpAPIServer.SetTelemetryPayloadProvider(func() *telemetry.Service {
		return s.runtime.TelemetryService()
	})
	// Wire client connect service
	if cfg := s.runtime.Config(); cfg != nil {
		connectSvc := connect.NewService(cfg.Listen, cfg.APIKey).
			// The effective value (Spec 107 FR-029: forced true under an
			// enabled server_edition regardless of the raw config), never the
			// raw field — otherwise a server-edition deployment with
			// require_mcp_auth: false writes credential-less client configs
			// while /mcp itself still demands one, so every generated client
			// gets a 401 on its first real call (cross-review round 3).
			WithRequireMCPAuth(config.EffectiveRequireMCPAuth(cfg)).
			// Read listen/api_key/require_mcp_auth LIVE so a runtime toggle (the
			// /mcp middleware already honors require_mcp_auth per-request) is
			// reflected in what connect writes, instead of the startup snapshot
			// that would re-leak the API key after auth is turned off (Spec 078).
			WithConfigProvider(func() (string, string, bool) {
				c := s.runtime.Config()
				if c == nil {
					return "", "", false
				}
				return c.Listen, c.APIKey, config.EffectiveRequireMCPAuth(c)
			}).
			// Spec 132: Connect offers the browser-login address only while the
			// switch is on, read live like the rest.
			WithMCPOAuthEnabled(func() bool {
				c := s.runtime.Config()
				return c != nil && c.MCPOAuthEnabled
			}).
			WithTLSEnabled(func() bool {
				c := s.runtime.Config()
				return c != nil && c.TLS != nil && c.TLS.Enabled
			})
		// Spec 108 FR-024: connect never writes the admin API key. Every write
		// embeds a per-client `mcp_cli_` credential minted by the runtime's
		// clients service, which also reconciles interrupted rotations from
		// what each client's config actually holds (FR-021a).
		if clients := s.runtime.ClientsService(); clients != nil {
			connectSvc.WithCredentialMinter(clients.ConnectMinter())
			clients.SetConfigReader(connectSvc)
			httpAPIServer.SetClientsService(clients)
			httpAPIServer.SetOAuthLoginService(s.runtime.OAuthLoginService())
			go func() {
				if err := clients.Reconcile(s.runtime.AppContext()); err != nil {
					s.logger.Warn("client rotation reconcile failed", zap.Error(err))
				}
			}()
		}
		httpAPIServer.SetConnectService(connectSvc)

		// Spec 046: wire the onboarding-funnel provider on the telemetry
		// service so each heartbeat carries connected-client count + IDs
		// (from connect.Service) and wizard engagement + per-step status
		// (from BBolt OnboardingState). nil-safe at every layer.
		if ts := s.runtime.TelemetryService(); ts != nil {
			ts.SetOnboardingProvider(func() *telemetry.OnboardingSnapshot {
				snap := &telemetry.OnboardingSnapshot{
					ConnectedClientCount: connectSvc.GetConnectedCount(),
					ConnectedClientIDs:   connectSvc.GetConnectedIDs(),
				}
				if state, err := s.runtime.GetOnboardingState(); err == nil && state != nil {
					snap.WizardEngaged = state.Engaged
					snap.WizardConnectStep = state.ConnectStepStatus
					snap.WizardServerStep = state.ServerStepStatus
					// Spec 080 (FR-005): shown once the wizard has rendered,
					// independent of engagement.
					snap.WizardShown = state.FirstShownAt != nil
				}
				return snap
			})
		}
	}
	// Wire security scanner service (Spec 039)
	if sm := s.runtime.StorageManager(); sm != nil {
		cfg := s.runtime.Config()
		dataDir := ""
		if cfg != nil {
			dataDir = cfg.DataDir
		}
		secRegistry := scanner.NewRegistry(dataDir, s.logger)
		secDocker := scanner.NewDockerRunner(s.logger)
		secService := scanner.NewService(sm, secRegistry, secDocker, dataDir, s.logger)
		// Spec 077 US3: gate the opt-in deep-scan layer (Docker scanners + source
		// extraction). Off by default — only the deterministic in-process baseline
		// runs. The deprecated top-level scanner_* keys are migrated into
		// security.deep_scan on load, so the effective accessors read the unified
		// surface here (T031). This exact call is re-run on every config.reloaded
		// (reapplyScannerSecurityConfig) so a deep-scan toggle hot-reloads without
		// a restart — startup and reload configure the scanner identically.
		// ApplySecurityConfig is nil-safe (audit FIX 1): a nil Config or a nil
		// Config.Security (DefaultConfig never initializes the security block)
		// still forces the deep-scan layer OFF — no Docker scanners, no
		// published-package-source fetch — so the disabled-path gates apply
		// unconditionally rather than only when a security block exists.
		var secCfg *config.SecurityConfig
		if cfg != nil {
			secCfg = cfg.Security
		}
		secService.ApplySecurityConfig(secCfg)
		// MCP-34.4 / D3 option (b): tell the scanner which isolation mode is
		// active. Under "sandbox"/"none" the host runs no Docker for scanner
		// plugins, so they degrade cleanly (skip + "degraded" scan summary)
		// instead of failing with a misleading "pull the image" message.
		//
		// Two layers: SetIsolationMode is the engine-wide default; the resolver
		// is per-server so a server pinned to isolation.mode:docker still runs
		// Docker scanners under a global sandbox default (and vice versa),
		// matching the per-server isolation resolver and the docs.
		if cfg != nil && cfg.DockerIsolation != nil {
			secService.SetIsolationMode(string(cfg.DockerIsolation.ResolvedMode()))
		}
		secService.SetIsolationModeResolver(func(serverName string) string {
			return scannerIsolationModeFor(s.runtime.Config(), serverName)
		})
		secService.SetInstanceID(core.GetInstanceID())
		secService.SetEmitter(s.runtime)
		secService.SetScanDecisionHook(s.handleScanDecision)
		secService.SetServerInfoProvider(&configServerInfoProvider{
			cfg:        cfg,
			liveConfig: s.runtime.Config, // resolve against the live snapshot (MCP-2123)
			server:     s,
		})
		secService.SetServerUnquarantiner(&serverUnquarantinerAdapter{server: s})
		// Spec 116 PR2: a removal purged the server's scan jobs, reports and
		// baseline in its commit; drop the cached verdict too, so a re-added
		// server never shows the old one's.
		s.runtime.AddServerPurgeObserver(func(names []string) {
			for _, name := range names {
				secService.InvalidateServerState(name)
			}
		})
		secService.SetSecretStore(&keyringSecretStore{resolver: s.runtime.GetSecretResolver()})
		secService.CleanupStaleJobs()
		httpAPIServer.SetSecurityController(secService)
		// Plumb scan summaries through management.ListServers so the SSE
		// servers.changed embed and REST GET /api/v1/servers share a single
		// enrichment site. Without this, mergeServers on the Web UI strips
		// security_scan from every server on every SSE delivery — same bug
		// class as the pre-existing quarantine-stats staleness PR #463
		// already fixes for Quarantine.
		if mgmtSvc := s.runtime.GetManagementService(); mgmtSvc != nil {
			mgmtSvc.SetScanSummaryEnricher(&scanSummaryEnricherAdapter{scanner: secService})
		}
		s.setSecurityScanner(secService)
		// One-shot post-upgrade baseline sweep: scan enabled servers that have
		// never been scanned so their badges stop reading "not scanned" on an
		// install that predates automatic scanning. Backgrounded (never delays
		// startup), serialized through the informational scan path, cancelled
		// with the server context, and gated by a persisted marker so it runs
		// exactly once.
		go s.runBaselineSweep(ctx)
		// Spec 101 FR-019: re-protect approved tools when the active bundle is
		// not the one the last completed sweep covered (construction-time
		// activation, a crash mid-sweep, a binary upgrade). After the scanner
		// is published, because leg (ii) needs it.
		s.startStartupReprotect(ctx)
	}
	// Wire server edition multi-user OAuth (no-op in personal edition)
	wireServerEditionOAuth(s, httpAPIServer)

	// Forward REST API, events, health, and (MCP-32) /metrics onto the outer
	// mux. Extracted so the routing is unit-testable (MCP-3135 regression).
	s.registerHTTPHandlers(routes, httpAPIServer)

	// Debug / profiling endpoints (API-key gated). Block & mutex profiles
	// default to off; we enable them when the route is hit so the running
	// daemon stays zero-overhead until someone actively profiles.
	pprofMux := http.NewServeMux()
	pprofMux.HandleFunc("/debug/pprof/", httppprof.Index)
	pprofMux.HandleFunc("/debug/pprof/cmdline", httppprof.Cmdline)
	pprofMux.HandleFunc("/debug/pprof/profile", httppprof.Profile)
	pprofMux.HandleFunc("/debug/pprof/symbol", httppprof.Symbol)
	pprofMux.HandleFunc("/debug/pprof/trace", httppprof.Trace)
	pprofGated := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cfg := s.runtime.Config()
		if cfg == nil || cfg.APIKey == "" {
			http.Error(w, "api key not configured", http.StatusUnauthorized)
			return
		}
		token := r.Header.Get("X-API-Key")
		if token == "" {
			token = r.URL.Query().Get("apikey")
		}
		if token == "" {
			if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
				token = strings.TrimPrefix(h, "Bearer ")
			}
		}
		if !auth.ConstantTimeEqual(token, cfg.APIKey) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		gruntime.SetBlockProfileRate(100_000_000) // 1 sample / 100 ms blocked
		gruntime.SetMutexProfileFraction(100)     // sample 1% of contention
		pprofMux.ServeHTTP(w, r)
	})
	routes.Handle("/debug/pprof/", pprofGated)
	s.logger.Info("Registered pprof endpoints", zap.String("path", "/debug/pprof/"))

	// Swagger UI (OpenAPI documentation) - mounted directly on main mux for /swagger/* access
	swaggerHandler := httpapi.SetupSwaggerHandler(s.logger.Sugar(), s.trustedProxiesProvider())
	routes.Handle("/swagger/", swaggerHandler)
	s.logger.Info("Registered Swagger UI endpoint", zap.String("swagger_endpoint", "/swagger/*"))

	// Web UI endpoints (serves embedded Vue.js frontend) with selective API key protection.
	// Explicit HTTPS reverse-proxy callbacks reuse OAuth's state/PKCE flow.
	// Providers cannot attach an API key; the callback dispatcher requires a
	// live, single-use state and never initiates a sign-in itself.
	routes.HandleFunc(config.OAuthRemoteCallbackPrefix, oauth.GetGlobalCallbackManager().RemoteCallbackHandler)

	// Spec 080 (FR-006): every serve of the UI entrypoint (index document)
	// increments the persistent web_ui_opened funnel counter — independent of
	// the X-MCPProxy-Client-header surface_requests.webui counting. nil-safe
	// at both layers: no telemetry service or no funnel store → no-op.
	webUIHandler := newWebUIHandler(cfg, s.logger.Sugar(), func() {
		if ts := s.runtime.TelemetryService(); ts != nil {
			ts.RecordWebUIOpen()
		}
	})
	selectiveProtectedWebUIHandler := s.createSelectiveWebUIProtectedHandler(http.StripPrefix("/ui", webUIHandler))
	routes.Handle("/ui/", selectiveProtectedWebUIHandler)
	// Redirect root to web UI
	rootHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			http.Redirect(w, r, "/ui/", http.StatusFound)
			return
		}
		// A Web UI deep link that lost its /ui prefix (audit F33): send it to
		// the SPA rather than to Go's plain-text 404, which reads like the
		// server is broken.
		if target, ok := uiRedirectTarget(r); ok {
			http.Redirect(w, r, target, http.StatusFound)
			return
		}
		http.NotFound(w, r)
	})
	routes.Handle("/", rootHandler)
	// Spec 132: opt-in browser login. Behaves exactly like the handlers above
	// until mcp_oauth_enabled is switched on (or the feature has been used).
	oauthMCPHandler := s.streamingNoDeadline(s.hostValidationMiddleware(tagMCP(s.oauthResourceAuth(loggingHandler(clientFacingEraGuard(mcpTransport))))))
	// Spec 145 PR-2: the remote MCP address has its own transport (its own
	// session table: no local session id is valid remotely) on the
	// retrieve_tools surface, or the direct surface when that is the routing
	// mode (FR-022). Reached only through the choke point's remote router,
	// which authenticated the remote token; Host is the public origin, so
	// the loopback host validation does not apply.
	remoteMode := config.RoutingModeRetrieveTools
	if cfg.RoutingMode == config.RoutingModeDirect {
		remoteMode = config.RoutingModeDirect
	}
	s.remoteMCPServer = s.mcpProxy.GetMCPServerForMode(remoteMode)
	remoteStreamable := server.NewStreamableHTTPServer(s.remoteMCPServer,
		clientFacingStreamableOptions(s.liveConfig)...)
	s.remoteStreamable = remoteStreamable
	s.remoteMCPHandler = s.streamingNoDeadline(tagMCP(s.mcpProxy.titleListingMiddleware(loggingHandler(clientFacingEraGuard(s.idleSessions.guard(remoteStreamable, remoteStreamable, s.remoteRuntimeState().unbindSession))))))
	s.registerOAuthLoginRoutes(routes, mcpHandler, rootHandler, oauthMCPHandler)
	s.logger.Info("Registered Web UI endpoints", zap.Strings("ui_endpoints", []string{"/ui/", "/"}))

	// Determine actual TCP address for logging
	var actualAddr, displayAddr string
	if tcpListener != nil {
		actualAddr = tcpListener.Addr().String()
		displayAddr = resolveDisplayAddress(actualAddr, cfg.Listen)
	}

	// Log active listeners
	activeListeners := []string{}
	if tcpListener != nil {
		activeListeners = append(activeListeners, fmt.Sprintf("TCP: %s", displayAddr))
	}
	if trayListener != nil {
		activeListeners = append(activeListeners, fmt.Sprintf("Tray: %s", trayListener.Address))
	}

	s.logger.Info("Active listeners created",
		zap.Strings("listeners", activeListeners),
		zap.Int("count", len(activeListeners)))

	// Create multiplexing listener that combines TCP and tray listeners
	muxListener := &multiplexListener{
		listeners: []*Listener{},
		logger:    s.logger,
	}
	if tcpListener != nil {
		muxListener.listeners = append(muxListener.listeners, tcpListener)
	}
	if trayListener != nil {
		muxListener.listeners = append(muxListener.listeners, trayListener)
	}

	// GH #965: the request deadlines are configurable. The write deadline keeps
	// its 120s default for ordinary endpoints; the streaming routes (MCP,
	// /events) clear it per-request via streamingNoDeadline so slow tool calls
	// and SSE streams survive without weakening the rest of the surface.
	readTimeout, writeTimeout, idleTimeout := httpServerTimeouts(cfg)

	s.mu.Lock()
	s.localHandler = instanceGuard(newInstanceID(), mux)
	s.routes = routes
	s.httpServer = &http.Server{
		Addr: cfg.Listen,
		// Spec 141 FR-009c: a new instance id for every serving run
		// (process start and each StopServer/StartServer cycle).
		// Spec 145: the remote choke point is the outermost handler on every
		// listener; with remote mode never used it only passes requests on.
		Handler: s.remoteChokePoint(s.localHandler),
		// The choke point answers `OPTIONS *` itself (exactly as net/http
		// does while remote mode is unused; as a remote request otherwise).
		DisableGeneralOptionsHandler: true,
		ReadHeaderTimeout:            60 * time.Second, // Slowloris guard — deliberately not configurable
		ReadTimeout:                  readTimeout,      // Full request read timeout (http_read_timeout)
		WriteTimeout:                 writeTimeout,     // Response write timeout (http_write_timeout; 0 = none; streaming routes opt out)
		IdleTimeout:                  idleTimeout,      // Keep-alive timeout for persistent connections (http_idle_timeout)
		MaxHeaderBytes:               1 << 20,          // 1MB max header size
		// Enable connection state tracking for better debugging
		ConnState: s.logConnectionState,
		// Tag connections with their source (TCP vs Tray)
		ConnContext: taggedConnContext,
	}
	cancelRequestsOnShutdown(s.httpServer, requestShutdownGrace)
	s.running = true
	s.runtime.SetRunning(true)
	s.listenAddr = displayAddr
	s.mu.Unlock()

	// Broadcast running status with resolved listen address so readiness checks succeed immediately.
	s.updateStatus(runtime.PhaseRunning, fmt.Sprintf("Server is running on %s", displayAddr))

	// Spec 024: Emit system_start activity event
	startupDurationMs := time.Since(s.startTime).Milliseconds()
	configPath := ""
	if s.runtime != nil {
		configPath = s.runtime.ConfigPath()
	}
	s.runtime.EmitActivitySystemStart(
		httpapi.GetBuildVersion(),
		displayAddr,
		startupDurationMs,
		configPath,
	)

	// List all registered endpoints for visibility
	allEndpoints := []string{
		"/mcp", "/mcp/", // MCP protocol endpoints (default routing mode)
		"/mcp/all", "/mcp/code", "/mcp/call", // Routing mode endpoints (Spec 031)
		"/v1/tool_code", "/v1/tool-code", // Legacy MCP endpoints
		"/api/v1/*", "/events", // REST API and SSE endpoints
		"/ui/", "/", // Web UI endpoints
		"/healthz", "/readyz", "/livez", "/ready", "/health", // Health endpoints (at root level)
	}

	// Determine protocol for logging
	protocol := "HTTP"
	if cfg.TLS != nil && cfg.TLS.Enabled {
		protocol = "HTTPS"
	}

	s.logger.Info(fmt.Sprintf("Starting MCP %s server with enhanced client stability", protocol),
		zap.String("protocol", protocol),
		zap.String("address", actualAddr),
		zap.String("requested_address", cfg.Listen),
		zap.Strings("endpoints", allEndpoints),
		zap.Duration("read_timeout", readTimeout),
		zap.Duration("write_timeout", writeTimeout),
		zap.Duration("idle_timeout", idleTimeout),
		zap.String("features", "connection_tracking,graceful_shutdown,enhanced_logging,dual_listener"),
	)

	// Setup error channel for server communication
	serverErrCh := make(chan error, 1)

	// Apply TLS configuration if enabled
	if cfg.TLS != nil && cfg.TLS.Enabled {
		// Setup TLS configuration
		certsDir := cfg.TLS.CertsDir
		if certsDir == "" {
			certsDir = filepath.Join(cfg.DataDir, "certs")
		}

		tlsCfg, err := tlslocal.EnsureServerTLSConfig(tlslocal.Options{
			Dir:               certsDir,
			RequireClientCert: cfg.TLS.RequireClientCert,
			ExtraSANs:         cfg.TLS.ExtraSANs,
			CertFile:          cfg.TLS.CertFile,
			KeyFile:           cfg.TLS.KeyFile,
		})
		if err != nil {
			return fmt.Errorf("TLS initialization failed: %w", err)
		}

		// Apply HSTS middleware if enabled
		if cfg.TLS.HSTS {
			// HSTS goes inside the choke point, which stays outermost.
			s.httpServer.Handler = s.remoteChokePoint(withHSTS(s.localHandler))
		}

		// Issue #1623: wrap ONLY the TCP listener. The tray/Unix socket stays
		// plain HTTP so the tray and CLI (which speak cleartext over local IPC)
		// keep working when tls.enabled=true. Serving TLS over the multiplex
		// listener previously broke /ready on the socket with HTTP 400.
		wrapTCPListenerWithTLS(tcpListener, tlsCfg)

		s.logger.Info("Starting HTTPS server with TLS configuration",
			zap.String("certs_dir", certsDir),
			zap.Strings("extra_sans", cfg.TLS.ExtraSANs),
			zap.String("cert_file", cfg.TLS.CertFile),
			zap.Bool("require_client_cert", cfg.TLS.RequireClientCert),
			zap.Bool("hsts", cfg.TLS.HSTS),
			zap.Bool("tray_plain_http", trayListener != nil),
		)

		// Run the HTTPS server in a goroutine to enable graceful shutdown.
		// TCP is already TLS-wrapped; tray remains cleartext — use plain Serve.
		go func() {
			if err := s.httpServer.Serve(muxListener); err != nil && err != http.ErrServerClosed {
				s.logger.Error("HTTPS server error", zap.Error(err))
				s.mu.Lock()
				s.running = false
				s.listenAddr = ""
				s.mu.Unlock()
				s.runtime.SetRunning(false)
				s.updateStatus(runtime.PhaseError, fmt.Sprintf("HTTPS server failed: %v", err))
				serverErrCh <- err
			} else {
				s.logger.Info("HTTPS server stopped gracefully")
				s.mu.Lock()
				s.listenAddr = ""
				s.mu.Unlock()
				serverErrCh <- nil
			}
		}()
	} else {
		s.logger.Info("Starting HTTP server (TLS disabled)")

		// Run the HTTP server in a goroutine to enable graceful shutdown
		go func() {
			if err := s.httpServer.Serve(muxListener); err != nil && err != http.ErrServerClosed {
				s.logger.Error("HTTP server error", zap.Error(err))
				s.mu.Lock()
				s.running = false
				s.listenAddr = ""
				s.mu.Unlock()
				s.runtime.SetRunning(false)
				s.updateStatus(runtime.PhaseError, fmt.Sprintf("HTTP server failed: %v", err))
				serverErrCh <- err
			} else {
				s.logger.Info("HTTP server stopped gracefully")
				s.mu.Lock()
				s.listenAddr = ""
				s.mu.Unlock()
				serverErrCh <- nil
			}
		}()
	}

	// Wait for either context cancellation or server error
	select {
	case <-ctx.Done():
		s.logger.Info("Server context cancelled, shutdown will be handled by StopServer")
		// HTTP server shutdown is now handled synchronously in StopServer()
		// to avoid race conditions during graceful shutdown
		return ctx.Err()
	case err := <-serverErrCh:
		return err
	}
}

// responseWriter wraps http.ResponseWriter to capture the status code
type responseWriter struct {
	http.ResponseWriter
	statusCode    int
	headerWritten bool
}

func (rw *responseWriter) WriteHeader(code int) {
	if !rw.headerWritten {
		rw.statusCode = code
		rw.headerWritten = true
		rw.ResponseWriter.WriteHeader(code)
	}
}

// Flush delegates to the underlying ResponseWriter so that SSE keeps working
// through this wrapper.
//
// Without it, wrapping the writer silently strips http.Flusher, and the MCP
// transport's CanStream() check fails: GET /mcp — the listening stream the
// protocol uses for every SERVER-TO-CLIENT message — is rejected with
// "405 Streaming unsupported". That kills roots, sampling and elicitation over
// HTTP, since the server has no channel on which to ask the client anything.
//
// Found while implementing Spec 082: the roots request went out and timed out
// every time, because the client was never able to receive it.
func (rw *responseWriter) Flush() {
	if f, ok := rw.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Unwrap lets http.ResponseController reach the connection's deadlines, which
// are what ends a write blocked on a client that stopped reading.
func (rw *responseWriter) Unwrap() http.ResponseWriter { return rw.ResponseWriter }

// logConnectionState logs HTTP connection state changes for debugging client issues
func (s *Server) logConnectionState(conn net.Conn, state http.ConnState) {
	// Handle cases where conn or RemoteAddr might be nil
	remoteAddr := "unknown"
	if conn != nil {
		if addr := conn.RemoteAddr(); addr != nil {
			remoteAddr = addr.String()
		}
	}

	switch state {
	case http.StateNew:
		s.logger.Debug("New client connection established",
			zap.String("remote_addr", remoteAddr),
			zap.String("state", "new"))
	// StateActive and StateIdle removed - too noisy with keep-alive connections and SSE streams
	// case http.StateActive:
	// 	s.logger.Debug("Client connection active",
	// 		zap.String("remote_addr", conn.RemoteAddr().String()),
	// 		zap.String("state", "active"))
	// case http.StateIdle:
	// 	s.logger.Debug("Client connection idle",
	// 		zap.String("remote_addr", conn.RemoteAddr().String()),
	// 		zap.String("state", "idle"))
	case http.StateHijacked:
		s.logger.Debug("Client connection hijacked (likely for upgrade)",
			zap.String("remote_addr", remoteAddr),
			zap.String("state", "hijacked"))
	case http.StateClosed:
		s.logger.Debug("Client connection closed",
			zap.String("remote_addr", remoteAddr),
			zap.String("state", "closed"))
	}
}

// SaveConfiguration saves the current configuration to the persistent config file
func (s *Server) SaveConfiguration() error {
	return s.runtime.SaveConfiguration()
}

// ReloadConfiguration reloads the configuration from disk
func (s *Server) ReloadConfiguration() error {
	return s.runtime.ReloadConfiguration()
}

// OnUpstreamServerChange should be called when upstream servers are modified
func (s *Server) OnUpstreamServerChange() {
	s.runtime.HandleUpstreamServerChange(s.serverCtx)
}

// GetConfigPath returns the path to the configuration file for file watching
func (s *Server) GetConfigPath() string {
	if path := s.runtime.ConfigPath(); path != "" {
		return path
	}
	if cfg := s.runtime.Config(); cfg != nil {
		return config.GetConfigPath(cfg.DataDir)
	}
	return ""
}

// GetLogDir returns the log directory path for tray UI
func (s *Server) GetLogDir() string {
	if cfg := s.runtime.Config(); cfg != nil {
		if cfg.Logging != nil && cfg.Logging.LogDir != "" {
			return cfg.Logging.LogDir
		}
		// Return OS-specific default log directory if not configured
		if defaultLogDir, err := logs.GetLogDir(); err == nil {
			return defaultLogDir
		}
		return cfg.DataDir
	}
	if defaultLogDir, err := logs.GetLogDir(); err == nil {
		return defaultLogDir
	}
	return ""
}

// Configuration management methods

// GetConfig returns the current configuration
func (s *Server) GetConfig() (*config.Config, error) {
	return s.runtime.GetConfig()
}

// GetDesiredConfig returns the configuration as persisted on disk — what the
// next start will use. Read-modify-write callers must merge onto this one; see
// Runtime.GetDesiredConfig.
func (s *Server) GetDesiredConfig() (*config.Config, error) {
	return s.runtime.GetDesiredConfig()
}

// ServedRoutingMode returns the routing mode /mcp actually bound at startup.
func (s *Server) ServedRoutingMode() string {
	return s.runtime.ServedRoutingMode()
}

// DefaultInstructions returns the built-in default MCP instructions text,
// independent of any user-configured custom value. It backs the
// /api/v1/status `default_instructions` field so the Web UI can render the
// built-in default as the instructions placeholder without hardcoding the
// text (MCP-2176). This mirrors resolveInstructions("").
func (s *Server) DefaultInstructions() string {
	return defaultInstructions
}

// ValidateConfig validates a configuration
func (s *Server) ValidateConfig(cfg *config.Config) ([]config.ValidationError, error) {
	return s.runtime.ValidateConfig(cfg)
}

// ApplyConfig applies a new configuration. It is the single funnel behind
// PATCH /config, POST /config/apply and PATCH /config/docker-isolation, so the
// FR-008a binding guard lives here: a write that would let a client bound to a
// named profile escape it while require_mcp_auth is off returns
// *runtime.BindingGuardError and writes nothing. File-watcher reloads (hand
// edits) are not refused; the runtime guard in ResolveProfileV3 covers them.
func (s *Server) ApplyConfig(cfg *config.Config, cfgPath string) (*runtime.ConfigApplyResult, error) {
	return s.runtime.GuardedApplyConfig(cfg, cfgPath)
}

// MutateConfig is the config funnel (Spec 108-f F2): the read of the desired
// config, the caller's mutation, the FR-008a guard, an optional token re-pin and
// the write run under one lock, and the write's profile_change records are
// attributed to actor. PATCH /config, POST /config/apply, PATCH
// /config/docker-isolation and every profiles-service mutation go through it.
func (s *Server) MutateConfig(
	ctx context.Context,
	actor runtime.Actor,
	mutate func(desired *config.Config) (runtime.ChangeHint, error),
	tokens runtime.TokenRewrite,
) (*runtime.ConfigApplyResult, *runtime.ConfigDiff, error) {
	return s.runtime.MutateConfig(ctx, actor, mutate, tokens)
}

// GetTokenSavings calculates and returns token savings statistics
func (s *Server) GetTokenSavings() (*contracts.ServerTokenMetrics, error) {
	return s.runtime.CalculateTokenSavings()
}

// ActivityCompleteSince lets the usage door say whether retention removed
// records of the window it counts.
func (s *Server) ActivityCompleteSince() (since time.Time, known bool, err error) {
	if s.runtime == nil {
		return time.Time{}, false, nil
	}
	return s.runtime.ActivityCompleteSince()
}

// DiscoveredToolNames provides the same catalog to REST as to servers.changed.
func (s *Server) DiscoveredToolNames(name string) (map[string]bool, bool) {
	if s.runtime == nil {
		return nil, false
	}
	return s.runtime.DiscoveredToolNames(name)
}

// GetServerTools returns tools for a specific server
func (s *Server) GetServerTools(serverName string) ([]map[string]interface{}, error) {
	return s.serverToolMapsBound(serverName, false, true)
}

// serverToolMaps is GetServerTools with an opt-in "outputSchema" member. Only
// the scanner-facing provider asks for it (RT-06, Sol r1): the TPA scan
// covers output schemas (Spec 076 FR-001), while the REST/CLI tool listings
// keep their existing shape.
func (s *Server) serverToolMaps(serverName string, includeOutputSchema bool) ([]map[string]interface{}, error) {
	return s.serverToolMapsBound(serverName, includeOutputSchema, false)
}

// serverToolMapsBound is serverToolMaps that, with requireCommitted, refuses a
// StateView snapshot reconciled from another incarnation than the committed
// one (the REST listings stamp rows with the committed incarnation and attach
// titles read at it; Spec 116 FR-017, Spec 137 FR-020).
func (s *Server) serverToolMapsBound(serverName string, includeOutputSchema, requireCommitted bool) ([]map[string]interface{}, error) {
	s.logger.Debug("GetServerTools called (Phase 7.1: using StateView)", zap.String("server", serverName))

	// Phase 7.1: Use StateView for lock-free cached tool reads
	supervisor := s.runtime.Supervisor()
	if supervisor == nil {
		return nil, fmt.Errorf("supervisor not available")
	}

	snapshot := supervisor.StateView().Snapshot()
	serverStatus, exists := snapshot.Servers[serverName]
	if !exists {
		return nil, fmt.Errorf("server not found: %s", serverName)
	}

	if !serverStatus.Connected {
		return nil, fmt.Errorf("server %s is not connected", serverName)
	}
	if requireCommitted {
		if committed, ok := s.runtime.ServerIncarnation(serverName); ok && serverStatus.Incarnation != committed {
			return nil, fmt.Errorf("server %s was replaced; its cached tools belong to an earlier incarnation", serverName)
		}
	}

	// Convert cached tools to API response format
	result := make([]map[string]interface{}, len(serverStatus.Tools))
	for i, tool := range serverStatus.Tools {
		toolMap := map[string]interface{}{
			"name":        tool.Name,
			"description": tool.Description,
			"inputSchema": tool.InputSchema,
			"server_name": serverName,
		}
		if includeOutputSchema {
			addScanOutputSchema(toolMap, tool.OutputSchemaJSON)
		}

		// Include annotations if present
		if tool.Annotations != nil {
			// Spec 137 FR-020a: no titles in tool maps (scanner input,
			// REST controller fallback); titles are projected from the
			// approval records by the surfaces that serve them.
			annotations := map[string]interface{}{}
			if tool.Annotations.ReadOnlyHint != nil {
				annotations["readOnlyHint"] = *tool.Annotations.ReadOnlyHint
			}
			if tool.Annotations.DestructiveHint != nil {
				annotations["destructiveHint"] = *tool.Annotations.DestructiveHint
			}
			if tool.Annotations.IdempotentHint != nil {
				annotations["idempotentHint"] = *tool.Annotations.IdempotentHint
			}
			if tool.Annotations.OpenWorldHint != nil {
				annotations["openWorldHint"] = *tool.Annotations.OpenWorldHint
			}
			// The REST fallback keeps a non-nil annotation set when the only
			// member was the (now projected) title, so the tier does not turn
			// from unannotated into unknown; a tool that never had a title or
			// a hint keeps omitting it, and scanner input stays as before.
			if len(annotations) > 0 || (!includeOutputSchema && tool.AnnotationsTitled) {
				toolMap["annotations"] = annotations
			}
		}

		// Spec 137 FR-020: the REST fallback carries the captured extras,
		// scanner input does not.
		if !includeOutputSchema && tool.Listing != nil {
			toolMap["listing"] = tool.Listing
		}

		result[i] = toolMap
	}

	s.logger.Debug("Retrieved server tools from cache",
		zap.String("server", serverName),
		zap.Int("count", len(result)))
	return result, nil
}

// SearchTools searches for tools using the index
func (s *Server) SearchTools(query string, limit int) ([]map[string]interface{}, error) {
	s.logger.Debug("SearchTools called", zap.String("query", query), zap.Int("limit", limit))

	if s.runtime.IndexManager() == nil {
		return nil, fmt.Errorf("index manager not initialized")
	}

	// Search tools in the index
	results, err := s.runtime.IndexManager().SearchTools(query, limit)
	if err != nil {
		s.logger.Error("Failed to search tools", zap.String("query", query), zap.Error(err))
		return nil, err
	}

	s.loadSearchListings(results)
	resultMaps := s.searchResultsToMaps(results)
	s.logger.Debug("Search completed", zap.String("query", query), zap.Int("results", len(resultMaps)))
	return resultMaps, nil
}

// SearchToolsScoped is SearchTools for a scoped caller (Spec 107 T075a): the
// same ranked search, filtered to servers inScope admits BEFORE the top-K
// cut, so a hidden higher-ranking server cannot displace an entitled hit and
// the caller's window is the top-`limit` of what they may see. Quarantine
// withholding is applied inside the predicate too, so a quarantined server's
// hits never occupy a slot either. Unscoped callers keep SearchTools untouched.
func (s *Server) SearchToolsScoped(query string, limit int, inScope func(serverName string) bool) ([]map[string]interface{}, error) {
	s.logger.Debug("SearchToolsScoped called", zap.String("query", query), zap.Int("limit", limit))

	if s.runtime.IndexManager() == nil {
		return nil, fmt.Errorf("index manager not initialized")
	}
	if inScope == nil {
		return []map[string]interface{}{}, nil
	}

	withheld := s.quarantinedServerFilter()
	visible := func(serverName string) bool {
		return !withheld(serverName) && inScope(serverName)
	}
	results, err := s.runtime.IndexManager().SearchToolsScoped(query, limit, visible)
	if err != nil {
		s.logger.Error("Failed to search tools (scoped)", zap.String("query", query), zap.Error(err))
		return nil, err
	}

	s.loadSearchListings(results)
	resultMaps := s.searchResultsToMaps(results)
	if resultMaps == nil {
		resultMaps = []map[string]interface{}{}
	}
	s.logger.Debug("Scoped search completed", zap.String("query", query), zap.Int("results", len(resultMaps)))
	return resultMaps, nil
}

// loadSearchListings loads the stored listing extras of REST search hits
// (Spec 137 FR-020). A failure only leaves them out.
func (s *Server) loadSearchListings(results []*config.SearchResult) {
	tools := make([]*config.ToolMetadata, 0, len(results))
	for _, result := range results {
		tools = append(tools, result.Tool)
	}
	if err := s.runtime.IndexManager().LoadListings(tools); err != nil {
		s.logger.Warn("Failed to load tool listing fields of search results", zap.Error(err))
	}
}

// searchResultsToMaps converts index hits to the /api/v1/index/search map
// shape, applying the server-level quarantine gate (issue #877) and the
// tool-level approval gate (Spec 032).
func (s *Server) searchResultsToMaps(results []*config.SearchResult) []map[string]interface{} {
	// SECURITY (issue #877): the MCP retrieve_tools path never surfaces a
	// quarantined server's tools — their descriptions/schemas are withheld
	// because they are the Tool Poisoning Attack vector quarantine exists to
	// contain. The Bleve index can still hold entries for a server quarantined
	// after it was indexed, so this REST read path must apply the same
	// server-level visibility gate rather than returning raw index hits. Names
	// stay bare (server_name is a separate field) — only which tools appear is
	// filtered, so the /api/v1/index/search response shape is unchanged.
	//
	// The same holds one level down: a tool whose approval is pending or
	// changed is removed from the index only by the next discovery pass, and
	// until then its document is found by any matching word and, with
	// certainty, by its canonical "server:tool" id (index.exactQualifiedTool).
	// The hit is dropped after the ranked cut, like the quarantine gate on the
	// unscoped path, so it costs at most one gate read per returned row.
	withheld := s.quarantinedServerFilter()

	// Convert to map format for API
	var resultMaps []map[string]interface{}
	for _, result := range results {
		if result.Tool != nil {
			serverName := result.Tool.ServerName
			toolName := config.RawToolName(result.Tool)
			if serverName == "" {
				// Fallback: recover the pair from a "server:tool" index name so
				// both gates still apply when ServerName is unset.
				if parts := strings.SplitN(result.Tool.Name, ":", 2); len(parts) == 2 {
					serverName = parts[0]
					toolName = parts[1]
				}
			}
			if withheld(serverName) {
				continue
			}
			if s.mcpProxy != nil && s.mcpProxy.approvalLocked(serverName, toolName) {
				continue
			}
			toolData := map[string]interface{}{
				"name":        result.Tool.Name,
				"description": result.Tool.Description,
				"server_name": result.Tool.ServerName,
			}
			// Spec 109 FR-028/review round 1: without this, contracts'
			// AnnotationTier(nil) always resolved to TierUnannotated for
			// every search hit, regardless of the tool's real annotations,
			// so the same tool's tier badge disagreed between the normal
			// Tools list and the search box.
			if result.Tool.Annotations != nil {
				toolData["annotations"] = result.Tool.Annotations
			}
			// Set only after loadSearchListings; the HTTP layer projects it
			// per caller, like the tool listings' "listing" key.
			if result.Tool.Listing != nil {
				toolData["listing"] = result.Tool.Listing
			}
			// Parse params JSON as input schema if available
			if result.Tool.ParamsJSON != "" {
				var inputSchema map[string]interface{}
				if err := json.Unmarshal([]byte(result.Tool.ParamsJSON), &inputSchema); err == nil {
					toolData["input_schema"] = inputSchema
				}
			}

			// Wrap in search result format with nested tool
			resultMap := map[string]interface{}{
				"tool":  toolData,
				"score": result.Score,
			}
			resultMaps = append(resultMaps, resultMap)
		}
	}
	return resultMaps
}

// quarantinedServerFilter returns a predicate reporting whether a search hit
// must be WITHHELD, memoizing storage lookups for the duration of a single
// search so a result set spanning N servers costs at most N storage reads. It
// reads authoritative server-level quarantine state from storage — the same
// source describeGateReason (the MCP visibility gate) consults — so the REST
// index-search surface and retrieve_tools agree on which servers are withheld
// (issue #877).
//
// It FAILS CLOSED: a hit is withheld unless it can be positively attributed to
// a resolvable, non-quarantined server. An empty server name (a stale/legacy
// index entry that cannot be attributed), a nil storage manager, a storage
// error, or a missing record all withhold the hit rather than risk exposing a
// description the quarantine boundary is meant to hide.
func (s *Server) quarantinedServerFilter() func(serverName string) bool {
	cache := make(map[string]bool)
	storageMgr := s.runtime.StorageManager()
	return func(serverName string) bool {
		if serverName == "" || storageMgr == nil {
			return true
		}
		if withheld, ok := cache[serverName]; ok {
			return withheld
		}
		withheld := true
		if cfg, err := storageMgr.GetUpstreamServer(serverName); err == nil && cfg != nil {
			withheld = cfg.Quarantined
		}
		cache[serverName] = withheld
		return withheld
	}
}

// GetServerLogs returns recent log lines for a specific server
func (s *Server) GetServerLogs(serverName string, tail int) ([]contracts.LogEntry, error) {
	s.logger.Debug("GetServerLogs called", zap.String("server", serverName), zap.Int("tail", tail))

	if s.runtime.UpstreamManager() == nil {
		return nil, fmt.Errorf("upstream manager not initialized")
	}

	// Check if server exists
	_, exists := s.runtime.UpstreamManager().GetClient(serverName)
	if !exists {
		return nil, fmt.Errorf("%w: %s", contracts.ErrServerNotFound, serverName)
	}

	// Read from server-specific log file
	cfg, err := s.runtime.GetConfig()
	if err != nil {
		return nil, fmt.Errorf("failed to get config: %w", err)
	}

	logDir := cfg.Logging.LogDir
	if logDir == "" {
		logDir, err = logs.GetLogDir()
		if err != nil {
			return nil, fmt.Errorf("failed to determine log directory: %w", err)
		}
	}

	logFile := filepath.Join(logDir, logs.ServerLogFilename(serverName))

	// Defense-in-depth: logs.ServerLogFilename already sanitizes the (user-controlled)
	// server name to a single path element, but verify the resolved path stays inside
	// logDir so a crafted name can never escape the log directory (path-injection barrier).
	if !strings.HasPrefix(filepath.Clean(logFile), filepath.Clean(logDir)+string(os.PathSeparator)) {
		return nil, fmt.Errorf("invalid server name: %s", serverName)
	}

	// UX audit F12: an absent per-server log file means "nothing logged yet",
	// NOT "the server never ran". The file is created lazily by lumberjack and
	// is level-gated (internal/logs/logger.go), so a healthy, connected server
	// that logged nothing at or above the configured level has no file at all —
	// on any transport. Reporting that as an error made the Logs tab claim the
	// server may not have run seconds after a verified successful tool call
	// through it. Return an empty (non-nil, so it marshals as []) result and let
	// the caller render its normal "no entries" state. Every genuinely broken
	// case — unknown server, path escape, unreadable file — still errors.
	if _, err := os.Stat(logFile); os.IsNotExist(err) {
		s.logger.Debug("No per-server log file yet", zap.String("server", serverName), zap.String("file", logFile))
		return []contracts.LogEntry{}, nil
	}

	// Read last N lines from file
	file, err := os.Open(logFile)
	if err != nil {
		return nil, fmt.Errorf("failed to open log file: %w", err)
	}
	defer file.Close()

	// Use a simple tail implementation - read lines into buffer
	var lines []string
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		lines = append(lines, scanner.Text())
	}

	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("failed to read log file: %w", err)
	}

	// Get last N lines
	start := 0
	if len(lines) > tail {
		start = len(lines) - tail
	}
	lines = lines[start:]

	// Parse lines into LogEntry structs
	var logEntries []contracts.LogEntry
	for _, line := range lines {
		// Parse structured log format: timestamp [level] message
		// Example: "2025-01-20 15:04:05 [INFO] Server started"
		entry := parseLogLine(line, serverName)
		logEntries = append(logEntries, entry)
	}

	s.logger.Debug("Retrieved server logs", zap.String("server", serverName), zap.Int("lines", len(logEntries)))
	return logEntries, nil
}

// parseLogLine parses a log line into a LogEntry.
//
// Issue #1148, round 4 finding 4: this is the REST twin of `tail_log`. The
// per-server log file is written by mcpproxy AND by the child process, and both
// put credentials in it — the connection logger records the upstream URL with
// its `?token=…`, and an MCP server is free to print its own API key.
// `GET /api/v1/servers/{id}/logs` served those lines verbatim while the MCP
// door scrubbed them. Scrubbing HERE, where a raw line becomes a LogEntry,
// covers every reader of GetServerLogs rather than one handler.
func parseLogLine(line string, serverName string) contracts.LogEntry {
	// Try to parse structured format: "2025-01-20 15:04:05 [LEVEL] message"
	parts := strings.SplitN(line, " ", 3)

	entry := contracts.LogEntry{
		Timestamp: time.Now(), // Default to now
		Level:     "INFO",
		Message:   line, // Full line as fallback
		Server:    serverName,
	}

	// Try to parse timestamp and level
	if len(parts) >= 3 {
		// Try to parse timestamp (first two parts)
		timestampStr := parts[0] + " " + parts[1]
		if ts, err := time.Parse("2006-01-02 15:04:05", timestampStr); err == nil {
			entry.Timestamp = ts

			// Parse level and message
			rest := parts[2]
			if strings.HasPrefix(rest, "[") {
				endIdx := strings.Index(rest, "]")
				if endIdx > 0 {
					entry.Level = rest[1:endIdx]
					if endIdx+2 < len(rest) {
						entry.Message = rest[endIdx+2:]
					}
				}
			}
		}
	}

	entry.Message = scrubUpstreamText(entry.Message)
	return entry
}

// GetSecretResolver returns the secret resolver instance
func (s *Server) GetSecretResolver() *secret.Resolver {
	return s.runtime.GetSecretResolver()
}

// NotifySecretsChanged notifies the runtime that secrets have changed
func (s *Server) NotifySecretsChanged(ctx context.Context, operation, secretName string) error {
	return s.runtime.NotifySecretsChanged(ctx, operation, secretName)
}

// EmitActiveProfileChanged broadcasts an active_profile.changed event so UI
// surfaces (Web UI, tray) reflect a default-profile switch made by another
// client (Profiles v2 T2/T5). The REST handler invokes this via an optional
// capability assertion, so adding it here does not widen the httpapi
// ServerController interface.
func (s *Server) EmitActiveProfileChanged(profile string) {
	s.runtime.EmitActiveProfileChanged(profile)
}

// GetCurrentConfig returns the current configuration
func (s *Server) GetCurrentConfig() *config.Config {
	if s.runtime == nil {
		return nil
	}
	return s.runtime.GetCurrentConfig()
}

// GetToolCalls retrieves tool call history with pagination. scope restricts the
// result to a set of server names (nil = unrestricted).
func (s *Server) GetToolCalls(limit, offset int, scope storage.ToolCallScope) ([]*contracts.ToolCallRecord, int, error) {
	return s.runtime.GetToolCalls(limit, offset, scope)
}

// GetToolCallByID retrieves a single tool call by ID
func (s *Server) GetToolCallByID(id string) (*contracts.ToolCallRecord, error) {
	return s.runtime.GetToolCallByID(id)
}

// GetServerToolCalls retrieves tool call history for a specific server
func (s *Server) GetServerToolCalls(serverName string, limit int) ([]*contracts.ToolCallRecord, error) {
	return s.runtime.GetServerToolCalls(serverName, limit)
}

// replayBlockReasonTokenPermission labels a replay refused for the agent
// token's permission tier; httpapi maps *profile.ToolBlockedError to 403.
const replayBlockReasonTokenPermission profile.BlockReason = "token_permission"

// replayBlockReasonToolNotCallable labels a replay refused by the shared
// per-tool gate or the live identity check (tool disabled / not certified).
const replayBlockReasonToolNotCallable profile.BlockReason = "tool_not_callable"

// ReplayToolCall replays a tool call with modified arguments. ctx is the
// caller's request context: it governs the concurrency-limiter queue wait as
// well as the upstream call (spec 093 FR-005).
//
// Spec 107 FR-012 (round-2 cross-review finding, PR-D): replay reaches a
// (server, tool) pair like every other upstream dispatch path, so it MUST
// produce exactly one `authz` line and, unless shed by the limiter, one
// `tool_call` line — this endpoint previously wrote neither, because
// runtime.ReplayToolCall calls the managed client directly and has no
// access to the server's audit sink. The lookup here is best-effort and
// duplicates runtime.ReplayToolCall's own (a second, cheap read of the same
// stored record): if it fails, the call is delegated unaudited exactly as
// before — runtime.ReplayToolCall's own not-found error is authoritative,
// and no `(server, tool)` pair was ever resolved to audit.
func (s *Server) ReplayToolCall(ctx context.Context, id string, arguments map[string]interface{}) (*contracts.ToolCallRecord, error) {
	original, lookupErr := s.runtime.GetToolCallByID(id)
	// Fail closed for every caller: without the record or the proxy there is no
	// gate to answer to, and the ungated runtime delegate is never reachable
	// from here (an administrator included).
	if lookupErr != nil {
		return nil, lookupErr
	}
	if original == nil {
		return nil, fmt.Errorf("tool call not found: %s", id)
	}
	if s.mcpProxy == nil {
		return nil, &profile.ToolBlockedError{
			Reason:  replayBlockReasonToolNotCallable,
			Message: "Tool call replay is unavailable: the MCP proxy is not initialized",
		}
	}

	callArgs := arguments
	if callArgs == nil {
		callArgs = original.Arguments
	}
	// Install the attempt before the profile gate so an authorization refusal
	// is recorded with the same audit context as every other dispatch path.
	var operation string
	if original.Annotations != nil {
		operation = tierForAnnotations(toConfigToolAnnotations(original.Annotations), true)
	}
	requestID := mintCorrelationID(original.ServerName, original.ToolName)
	ctx = s.mcpProxy.installAuditAttempt(ctx, auditAttemptSpec{
		RequestID: requestID,
		Server:    original.ServerName,
		Tool:      original.ToolName,
		Operation: operation,
		Surface:   auditSurfaceREST,
		Args:      callArgs,
	})

	// Spec 108 FR-015: replay is a dispatch path, so evaluate its recorded
	// server/tool against the same request-scoped profile resolution before
	// audit authorization or upstream I/O. Profile server scope is concealed
	// as not-found; tool policy denials retain the shared refusal text.
	profileIndex := s.mcpProxy.profileIndexCurrent(ctx)
	ctx, profileResolution := s.mcpProxy.resolveForDispatch(ctx, profileIndex)
	if profileResolution.Scope != nil && !profileResolution.Scope.Allows(original.ServerName) {
		s.mcpProxy.emitActivityPolicyDecision(ctx, original.ServerName, original.ToolName,
			sessionIDFromContext(ctx), requestID, "blocked", profile.ErrToolOutsideProfile.Error(), telemetry.BlockReasonProfileScope)
		return nil, profile.ErrToolOutsideProfile
	}
	// Agent token server access first, so a scoped caller learns nothing about
	// a server outside its scope from the shape of any later refusal (the
	// order handleCallToolVariant keeps: effective server scope, then the
	// identity gate).
	replayAuth := auth.AuthContextFromContext(ctx)
	authCtx := auth.ScopedView(replayAuth, (replayAuth == nil || replayAuth.Anonymous) && profileResolution.anonymousConfinementActive())
	scopedCaller := auth.IsNonAdmin(authCtx)
	if scopedCaller && !authCtx.CanAccessServer(original.ServerName) {
		s.mcpProxy.emitActivityPolicyDecision(ctx, original.ServerName, original.ToolName,
			sessionIDFromContext(ctx), requestID, "blocked", profile.ErrToolOutsideProfile.Error(), telemetry.BlockReasonTokenPermission)
		return nil, profile.ErrToolOutsideProfile
	}

	// Replay is a dispatch path, so it answers to the SAME shared per-tool gate
	// as every other one (evaluateExactToolGate: server quarantine / disabled,
	// tool-level quarantine, enabled_tools / disabled_tools, review-dirty) and
	// takes the tool's identity, annotations and tier from it, never from a
	// separate read. The stored record only names WHICH tool to replay.
	gate := s.mcpProxy.evaluateExactToolGate(original.ServerName, original.ToolName)
	identity := gate.identity
	annotations, annotationsFound := identity.Annotations, identity.Found
	if annotationsFound {
		auditSetOperation(ctx, tierForAnnotations(annotations, annotationsFound))
	}
	if identity.Unresolved() {
		message := unresolvedToolIdentityMessage(original.ServerName, original.ToolName, identity.DiscoveryDone)
		return nil, s.mcpProxy.refuseReplay(ctx, original, requestID, replayBlockReasonToolNotCallable, message, telemetry.BlockReasonToolNotCallable)
	}

	// Spec 149 FR-010: the policy document decides on the arguments the
	// replay dispatches (callArgs is what the runtime receives below).
	callDecision := s.mcpProxy.decideCallPolicy(ctx, callPolicyRequest{
		Door: storage.PolicyDoorRESTReplay, Resolution: profileResolution, Index: profileIndex,
		Server: original.ServerName, Tool: original.ToolName, Annotations: annotations, AnnotationsFound: annotationsFound,
		Args: callArgs, SessionID: sessionIDFromContext(ctx), RequestID: requestID,
	})
	if callDecision.Refused {
		return nil, callDecision.blockedError()
	}
	defer callDecision.Release()
	ctx = withCallPolicyResult(ctx, callDecision) // Spec 149 FR-021b: a shed replay's row names what admitted it

	// Agent token authorization: replay dispatches a real call, so a scoped
	// credential needs the TARGET tool's permission tier (fail closed to
	// destructive when unknown), exactly as handleCallToolVariant enforces.
	// Exact-match, not hierarchical.
	if scopedCaller {
		if perm := tierForAnnotations(annotations, annotationsFound); perm != "" && !authCtx.HasPermission(perm) {
			message := tokenTierRefusalText(perm, original.ServerName, original.ToolName)
			return nil, s.mcpProxy.refuseReplay(ctx, original, requestID, replayBlockReasonTokenPermission, message, telemetry.BlockReasonTokenPermission)
		}
	}

	// The shared policy gates, in handleCallToolVariant's order of answer.
	if refusal := s.mcpProxy.replayGateRefusal(ctx, gate, requestID); refusal != nil {
		return nil, refusal
	}
	if s.mcpProxy.replayAfterGate != nil {
		s.mcpProxy.replayAfterGate()
	}

	// Live identity. Replay is an operator convenience, not a hot path, so it
	// is stricter than handleCallToolVariant: it dispatches only onto a
	// CERTIFIED connection generation, and only the SAME generation every
	// verdict above (quarantine, profile policy, token tier, audit operation)
	// was computed from. A missing or disconnected client, a gate identity
	// that was not certified, or a live generation that differs from the
	// gate's is refused with zero upstream calls; the caller retries and the
	// next replay evaluates everything against the new generation. The
	// dispatch is pinned to that generation, so a reconnect between this
	// check and the transport is refused by the managed client.
	client, exists := s.mcpProxy.upstreamManager.GetClient(original.ServerName)
	if !exists || !client.IsConnected() {
		message := fmt.Sprintf("Server '%s' is not connected - use 'upstream_servers' tool to check server configuration", original.ServerName)
		if exists {
			message = fmt.Sprintf("Server '%s' is not connected (state: %s) - use 'upstream_servers' tool to check server configuration", original.ServerName, client.GetState().String())
		}
		return nil, s.mcpProxy.refuseReplay(ctx, original, requestID, replayBlockReasonToolNotCallable, message, telemetry.BlockReasonToolNotCallable)
	}
	discoveryWindow := unresolvedToolIdentityMessage(original.ServerName, original.ToolName, false)
	if !identity.certified() {
		return nil, s.mcpProxy.refuseReplay(ctx, original, requestID, replayBlockReasonToolNotCallable, discoveryWindow, telemetry.BlockReasonToolNotCallable)
	}
	certified, message, refuse := s.mcpProxy.liveIdentityRefusal(gate.serverConfig, original.ServerName, original.ToolName, identity, client)
	if refuse {
		return nil, s.mcpProxy.refuseReplay(ctx, original, requestID, replayBlockReasonToolNotCallable, message, telemetry.BlockReasonToolNotCallable)
	}
	if !certified.certified() || certified.DiscoveryEpoch != identity.DiscoveryEpoch {
		return nil, s.mcpProxy.refuseReplay(ctx, original, requestID, replayBlockReasonToolNotCallable, discoveryWindow, telemetry.BlockReasonToolNotCallable)
	}

	// Spec 107 (round-3 cross-review finding, PR-D): the persisted record's
	// own annotations snapshot supplies the operation tier above before any
	// gate runs, so a denied replay has the same correctly classified audit
	// context as a dispatched replay.
	// Spec 107 FR-012: `decision: allow` MUST be written after the last gate
	// and before the upstream call (round-3 cross-review finding, PR-D) —
	// auditToolCall's own backfill only runs on completion, which would
	// leave a replay that crashes mid-dispatch with no authorization record
	// at all, unlike every other dispatch path (emitActivityToolCallStarted
	// writes `allow` synchronously before its own upstream call).
	// Spec 149 step 7 (ask): after every other gate, before the dispatch.
	if refusal := s.mcpProxy.askBeforeDispatch(ctx, callDecision); refusal != nil {
		return nil, refusal.blockedError()
	}
	callDecision.MarkDispatched()
	ctx = callDecision.withDispatchHook(ctx) // Spec 149 FR-055: the unit counts from the hand-off

	s.mcpProxy.auditAuthz(ctx, "allow", "")

	// The runtime dispatches exactly the arguments the policy decided on
	// (FR-014). A record whose stored arguments were shortened keeps the
	// runtime's own refusal: those are a placeholder, never dispatched.
	dispatchArgs := arguments
	if dispatchArgs == nil && !original.ArgumentsTruncated {
		dispatchArgs = callArgs
	}
	startTime := time.Now()
	ctx = s.mcpProxy.withReviewDirtyRecheck(ctx, original.ServerName)
	// Spec 149 FR-055: the call recorder counts the hand-offs to the
	// transport; a replay that handed nothing over (a cut record's
	// placeholder, a shed, a generation that moved first) keeps no unit.
	replayCtx, _ := transport.WithCallRecorder(ctx)
	result, err := s.runtime.ReplayToolCallWithOptions(replayCtx, id, dispatchArgs, runtime.ReplayOptions{
		PinEpoch: true,
		Epoch:    certified.DiscoveryEpoch,
	})
	callDecision.settleDispatch(replayCtx)
	durationMs := time.Since(startTime).Milliseconds()

	var limitErr *limiter.LimitError
	dirty := isReviewNotRecordedRefusal(err)
	switch {
	case dirty || errors.Is(err, managed.ErrConnectionGenerationChanged):
		// The generation moved (or the review state changed) while the call
		// waited: the managed client refused before the transport, so nothing
		// reached the upstream. Same refusal bodies as the other dispatch
		// paths; the allow line is closed by an error tool_call, never a
		// second authz.
		message := unresolvedToolIdentityMessage(original.ServerName, original.ToolName, false)
		if dirty {
			message = reviewNotRecordedMessage(original.ServerName)
		}
		s.mcpProxy.auditToolCall(ctx, "error", "", audit.ErrorClassUpstreamUnavailable, durationMs, nil, nil)
		s.mcpProxy.emitActivityPolicyDecision(ctx, original.ServerName, original.ToolName,
			sessionIDFromContext(ctx), requestID, "blocked", message, telemetry.BlockReasonToolNotCallable)
		return nil, &profile.ToolBlockedError{Reason: replayBlockReasonToolNotCallable, Message: message}
	case errors.As(err, &limitErr) && limitErr.Shed():
		// Spec 093 FR-011: a shed never reached the upstream, so it is the
		// tool_call half of the authz-allow pair, never a second authz —
		// mirrors auditToolCallShed's use at every other dispatch site.
		s.mcpProxy.auditToolCallShed(ctx, limitErr, durationMs)
	case err != nil:
		s.mcpProxy.auditToolCall(ctx, "error", "", audit.ErrorClassOf(err), durationMs, nil, nil)
	case result != nil && result.Error != "":
		// Round-4 cross-review finding, PR-D: runtime.ReplayToolCall folds an
		// upstream tool failure into the record's own Error field and
		// returns a NIL Go error (only a limiter shed returns non-nil) — so
		// this branch, not `err != nil` above, is what a failed replay hits.
		// Without it every failed replay fell into `default` and was
		// audited as `outcome:"success"`.
		s.mcpProxy.auditToolCall(ctx, "error", "", audit.ErrorClassOf(errors.New(result.Error)), durationMs, nil, nil)
	case result != nil && isReplayResponseError(result.Response):
		// Round-4 cross-review finding, PR-D companion case: an upstream
		// tool-level failure (mcp.CallToolResult.IsError, e.g.
		// mcp.NewToolResultError) is a successful RPC by MCP protocol
		// convention — callErr is nil AND runtime.ReplayToolCall's own
		// record.Error stays empty (it is only ever set from callErr) — so
		// this is the one remaining path a failed replay could still be
		// misaudited as `outcome:"success"` through. Mirrors the
		// result.IsError check every other completion path in this package
		// already makes (see emitActivityPolicyDecision's callers in mcp.go).
		s.mcpProxy.auditToolCall(ctx, "error", "", audit.ErrorClassUpstreamError, durationMs, nil, nil)
	default:
		s.mcpProxy.auditToolCall(ctx, "success", "", "", durationMs, nil, nil)
	}

	return result, err
}

// isReplayResponseError reports whether a replayed record's Response is an
// mcp.CallToolResult carrying IsError:true — an upstream tool-level failure,
// which the MCP protocol returns as a normal (err==nil) RPC response, so
// neither runtime.ReplayToolCall's callErr nor its record.Error field ever
// see it (round-4 cross-review finding, PR-D). resp is untyped because
// contracts.ToolCallRecord.Response is interface{}; anything else (a nil
// Response, or a differently-shaped value from a code path that never
// dispatched) is not an error by this check.
func isReplayResponseError(resp interface{}) bool {
	result, ok := resp.(*mcp.CallToolResult)
	return ok && result != nil && result.IsError
}

// toConfigToolAnnotations adapts a persisted ToolCallRecord's annotations
// snapshot (contracts.ToolAnnotation) to the config.ToolAnnotations shape
// tierForAnnotations consumes. Field sets are identical by construction; nil
// in, nil out.
func toConfigToolAnnotations(a *contracts.ToolAnnotation) *config.ToolAnnotations {
	if a == nil {
		return nil
	}
	return &config.ToolAnnotations{
		Title:           a.Title,
		ReadOnlyHint:    a.ReadOnlyHint,
		DestructiveHint: a.DestructiveHint,
		IdempotentHint:  a.IdempotentHint,
		OpenWorldHint:   a.OpenWorldHint,
	}
}

// GetToolCallsBySession retrieves tool calls filtered by session ID. scope
// restricts the result to a set of server names (nil = unrestricted).
func (s *Server) GetToolCallsBySession(sessionID string, limit, offset int, scope storage.ToolCallScope) ([]*contracts.ToolCallRecord, int, error) {
	return s.runtime.GetToolCallsBySession(sessionID, limit, offset, scope)
}

// GetRecentSessions retrieves recent MCP sessions, optionally filtered by
// status ("active" / "closed"; empty means no filter).
func (s *Server) GetRecentSessions(f storage.SessionFilter) ([]*contracts.MCPSession, int, error) {
	return s.runtime.GetRecentSessions(f)
}

// GetSessionByID retrieves a session by its ID
func (s *Server) GetSessionByID(sessionID string) (*contracts.MCPSession, error) {
	return s.runtime.GetSessionByID(sessionID)
}

// CallTool calls an MCP tool and returns the result
func (s *Server) CallTool(ctx context.Context, toolName string, arguments map[string]interface{}) (interface{}, error) {
	if s.mcpProxy == nil {
		return nil, fmt.Errorf("MCP proxy not initialized")
	}

	// Create MCP call tool request
	request := mcp.CallToolRequest{
		Params: mcp.CallToolParams{
			Name:      toolName,
			Arguments: arguments,
		},
	}

	// Call the tool via MCP proxy
	var result interface{}
	var err error
	if reqcontext.ToolResultEnvelope(ctx) {
		result, err = s.mcpProxy.CallToolDirectResult(ctx, request)
	} else {
		result, err = s.mcpProxy.CallToolDirect(ctx, request)
	}
	if err != nil {
		return nil, fmt.Errorf("tool call failed: %w", err)
	}

	return result, nil
}

// ListRegistries returns the list of available MCP server registries (Phase 7)
func (s *Server) ListRegistries() ([]interface{}, error) {
	return s.runtime.ListRegistries()
}

// SearchRegistryServers searches for servers in a specific registry (Phase 7)
func (s *Server) SearchRegistryServers(registryID, tag, query string, limit int) ([]interface{}, *contracts.RegistryCacheInfo, error) {
	return s.runtime.SearchRegistryServers(registryID, tag, query, limit)
}

// RefreshRegistryCache invalidates a registry's cached server lists (spec 070 FR-007).
func (s *Server) RefreshRegistryCache(registryID string) (int, error) {
	return s.runtime.RefreshRegistryCache(registryID)
}

// GetVersionInfo returns the current version information from the update checker.
func (s *Server) GetVersionInfo() *updatecheck.VersionInfo {
	return s.runtime.GetVersionInfo()
}

// RefreshVersionInfo performs an immediate update check and returns the result.
func (s *Server) RefreshVersionInfo() *updatecheck.VersionInfo {
	return s.runtime.RefreshVersionInfo()
}

// UpdatePolicy returns the effective update policy (Spec 092 FR-015).
func (s *Server) UpdatePolicy() updatecheck.Policy {
	return s.runtime.UpdatePolicy()
}

// Activity logging methods (RFC-003)

// ListActivities returns activity records matching the filter.
func (s *Server) ListActivities(filter storage.ActivityFilter) ([]*storage.ActivityRecord, int, error) {
	return s.runtime.ListActivities(filter)
}

// GetActivity returns a single activity record by ID.
func (s *Server) GetActivity(id string) (*storage.ActivityRecord, error) {
	return s.runtime.GetActivity(id)
}

// Work-session reads (Spec 124).

// ListWorkSessionSummaries returns every work-session summary.
func (s *Server) ListWorkSessionSummaries() ([]*storage.WorkSessionSummary, error) {
	return s.runtime.ListWorkSessionSummaries()
}

// GetWorkSessionSummary returns one work-session summary, or nil.
func (s *Server) GetWorkSessionSummary(id string) (*storage.WorkSessionSummary, error) {
	return s.runtime.GetWorkSessionSummary(id)
}

// WorkSessionRowRefs returns a work session's index entries in time order.
func (s *Server) WorkSessionRowRefs(id string) ([]storage.WorkSessionRowRef, error) {
	return s.runtime.WorkSessionRowRefs(id)
}

// WalkWorkSessionTimeline visits a work session's index entries merged with
// the upstream events of the given servers, in time order.
func (s *Server) WalkWorkSessionTimeline(id string, servers []string, from, to time.Time, fn func(storage.WorkSessionRowRef) bool) error {
	return s.runtime.WalkWorkSessionTimeline(id, servers, from, to, fn)
}

// OpenUpstreamEventsBefore returns the latest unresolved upstream event of
// each server before a time (release QA F2).
func (s *Server) OpenUpstreamEventsBefore(kinds map[string][]string, before, until, notBefore time.Time, visible func(owner string) bool) ([]storage.WorkSessionRowRef, error) {
	return s.runtime.OpenUpstreamEventsBefore(kinds, before, until, notBefore, visible)
}

// GetActivitiesByKeys loads activity rows by key.
func (s *Server) GetActivitiesByKeys(keys [][]byte) ([]*storage.ActivityRecord, error) {
	return s.runtime.GetActivitiesByKeys(keys)
}

// StreamActivities returns a channel that yields activity records matching the filter.
func (s *Server) StreamActivities(ctx context.Context, filter storage.ActivityFilter) <-chan *storage.ActivityRecord {
	return s.runtime.StreamActivities(ctx, filter)
}

// AggregateToolUsage rolls up tool_call activity per (server,tool) since the
// given time (spec 050).
func (s *Server) AggregateToolUsage(since time.Time) (map[string]storage.ToolUsageStat, error) {
	return s.runtime.AggregateToolUsage(since)
}

// UsageSnapshot returns the actor-owned usage aggregate snapshot (spec 069 A3).
func (s *Server) UsageSnapshot() *runtime.UsageAggregate {
	return s.runtime.UsageSnapshot()
}

// Skills over MCP (Spec 125, PR-1): thin forwards to the runtime catalog.

// SkillsStatus returns the in-memory state of a server's last skills refresh.
func (s *Server) SkillsStatus(serverName string) runtime.SkillsServerStatus {
	return s.runtime.SkillsStatus(serverName)
}

// ListSkillRecords returns a server's skill records.
func (s *Server) ListSkillRecords(serverName string) ([]*storage.SkillApprovalRecord, error) {
	return s.runtime.ListSkillRecords(serverName)
}

// SkillFileText returns one stored text file of a skill.
func (s *Server) SkillFileText(serverName, skillPath, relPath string, approvedCopy bool) ([]byte, storage.SkillFile, error) {
	return s.runtime.SkillFileText(serverName, skillPath, relPath, approvedCopy)
}

// ListAvailableSkills returns the approved copies of a server's skills that
// agents may have.
//
// This is the door of a scoped REST caller, so the upstream-written words pass
// the output policy the agent tools apply.
func (s *Server) ListAvailableSkills(serverName string) ([]*runtime.AvailableSkill, error) {
	list, err := s.runtime.ListAvailableSkills(serverName)
	if err != nil || s.mcpProxy == nil {
		return list, err
	}
	out := list[:0]
	for _, sk := range list {
		if c := s.mcpProxy.CleanSkillForAgents(sk); c != nil {
			out = append(out, c)
		}
	}
	return out, nil
}

// EmitActivitySkillAccess records one skill access in the activity log.
func (s *Server) EmitActivitySkillAccess(a runtime.SkillAccessActivity) {
	s.runtime.EmitActivitySkillAccess(a)
}

// AvailableSkillFile returns one text file of the approved copy of an
// available skill.
//
// The text is what the output policy lets out (runtime.ErrSkillOutputBlocked
// when it lets nothing out), computed on the whole file as for the agent
// tools: a scoped REST read and load_skill give the same text.
func (s *Server) AvailableSkillFile(serverName, skillPath, relPath string) ([]byte, storage.SkillFile, *runtime.AvailableSkill, error) {
	data, meta, sk, err := s.runtime.AvailableSkillFile(serverName, skillPath, relPath)
	if err != nil || s.mcpProxy == nil {
		return data, meta, sk, err
	}
	text, _, _, perr := s.mcpProxy.SkillTextForAgents(serverName, meta.Digest, data)
	if perr != nil {
		return nil, meta, sk, perr
	}
	if c := s.mcpProxy.CleanSkillForAgents(sk); c != nil {
		sk = c
	}
	return text, meta, sk, nil
}

// SkillAvailable reports whether an agent may have the skill.
func (s *Server) SkillAvailable(serverName string, rec *storage.SkillApprovalRecord) bool {
	return s.runtime.SkillAvailable(serverName, rec)
}

// RefreshServerSkills reads one server's skills into the catalog.
func (s *Server) RefreshServerSkills(ctx context.Context, serverName string) error {
	return s.runtime.RefreshServerSkills(ctx, serverName)
}

// ApproveSkillsReviewedAt approves skills bound to the reviewed content hashes
// and server incarnation (Spec 125 PR-2).
func (s *Server) ApproveSkillsReviewedAt(ctx context.Context, serverName string, skillPaths []string, expected map[string]string, approvedBy string, expectedIncarnation int64) (int, error) {
	return s.runtime.ApproveSkillsReviewedAt(ctx, serverName, skillPaths, expected, approvedBy, expectedIncarnation)
}

// InstructionsView returns a server's upstream instructions review data
// (Spec 146).
func (s *Server) InstructionsView(serverName string) (runtime.InstructionsView, error) {
	return s.runtime.InstructionsView(serverName)
}

// InstructionsStatusOf is the instructions_status of a server for
// administrator server payloads (Spec 146 FR-013).
func (s *Server) InstructionsStatusOf(serverName string) string {
	return s.runtime.InstructionsStatusOf(serverName)
}

// ApproveInstructionsReviewedAt approves a server's instructions bound to the
// reviewed hash (Spec 146 FR-010).
func (s *Server) ApproveInstructionsReviewedAt(ctx context.Context, serverName, expectedHash, approvedBy string, expectedIncarnation int64) (bool, error) {
	return s.runtime.ApproveInstructionsReviewedAt(ctx, serverName, expectedHash, approvedBy, expectedIncarnation)
}

// SetInstructionsBlockedAt sets or clears the blocked mark on a server's
// instructions (Spec 146 FR-010).
func (s *Server) SetInstructionsBlockedAt(ctx context.Context, serverName string, blocked bool, by string, expectedIncarnation int64) (bool, error) {
	return s.runtime.SetInstructionsBlockedAt(ctx, serverName, blocked, by, expectedIncarnation)
}

// SetSkillsBlockedAt sets or clears the blocked mark on skills (Spec 125 PR-2).
func (s *Server) SetSkillsBlockedAt(ctx context.Context, serverName string, skillPaths []string, blocked bool, by string, expectedIncarnation int64) (int, error) {
	return s.runtime.SetSkillsBlockedAt(ctx, serverName, skillPaths, blocked, by, expectedIncarnation)
}

// ListToolApprovals returns tool approval records for a server (Spec 032).
func (s *Server) ListToolApprovals(serverName string) ([]*storage.ToolApprovalRecord, error) {
	return s.runtime.ListToolApprovals(serverName)
}

// ApproveTools approves specific tools for a server (Spec 032).
func (s *Server) ApproveTools(serverName string, toolNames []string, approvedBy string) error {
	return s.runtime.ApproveTools(serverName, toolNames, approvedBy)
}

// The *At variants bind an approval to the incarnation the caller reviewed
// (Spec 116 FR-017: the REST expected_incarnation; 0 binds to the incarnation
// current when the call starts). A mismatch returns runtime.ErrServerReplaced
// and writes nothing.

// ApproveToolsAt is ApproveTools bound to expectedIncarnation.
func (s *Server) ApproveToolsAt(serverName string, toolNames []string, approvedBy string, expectedIncarnation int64) error {
	return s.runtime.ApproveToolsAt(serverName, toolNames, approvedBy, expectedIncarnation)
}

// ApproveAllToolsAt is ApproveAllTools bound to expectedIncarnation.
func (s *Server) ApproveAllToolsAt(serverName string, approvedBy string, expectedIncarnation int64) (int, error) {
	return s.runtime.ApproveAllToolsAt(serverName, approvedBy, expectedIncarnation)
}

// BlockToolsAt is BlockTools bound to expectedIncarnation.
func (s *Server) BlockToolsAt(serverName string, toolNames []string, blockedBy string, expectedIncarnation int64) (int, error) {
	return s.runtime.BlockToolsAt(serverName, toolNames, blockedBy, expectedIncarnation)
}

// BlockAllToolsAt is BlockAllTools bound to expectedIncarnation.
func (s *Server) BlockAllToolsAt(serverName string, blockedBy string, expectedIncarnation int64) (int, error) {
	return s.runtime.BlockAllToolsAt(serverName, blockedBy, expectedIncarnation)
}

// SetToolEnabledAt is SetToolEnabled bound to expectedIncarnation.
func (s *Server) SetToolEnabledAt(serverName, toolName string, enabled bool, updatedBy string, expectedIncarnation int64) error {
	return s.runtime.SetToolEnabledAt(serverName, toolName, enabled, updatedBy, expectedIncarnation)
}

// SetAllToolsEnabledAt is SetAllToolsEnabled bound to expectedIncarnation.
func (s *Server) SetAllToolsEnabledAt(serverName string, enabled bool, updatedBy string, expectedIncarnation int64) (int, error) {
	return s.runtime.SetAllToolsEnabledAt(serverName, enabled, updatedBy, expectedIncarnation)
}

// QuarantineServerAt is QuarantineServer bound to expectedIncarnation (the
// unquarantine endpoint's expected_incarnation).
func (s *Server) QuarantineServerAt(serverName string, quarantined bool, expectedIncarnation int64) error {
	return s.runtime.QuarantineServerAt(serverName, quarantined, expectedIncarnation)
}

// ApproveAllTools approves all pending/changed tools for a server (Spec 032).
func (s *Server) ApproveAllTools(serverName string, approvedBy string) (int, error) {
	return s.runtime.ApproveAllTools(serverName, approvedBy)
}

// ApproveToolsReviewed approves the named tools bound to the reviewed
// fingerprints (Spec 117 PR-2); expected == nil is ApproveTools.
func (s *Server) ApproveToolsReviewed(serverName string, toolNames []string, expected map[string]string, approvedBy string) (int, error) {
	return s.runtime.ApproveToolsReviewed(serverName, toolNames, expected, approvedBy)
}

// ApproveAllToolsReviewed approves every pending/changed tool bound to the
// reviewed fingerprints (Spec 117 PR-2); expected == nil is ApproveAllTools.
func (s *Server) ApproveAllToolsReviewed(serverName string, expected map[string]string, approvedBy string) (int, error) {
	return s.runtime.ApproveAllToolsReviewed(serverName, expected, approvedBy)
}

// ApproveToolsReviewedAt is ApproveToolsReviewed also bound to the reviewed
// server incarnation (Spec 116 + Spec 117 PR-2).
func (s *Server) ApproveToolsReviewedAt(serverName string, toolNames []string, expected map[string]string, approvedBy string, expectedIncarnation int64) (int, error) {
	return s.runtime.ApproveToolsReviewedAt(serverName, toolNames, expected, approvedBy, expectedIncarnation)
}

// ApproveAllToolsReviewedAt is ApproveAllToolsReviewed also bound to the
// reviewed server incarnation.
func (s *Server) ApproveAllToolsReviewedAt(serverName string, expected map[string]string, approvedBy string, expectedIncarnation int64) (int, error) {
	return s.runtime.ApproveAllToolsReviewedAt(serverName, expected, approvedBy, expectedIncarnation)
}

// BlockTools atomically blocks (approve+disable) specific tools (MCP-2198).
func (s *Server) BlockTools(serverName string, toolNames []string, blockedBy string) (int, error) {
	return s.runtime.BlockTools(serverName, toolNames, blockedBy)
}

// BlockAllTools atomically blocks (approve+disable) all pending/changed tools
// for a server (MCP-2198).
func (s *Server) BlockAllTools(serverName string, blockedBy string) (int, error) {
	return s.runtime.BlockAllTools(serverName, blockedBy)
}

// SetToolEnabled sets whether a tool is enabled for MCP exposure (Spec 032).
func (s *Server) SetToolEnabled(serverName, toolName string, enabled bool, updatedBy string) error {
	return s.runtime.SetToolEnabled(serverName, toolName, enabled, updatedBy)
}

// SetAllToolsEnabled bulk-toggles every known tool for a server to the given
// state. Returns the count of tools whose state actually changed.
func (s *Server) SetAllToolsEnabled(serverName string, enabled bool, updatedBy string) (int, error) {
	return s.runtime.SetAllToolsEnabled(serverName, enabled, updatedBy)
}

// IsToolConfigDenied reports whether toolName is denied by the server's static
// enabled_tools / disabled_tools config.
func (s *Server) IsToolConfigDenied(serverName, toolName string) bool {
	return s.runtime.IsToolConfigDenied(serverName, toolName)
}

// GetToolApproval returns the approval record for a specific tool (Spec 032).
func (s *Server) GetToolApproval(serverName, toolName string) (*storage.ToolApprovalRecord, error) {
	return s.runtime.GetToolApproval(serverName, toolName)
}

// EmittedToolTitles returns the titles agents may see for a tool (Spec 137
// FR-008): approved, valid and servable values only.
func (s *Server) EmittedToolTitles(serverName, toolName string) (top, ann string) {
	return s.runtime.EmittedToolTitles(serverName, toolName)
}

// ToolTitlesAt returns one tool's title fields from one approval-record read
// bound to incarnation (Spec 137 FR-020).
func (s *Server) ToolTitlesAt(serverName, toolName string, incarnation int64) runtime.ToolTitleReview {
	return s.runtime.ToolTitlesAt(serverName, toolName, incarnation)
}

// ApproveToolsReviewedWithTitlesAt is ApproveToolsReviewedAt with the Spec
// 137 FR-012 title intent.
func (s *Server) ApproveToolsReviewedWithTitlesAt(serverName string, toolNames []string, expected map[string]string, titles []string, approvedBy string, expectedIncarnation int64) (int, error) {
	return s.runtime.ApproveToolsReviewedWithTitlesAt(serverName, toolNames, expected, titles, approvedBy, expectedIncarnation)
}

// ApproveToolsReviewedWithTitlesOutcomeAt reports the committed contract and
// title counts of a bound approval with the Spec 137 title intent.
func (s *Server) ApproveToolsReviewedWithTitlesOutcomeAt(serverName string, toolNames []string, allTools bool, expected map[string]string, titles []string, approvedBy string, expectedIncarnation int64) (runtime.TitleApprovalOutcome, error) {
	return s.runtime.ApproveToolsReviewedWithTitlesOutcomeAt(serverName, toolNames, allTools, expected, titles, approvedBy, expectedIncarnation)
}

// ApproveAllToolsReviewedWithTitlesAt is ApproveAllToolsReviewedAt with the
// Spec 137 FR-012 title intent.
func (s *Server) ApproveAllToolsReviewedWithTitlesAt(serverName string, expected map[string]string, titles []string, approvedBy string, expectedIncarnation int64) (int, error) {
	return s.runtime.ApproveAllToolsReviewedWithTitlesAt(serverName, expected, titles, approvedBy, expectedIncarnation)
}

// GetToolApprovalStatus returns the approval status string for a specific tool.
func (s *Server) GetToolApprovalStatus(serverName, toolName string) (string, error) {
	record, err := s.runtime.GetToolApproval(serverName, toolName)
	if err != nil {
		return "", err
	}
	return string(record.Status), nil
}

// GetOnboardingState returns the wizard engagement state (Spec 046).
func (s *Server) GetOnboardingState() (*storage.OnboardingState, error) {
	return s.runtime.GetOnboardingState()
}

// SaveOnboardingState persists the wizard engagement state (Spec 046).
func (s *Server) SaveOnboardingState(state *storage.OnboardingState) error {
	return s.runtime.SaveOnboardingState(state)
}

// UpdateOnboardingState runs fn against the current onboarding state and
// persists it atomically (Spec 109-b).
func (s *Server) UpdateOnboardingState(fn func(*storage.OnboardingState) error) error {
	return s.runtime.UpdateOnboardingState(fn)
}

// GetActivationFirstMCPClient returns Spec 044's FirstMCPClientEver flag and
// the capped list of recognized client names. Used by the v2 onboarding wizard
// (Spec 046 v2) to drive the Verify tab. Nil-safe: when telemetry isn't wired
// (e.g. CI/test) returns (false, nil).
func (s *Server) GetActivationFirstMCPClient() (bool, []string) {
	if s.runtime == nil {
		return false, nil
	}
	return s.runtime.GetActivationFirstMCPClient()
}

// serverUnquarantinerAdapter adapts *Server to scanner.ServerUnquarantiner so
// the security scanner service can unquarantine a server after ApproveServer
// succeeds. Reuses the existing Server.UnquarantineServer path so the behavior
// stays identical to the REST API and tray code.
type serverUnquarantinerAdapter struct {
	server *Server
}

func (a *serverUnquarantinerAdapter) UnquarantineServer(serverName string) error {
	if a.server == nil {
		return fmt.Errorf("server unavailable")
	}
	return a.server.UnquarantineServer(serverName)
}

// UnquarantineServerAt unquarantines through one config commit that expects
// incarnation inc (Spec 116 FR-015): a remove and re-add after the scanner
// approval was captured fails it with server_replaced and leaves the
// replacement quarantined.
func (a *serverUnquarantinerAdapter) UnquarantineServerAt(serverName string, inc int64) error {
	if a.server == nil || a.server.runtime == nil {
		return fmt.Errorf("server unavailable")
	}
	return a.server.runtime.QuarantineServerAt(serverName, false, inc)
}

// CaptureApprovalIncarnation returns the incarnation a scanner approval binds
// to (Spec 116 FR-014).
func (a *serverUnquarantinerAdapter) CaptureApprovalIncarnation(serverName string, expected int64) (int64, error) {
	if a.server == nil || a.server.runtime == nil {
		return expected, nil
	}
	return a.server.runtime.CaptureApprovalIncarnation(serverName, expected)
}

// ServerIncarnation returns the server's current incarnation (0, false when
// it is not configured): scan jobs and reports record it (FR-014a).
func (a *serverUnquarantinerAdapter) ServerIncarnation(serverName string) (int64, bool) {
	if a.server == nil || a.server.runtime == nil {
		return 0, false
	}
	return a.server.runtime.ServerIncarnation(serverName)
}

// WithServerApprovalLockAt runs fn under the server's approval lock after
// checking the stored row still has incarnation inc (Spec 116 FR-014).
func (a *serverUnquarantinerAdapter) WithServerApprovalLockAt(serverName string, inc int64, fn func() error) error {
	if a.server == nil || a.server.runtime == nil {
		return fn()
	}
	return a.server.runtime.WithServerApprovalLockAt(serverName, inc, fn)
}

// RecordToolBlocksForSecurityApproval publishes audit events for blocks that
// the scanner service committed atomically with the approved baseline.
func (a *serverUnquarantinerAdapter) RecordToolBlocksForSecurityApproval(serverName string, toolNames []string, blockedBy string) {
	if a.server == nil || a.server.runtime == nil {
		return
	}
	a.server.runtime.RecordToolBlocksForSecurityApproval(serverName, toolNames, blockedBy)
}

// WithToolApprovalLock serializes the scanner's baseline+blocks commit with
// the runtime's tool-approval writers for the server (UX-02).
func (a *serverUnquarantinerAdapter) WithToolApprovalLock(serverName string, fn func() error) error {
	if a.server == nil || a.server.runtime == nil {
		return fn()
	}
	return a.server.runtime.WithToolApprovalLock(serverName, fn)
}

// CommitServerApproval runs the scanner's approval commit under the
// runtime's per-server tool-approval lock after recording the server's
// durable tool baseline decision (Spec 117 PR-1, #1567).
func (a *serverUnquarantinerAdapter) CommitServerApproval(serverName string, blocks []string, expected map[string]string, by string, commit func() error) (int, error) {
	if a.server == nil || a.server.runtime == nil {
		// No runtime: no discovery can auto-baseline either (as
		// WithToolApprovalLock above). A binding cannot be checked, so a
		// bound approval fails closed.
		if expected != nil {
			return 0, fmt.Errorf("review-bound approval unavailable: runtime not initialized")
		}
		return 0, commit()
	}
	return a.server.runtime.CommitServerApproval(serverName, blocks, expected, by, commit)
}

// FinishServerApproval runs the unlocked tail of a security approval after
// CommitServerApproval (Spec 117 PR-2): activity record and upstream/index
// refresh, with no promotion of tools filed after the commit.
func (a *serverUnquarantinerAdapter) FinishServerApproval(serverName string) error {
	return a.FinishServerApprovalCtx(context.Background(), serverName)
}

// FinishServerApprovalCtx is FinishServerApproval naming the approver the
// request context carries (issue #1698; scanner's optional capability).
func (a *serverUnquarantinerAdapter) FinishServerApprovalCtx(ctx context.Context, serverName string) error {
	if a.server == nil || a.server.runtime == nil {
		return fmt.Errorf("server unavailable")
	}
	return a.server.runtime.FinishServerApprovalCtx(ctx, serverName)
}

// CommitServerApprovalAt is CommitServerApproval bound to the reviewed server
// incarnation (Spec 116 FR-014).
func (a *serverUnquarantinerAdapter) CommitServerApprovalAt(serverName string, inc int64, blocks []string, expected map[string]string, by string, commit func() error) (int, error) {
	if a.server == nil || a.server.runtime == nil {
		if expected != nil {
			return 0, fmt.Errorf("review-bound approval unavailable: runtime not initialized")
		}
		return 0, commit()
	}
	return a.server.runtime.CommitServerApprovalAt(serverName, inc, blocks, expected, by, commit)
}

// CommitServerApprovalTitlesAt is CommitServerApprovalAt with the Spec 137
// title intent.
func (a *serverUnquarantinerAdapter) CommitServerApprovalTitlesAt(serverName string, inc int64, blocks []string, expected map[string]string, titles []string, by string, commit func() error) (int, error) {
	if a.server == nil || a.server.runtime == nil {
		return 0, fmt.Errorf("title approval unavailable: runtime not initialized")
	}
	out, err := a.server.runtime.CommitServerApprovalTitlesAt(serverName, inc, blocks, expected, titles, by, commit)
	return out.TitlesApproved, err
}

var _ scanner.ServerTitleApprovalCommitter = (*serverUnquarantinerAdapter)(nil)
var _ scanner.IncarnationServerApprovalCommitter = (*serverUnquarantinerAdapter)(nil)
var _ scanner.ToolBlockRecorder = (*serverUnquarantinerAdapter)(nil)
var _ scanner.ToolApprovalLocker = (*serverUnquarantinerAdapter)(nil)
var _ scanner.ServerApprovalCommitter = (*serverUnquarantinerAdapter)(nil)
var _ scanner.ReviewedServerApprover = (*serverUnquarantinerAdapter)(nil)
var _ scanner.InstructionsApprovalBinder = (*serverUnquarantinerAdapter)(nil)

// The REST instructions doors find this capability by assertion (Spec 146).
var _ httpapi.InstructionsController = (*Server)(nil)

// CommitScanAdmissionAt keeps validation and publication inside the same
// incarnation-bound runtime commit as the quarantine change.
func (a *serverUnquarantinerAdapter) CommitScanAdmissionAt(name string, inc int64, hold func() (func(), error), save func() error) error {
	if a.server == nil || a.server.runtime == nil {
		return errors.New("scan admission requires a runtime")
	}
	return a.server.runtime.CommitScanAdmissionAt(name, inc, hold, save)
}

var _ scanner.ScanAdmissionCommitter = (*serverUnquarantinerAdapter)(nil)

// CheckAdmissionContracts checks the contracts an automatic first admission
// would make callable against those the scan analysed (Spec 137 FR-010).
func (a *serverUnquarantinerAdapter) CheckAdmissionContracts(serverName string, scanned map[string][]string) error {
	if a.server == nil || a.server.runtime == nil {
		return fmt.Errorf("admission by scan unavailable: runtime not initialized")
	}
	return a.server.runtime.CheckAdmissionContracts(serverName, scanned)
}

var _ scanner.AdmissionContractChecker = (*serverUnquarantinerAdapter)(nil)

// CheckServerApprovalInstructions is the Spec 146 pre-check of a server
// approval bound to expected_instructions_hash.
func (a *serverUnquarantinerAdapter) CheckServerApprovalInstructions(serverName, expectedHash string) error {
	if a.server == nil || a.server.runtime == nil {
		return fmt.Errorf("instructions-bound approval unavailable: runtime not initialized")
	}
	return a.server.runtime.CheckServerApprovalInstructions(serverName, expectedHash)
}

// ApproveServerApprovalInstructionsHeld approves the reviewed instructions
// inside the server approval's critical section (Spec 146 FR-009).
func (a *serverUnquarantinerAdapter) ApproveServerApprovalInstructionsHeld(serverName, expectedHash, by string) error {
	if a.server == nil || a.server.runtime == nil {
		return fmt.Errorf("instructions-bound approval unavailable: runtime not initialized")
	}
	return a.server.runtime.ApproveServerApprovalInstructionsHeld(serverName, expectedHash, by)
}

// KeepInstructionsReviewHeld keeps unreviewed instructions held when a
// server is approved without expected_instructions_hash (Spec 146 FR-009).
func (a *serverUnquarantinerAdapter) KeepInstructionsReviewHeld(serverName string) error {
	if a.server == nil || a.server.runtime == nil {
		return nil
	}
	return a.server.runtime.KeepInstructionsReviewHeld(serverName)
}

var _ scanner.InstructionsReviewKeeper = (*serverUnquarantinerAdapter)(nil)

// scanSummaryEnricherAdapter bridges scanner.Service.GetScanSummary (which
// returns the scanner-internal *scanner.ScanSummary type) to
// management.SecurityScanEnricher (which returns the wire-shape
// *contracts.SecurityScanSummary used by REST and SSE consumers). Plain
// field copy — the two structs are isomorphic by design.
type scanSummaryEnricherAdapter struct {
	scanner *scanner.Service
}

func (a *scanSummaryEnricherAdapter) GetSecurityScanSummary(ctx context.Context, serverName string) *contracts.SecurityScanSummary {
	if a == nil || a.scanner == nil {
		return nil
	}
	summary := a.scanner.GetScanSummary(ctx, serverName)
	if summary == nil {
		return nil
	}
	out := &contracts.SecurityScanSummary{
		LastScanAt:     summary.LastScanAt,
		RiskScore:      summary.RiskScore,
		Status:         summary.Status,
		ScannersRun:    summary.ScannersRun,
		ScannersFailed: summary.ScannersFailed,
		ScannersTotal:  summary.ScannersTotal,
	}
	if summary.FindingCounts != nil {
		out.FindingCounts = &contracts.FindingCounts{
			Dangerous: summary.FindingCounts.Dangerous,
			Warning:   summary.FindingCounts.Warning,
			Info:      summary.FindingCounts.Info,
			Total:     summary.FindingCounts.Total,
		}
	}
	// Surface the opt-in deep-scan layer status (Spec 077 US3). Always emitted
	// on a computed summary; when the layer is off it reports enabled=false
	// plus any enabled-but-skipped Docker scanners (audit FIX 3a).
	if summary.DeepScan != nil {
		ds := &contracts.DeepScanDescriptor{
			Enabled:   summary.DeepScan.Enabled,
			Ran:       summary.DeepScan.Ran,
			Available: summary.DeepScan.Available,
		}
		for _, f := range summary.DeepScan.ScannersFailed {
			ds.ScannersFailed = append(ds.ScannersFailed, contracts.DeepScanScannerFailure{
				ID:     f.ID,
				Reason: f.Reason,
			})
		}
		ds.SkippedScanners = append(ds.SkippedScanners, summary.DeepScan.SkippedScanners...)
		out.DeepScan = ds
	}
	return out
}

// keyringSecretStore adapts secret.Resolver to scanner.SecretStore for API key management.
type keyringSecretStore struct {
	resolver *secret.Resolver
}

func (k *keyringSecretStore) StoreSecret(ctx context.Context, name, value string) error {
	ref := secret.Ref{Type: "keyring", Name: name}
	return k.resolver.Store(ctx, ref, value)
}

func (k *keyringSecretStore) ResolveSecret(ctx context.Context, refStr string) (string, error) {
	ref, err := secret.ParseSecretRef(refStr)
	if err != nil {
		return "", err
	}
	return k.resolver.Resolve(ctx, *ref)
}

// configServerInfoProvider implements scanner.ServerInfoProvider using the config and server.
//
// liveConfig returns the CURRENT config snapshot. It must be preferred over the
// boot-time cfg field: the runtime swaps in a fresh immutable snapshot on every
// reload, so a server added at runtime (e.g. from the registry) only appears in
// the live snapshot. Resolving against the stale boot cfg made such servers
// invisible to the scanner — the root cause of MCP-2123 ("No Source Available"
// for a freshly-added Docker-isolated stdio server). cfg is kept as a fallback
// for callers/tests that don't wire a live accessor.
type configServerInfoProvider struct {
	cfg        *config.Config
	liveConfig func() *config.Config
	server     *Server
	// liveTools resolves the live upstream client used as the tool-export
	// fallback for quarantined servers (see GetServerTools). nil in production —
	// it defaults to the upstream manager's managed client; tests inject a stub.
	liveTools func(serverName string) (scanToolLister, bool)
}

// scanToolLister is the minimal live-client capability the security-scan tool
// export needs: ask a CONNECTED upstream server for its current tool
// definitions. *managed.Client satisfies it. Kept as a narrow interface so the
// export path is unit-testable without a real upstream process.
type scanToolLister interface {
	IsConnected() bool
	ListTools(ctx context.Context) ([]*config.ToolMetadata, error)
}

// liveToolExportTimeout bounds the inspection-only tools/list call made when a
// quarantined server's tool definitions are exported for a security scan. Same
// order of magnitude as the quarantine-inspection surface's own 10s budget,
// with headroom for slow stdio servers.
const liveToolExportTimeout = 15 * time.Second

// currentConfig returns the live config when an accessor is wired, otherwise the
// boot-time snapshot.
func (p *configServerInfoProvider) currentConfig() *config.Config {
	if p.liveConfig != nil {
		if cfg := p.liveConfig(); cfg != nil {
			return cfg
		}
	}
	return p.cfg
}

func (p *configServerInfoProvider) GetServerInfo(serverName string) (*scanner.ServerInfo, error) {
	cfg := p.currentConfig()
	if cfg == nil {
		return nil, fmt.Errorf("no config available")
	}
	for _, sc := range cfg.Servers {
		if sc.Name == serverName {
			return &scanner.ServerInfo{
				Name:       sc.Name,
				Protocol:   sc.Protocol,
				Command:    sc.Command,
				Args:       sc.Args,
				WorkingDir: sc.WorkingDir,
				URL:        sc.URL,
				Env:        sc.Env,
			}, nil
		}
	}
	return nil, fmt.Errorf("server %q not found in config", serverName)
}

// GetServerTools returns a server's tool definitions for security scanning.
//
// Fast path: the StateView tool cache (Server.GetServerTools).
//
// Fallback (spec 086 FR-011): a LIVE tools/list against the managed upstream
// client. This is required, not an optimization — quarantined servers are
// deliberately excluded from tool discovery and indexing (issue #873:
// "Skipping quarantined client for tool discovery"), so their StateView tool
// cache is empty BY CONSTRUCTION. A scan-mode server is quarantined on
// admission, which is precisely when the admission baseline scan runs, so the
// export always returned 0 tools and StartScan aborted with "tool export failed
// (server is connected but returned 0 tools)": the server could never be
// scanned, never auto-admitted on a green verdict, and never surfaced a TPA
// finding on a red one.
//
// The fallback uses the same direct-client seam the quarantine inspection
// surface already uses (quarantine_security/inspect_quarantined →
// managed.Client.ListTools) and is scoped to scanning/inspection: the retrieved
// definitions are written only into the scan's tools.json, never into StateView
// or the Bleve index, so quarantined tools stay un-indexed and un-callable.
// Only this scanner-facing provider has the fallback; general tool discovery is
// untouched.
func (p *configServerInfoProvider) GetServerTools(serverName string) ([]map[string]interface{}, error) {
	var (
		cached    []map[string]interface{}
		cachedErr error
	)
	if p.server != nil {
		cached, cachedErr = p.server.serverToolMaps(serverName, true)
		if cachedErr == nil && len(cached) > 0 {
			return cached, nil
		}
	} else {
		cachedErr = fmt.Errorf("server tools not available")
	}

	live, liveErr := p.liveServerTools(serverName)
	if liveErr == nil && len(live) > 0 {
		return live, nil
	}
	if liveErr != nil && p.server != nil {
		// Diagnosability: without this the only trace of a failed admission scan
		// is the scanner's generic "returned 0 tools" warning.
		p.server.logger.Debug("Live tool export fallback unavailable for scan",
			zap.String("server", serverName), zap.Error(liveErr))
	}

	if cachedErr != nil {
		return nil, cachedErr
	}
	if len(cached) == 0 && liveErr != nil {
		// The StateView says connected but holds no tools, and the live
		// tools/list failed: there is no usable definition. Report the live
		// failure so the scanner fails closed instead of exporting an empty
		// snapshot that a source-only scan could turn into a clean baseline
		// (Sol r8 P2).
		return nil, fmt.Errorf("live tool export for %s failed and no cached tools are available: %w", serverName, liveErr)
	}
	return cached, nil
}

// liveServerTools performs the inspection-only tools/list against the live
// upstream client and maps the result into the same wire shape the cached path
// returns (what exportToolDefinitions writes to tools.json).
func (p *configServerInfoProvider) liveServerTools(serverName string) ([]map[string]interface{}, error) {
	lister, ok := p.resolveToolLister(serverName)
	if !ok || lister == nil {
		return nil, fmt.Errorf("no live client for server %q", serverName)
	}
	// Never poke a disconnected client: ListTools would fail anyway, and the
	// caller's "server is disconnected" error is the more useful message.
	if !lister.IsConnected() {
		return nil, fmt.Errorf("server %q is not connected", serverName)
	}

	ctx, cancel := context.WithTimeout(context.Background(), liveToolExportTimeout)
	defer cancel()
	tools, err := lister.ListTools(ctx)
	if err != nil {
		return nil, err
	}

	result := make([]map[string]interface{}, 0, len(tools))
	for _, tool := range tools {
		if tool == nil {
			continue
		}
		result = append(result, toolMetadataToScanMap(serverName, tool))
	}
	if p.server != nil {
		p.server.logger.Info("Exported tool definitions for scanning via live client (quarantine-safe path)",
			zap.String("server", serverName),
			zap.Int("tools", len(result)))
	}
	return result, nil
}

// resolveToolLister returns the live upstream client for serverName. Tests
// override it via the liveTools hook.
func (p *configServerInfoProvider) resolveToolLister(serverName string) (scanToolLister, bool) {
	if p.liveTools != nil {
		return p.liveTools(serverName)
	}
	if p.server == nil || p.server.runtime == nil {
		return nil, false
	}
	mgr := p.server.runtime.UpstreamManager()
	if mgr == nil {
		return nil, false
	}
	client, exists := mgr.GetClient(serverName)
	if !exists || client == nil {
		return nil, false
	}
	return client, true
}

// toolMetadataToScanMap converts a live tool definition into the tools.json
// shape the scanners parse (name / description / inputSchema), mirroring
// Server.GetServerTools' output.
func toolMetadataToScanMap(serverName string, tool *config.ToolMetadata) map[string]interface{} {
	inputSchema := map[string]interface{}{
		"type":       "object",
		"properties": map[string]interface{}{},
	}
	if tool.ParamsJSON != "" {
		var parsed map[string]interface{}
		if decodeScanSchema(tool.ParamsJSON, &parsed) {
			inputSchema = parsed
		}
	}
	toolMap := map[string]interface{}{
		"name":        tool.Name,
		"description": tool.Description,
		"inputSchema": inputSchema,
		"server_name": serverName,
	}
	addScanOutputSchema(toolMap, tool.OutputSchemaJSON)
	if tool.Annotations != nil {
		// Spec 137 FR-020a: scanner input carries no titles.
		annotations := map[string]interface{}{}
		if tool.Annotations.ReadOnlyHint != nil {
			annotations["readOnlyHint"] = *tool.Annotations.ReadOnlyHint
		}
		if tool.Annotations.DestructiveHint != nil {
			annotations["destructiveHint"] = *tool.Annotations.DestructiveHint
		}
		if tool.Annotations.IdempotentHint != nil {
			annotations["idempotentHint"] = *tool.Annotations.IdempotentHint
		}
		if tool.Annotations.OpenWorldHint != nil {
			annotations["openWorldHint"] = *tool.Annotations.OpenWorldHint
		}
		if len(annotations) > 0 {
			toolMap["annotations"] = annotations
		}
	}
	return toolMap
}

// Keep schema bounds and enum values exact through the scan export.
func decodeScanSchema(raw string, dst any) bool {
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	return json.Valid([]byte(raw)) && dec.Decode(dst) == nil
}

// addScanOutputSchema sets toolMap["outputSchema"] from a tool's raw output
// schema JSON, when it declares one. A schema that does not parse as JSON is
// kept as its raw string so the scanner still sees its text.
func addScanOutputSchema(toolMap map[string]interface{}, outputSchemaJSON string) {
	if strings.TrimSpace(outputSchemaJSON) == "" {
		return
	}
	var parsed interface{}
	if decodeScanSchema(outputSchemaJSON, &parsed) {
		toolMap["outputSchema"] = parsed
		return
	}
	toolMap["outputSchema"] = outputSchemaJSON
}

// GetIngestedToolContracts implements scanner's optional
// ingestedToolContractsProvider (RT-06): the tool contracts discovery actually
// ingested for serverName, read from its tool-approval records — each record's
// current contract and, for a changed (rug-pull) record, the approved contract
// it changed from. The scan unions these with its live export so a server that
// answers the scan's tools/list differently from discovery's cannot launder a
// poisoned contract through a clean export.
func (p *configServerInfoProvider) GetIngestedToolContracts(serverName string) ([]map[string]interface{}, error) {
	if p.server == nil || p.server.runtime == nil {
		return nil, nil
	}
	sm := p.server.runtime.StorageManager()
	if sm == nil {
		return nil, nil
	}
	records, err := sm.ListToolApprovals(serverName)
	if err != nil {
		return nil, err
	}
	contracts := make([]map[string]interface{}, 0, len(records))
	for _, rec := range records {
		if rec == nil || rec.ToolName == "" {
			continue
		}
		if rec.CurrentDescription != "" || rec.CurrentSchema != "" || rec.CurrentOutputSchema != "" {
			contracts = append(contracts, toolMetadataToScanMap(serverName, &config.ToolMetadata{
				Name: rec.ToolName, Description: rec.CurrentDescription, ParamsJSON: rec.CurrentSchema,
				OutputSchemaJSON: rec.CurrentOutputSchema, Annotations: rec.CurrentAnnotations,
			}))
		}
		if rec.Status == storage.ToolApprovalStatusChanged && (rec.PreviousDescription != "" || rec.PreviousSchema != "" || rec.PreviousOutputSchema != "") {
			contracts = append(contracts, toolMetadataToScanMap(serverName, &config.ToolMetadata{
				Name: rec.ToolName, Description: rec.PreviousDescription, ParamsJSON: rec.PreviousSchema,
				OutputSchemaJSON: rec.PreviousOutputSchema, Annotations: rec.PreviousAnnotations,
			}))
		}
	}
	return contracts, nil
}

// GetCurrentToolContracts implements scanner's optional
// currentToolContractsProvider (Spec 101 FR-019): the CURRENT definition
// recorded on every one of serverName's tool-approval records (approved,
// pending and changed alike), read from storage with no upstream connection
// and no StateView read. The post-activation re-protection scan is stored as
// the server's newest Pass-1 job, so it must describe the same tool set a live
// scan does: a job that left out a held tool would replace a verdict resting on
// that tool with a clean one. For a changed record the current definition is
// the new one, never the approved one it replaced.
func (p *configServerInfoProvider) GetCurrentToolContracts(serverName string) ([]map[string]interface{}, error) {
	if p.server == nil || p.server.runtime == nil {
		return nil, nil
	}
	sm := p.server.runtime.StorageManager()
	if sm == nil {
		return nil, nil
	}
	records, err := sm.ListToolApprovals(serverName)
	if err != nil {
		return nil, err
	}
	contracts := make([]map[string]interface{}, 0, len(records))
	for _, rec := range records {
		if rec == nil || rec.ToolName == "" {
			continue
		}
		if rec.CurrentDescription == "" && rec.CurrentSchema == "" && rec.CurrentOutputSchema == "" {
			continue
		}
		contracts = append(contracts, toolMetadataToScanMap(serverName, &config.ToolMetadata{
			Name: rec.ToolName, Description: rec.CurrentDescription, ParamsJSON: rec.CurrentSchema,
			OutputSchemaJSON: rec.CurrentOutputSchema, Annotations: rec.CurrentAnnotations,
		}))
	}
	return contracts, nil
}

// IsServerQuarantined implements scanner's optional serverQuarantineProvider:
// the live quarantine flag of serverName, read from storage so a flip made
// seconds ago is seen. An unknown server reads as quarantined (fail closed).
func (p *configServerInfoProvider) IsServerQuarantined(serverName string) bool {
	if p.server == nil || p.server.runtime == nil {
		return false
	}
	sc := p.server.findServerConfig(serverName)
	return sc == nil || sc.Quarantined
}

// GetAllServerTools implements scanner's optional allServerToolsProvider: it
// returns every configured server's current tool definitions, keyed by server
// name, so a scan can build a cross-server snapshot for the shadowing check.
// Best-effort: servers that error or expose no tools are skipped, never fatal.
func (p *configServerInfoProvider) GetAllServerTools() (map[string][]map[string]interface{}, error) {
	cfg := p.currentConfig()
	if cfg == nil || p.server == nil {
		return nil, nil
	}
	all := make(map[string][]map[string]interface{}, len(cfg.Servers))
	for _, sc := range cfg.Servers {
		tools, err := p.server.GetServerTools(sc.Name)
		if err != nil || len(tools) == 0 {
			continue
		}
		for _, tool := range tools {
			delete(tool, "listing") // REST only; scans read the contract
		}
		all[sc.Name] = tools
	}
	return all, nil
}

// EnsureConnected attempts to connect a disconnected server so tool definitions
// can be retrieved for security scanning. For quarantined servers, grants a
// temporary inspection exemption so the supervisor allows the connection. A
// disabled server is refused with scanner.ErrServerDisabled, never enabled.
func (p *configServerInfoProvider) EnsureConnected(ctx context.Context, serverName string) error {
	if p.server == nil {
		return fmt.Errorf("server instance not available")
	}
	// A scan never switches a server on (issue #2604).
	if sc := p.server.findServerConfig(serverName); sc != nil && !sc.Enabled {
		return scanner.ErrServerDisabled
	}

	// For quarantined servers, grant inspection exemption before restart.
	// Without this, the supervisor refuses to connect quarantined servers.
	supervisor := p.server.runtime.Supervisor()
	if supervisor != nil {
		snapshot := supervisor.StateView().Snapshot()
		if ss, exists := snapshot.Servers[serverName]; exists && ss.Quarantined {
			if err := supervisor.RequestInspectionExemption(serverName, 15*time.Minute); err != nil {
				p.server.logger.Warn("Failed to grant inspection exemption for scan",
					zap.String("server", serverName), zap.Error(err))
			}
		}
	}

	err := p.server.runtime.ReconnectServerCtx(ctx, serverName)
	if errors.Is(err, runtime.ErrServerDisabled) {
		return scanner.ErrServerDisabled // disabled since the check above
	}
	return err
}

// AwaitingOAuthLogin implements the scanner's optional oauthLoginAwareProvider
// capability (GH #1722): the scan must not restart a server that is waiting on
// a person's OAuth login, because the restart retires the pending flow.
func (p *configServerInfoProvider) AwaitingOAuthLogin(serverName string) bool {
	if p.server == nil || p.server.runtime == nil {
		return false
	}
	return p.server.runtime.ServerAwaitsOAuthLogin(serverName)
}

// IsConnected checks if the server has an active MCP connection via the stateview.
func (p *configServerInfoProvider) IsConnected(serverName string) bool {
	if p.server == nil {
		return false
	}
	supervisor := p.server.runtime.Supervisor()
	if supervisor == nil {
		return false
	}
	snapshot := supervisor.StateView().Snapshot()
	serverStatus, exists := snapshot.Servers[serverName]
	if !exists {
		return false
	}
	return serverStatus.Connected
}

// mcpLoggingHandler wraps an MCP route with the request/response debug lines
// that every /mcp mount shares. Extracted from startCustomHTTPServer so the
// log fields it writes are reachable from a test without binding a listener.
func (s *Server) mcpLoggingHandler(handler http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()

		// Extract connection source from context
		source := GetConnectionSource(r.Context())

		// SEC-01 follow-up: `/mcp/` and `/mcp/p/` are SUBTREE patterns, so
		// everything after the prefix is whatever the caller sent, and
		// r.URL.Path arrives percent-DECODED — an `?apikey=<KEY>` or a
		// `Bearer <token>` encoded into the request target reaches this field
		// as the real thing. The renderer is internal/oauth's, the same one
		// internal/httpapi's access log uses: one rule for every log sink.
		//
		// Rendered ONCE for all three lines below. zap evaluates a field's
		// value eagerly, so this runs whether or not Debug is enabled, and the
		// renderer walks the path per segment; doing it twice per request
		// would double that cost for nothing. Its input is capped inside
		// LogSafeRequestPath (see maxLogSafeRequestBytes), which is what keeps
		// the work per request bounded on this anonymous-by-default endpoint.
		safePath := oauth.LogSafeRequestPath(r.URL.Path)

		// Log incoming request with connection details
		s.logger.Debug("MCP client request received",
			zap.String("method", r.Method),
			zap.String("path", safePath),
			zap.String("remote_addr", r.RemoteAddr),
			zap.String("source", string(source)),
			zap.String("user_agent", r.UserAgent()),
			zap.String("content_type", r.Header.Get("Content-Type")),
			zap.String("connection", r.Header.Get("Connection")),
			zap.Int64("content_length", r.ContentLength),
		)

		// Create response writer wrapper to capture status and errors
		wrappedWriter := &responseWriter{ResponseWriter: w, statusCode: 200}

		// Handle the request
		handler.ServeHTTP(wrappedWriter, r)

		duration := time.Since(start)

		// Log response with timing and status
		if wrappedWriter.statusCode >= 400 {
			s.logger.Warn("MCP client request completed with error",
				zap.String("method", r.Method),
				zap.String("path", safePath),
				zap.String("remote_addr", r.RemoteAddr),
				zap.String("source", string(source)),
				zap.Int("status_code", wrappedWriter.statusCode),
				zap.Duration("duration", duration),
			)
		} else {
			s.logger.Debug("MCP client request completed successfully",
				zap.String("method", r.Method),
				zap.String("path", safePath),
				zap.String("remote_addr", r.RemoteAddr),
				zap.String("source", string(source)),
				zap.Int("status_code", wrappedWriter.statusCode),
				zap.Duration("duration", duration),
			)
		}
	})
}

// ServerIncarnation returns serverName's committed incarnation (Spec 116
// FR-017); the REST tool listings stamp it on their rows.
func (s *Server) ServerIncarnation(serverName string) (int64, bool) {
	if s.runtime == nil {
		return 0, false
	}
	return s.runtime.ServerIncarnation(serverName)
}

// serveSingleServer serves /mcp/s/<server>. An unknown server, or one the
// caller's credential may not use, gets the same 404, so the route cannot be
// used to probe which servers exist.
//
// The endpoint (instance, transport, generation) is acquired as one value and
// nothing about it is looked up again while the request runs, so a retirement
// in the meantime (Spec 125 D14) cannot pair this request with a newer
// instance. The handler chain is: session guard (this endpoint and
// generation) -> native skills interceptor (when the instance has the native
// surface) -> the instance's transport.
func (s *Server) serveSingleServer(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, "/mcp/s/")
	name = strings.TrimSuffix(name, "/")
	if i := strings.Index(name, "/"); i >= 0 {
		name = name[:i]
	}
	var (
		ep *singleServerEndpoint
		ok bool
	)
	if s.mcpProxy != nil && s.mcpProxy.singleServerAdmits(r.Context(), name) {
		ep, ok = s.mcpProxy.acquireSingleServerEndpoint(name, func(srv *server.MCPServer, gen uint64) *server.StreamableHTTPServer {
			return server.NewStreamableHTTPServer(srv, singleServerStreamableOptions(s.liveConfig, name, gen)...)
		})
	}
	if !ok {
		http.Error(w, `{"error":"Server not found"}`, http.StatusNotFound)
		return
	}
	if hook := s.singleServerAcquired.Load(); hook != nil {
		(*hook)(name)
	}
	ctx := withSingleServerEndpoint(r.Context(), ep)
	if r.Method == http.MethodGet {
		// A stream opened on an endpoint that is retired while it is open (or
		// just before it registered) ends with the retirement.
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(ctx)
		defer cancel()
		go func() {
			select {
			case <-ep.retired:
				cancel()
			case <-ctx.Done():
			}
		}()
	}
	next := s.mcpProxy.resourceSubscriptions(ep.transport, func() bool { return s.mcpProxy.resourceEverExposed(ep.server) })
	if ep.native {
		next = s.mcpProxy.nativeSkillsInterceptor(ep, next)
	}
	next = s.idleSessions.guard(ep.transport, next, nil)
	// The era guard runs after admission and the session check, so an
	// unknown or out-of-scope server still answers 404 (Spec 135 R1a).
	// GH #1968: setLevel's session check, after the endpoint's own.
	next = setLevelSessionGuard(s.knownMCPSession, next)
	singleServerSessionGuard(name, ep.gen, clientFacingEraGuard(next)).ServeHTTP(w, r.WithContext(ctx))
}

// ApplyPolicyBinding applies the Spec 149 policy binding to a credential's
// context (httpapi's optional policyBinder).
func (s *Server) ApplyPolicyBinding(ac *auth.AuthContext) *auth.AuthContext {
	if s == nil || s.runtime == nil {
		return ac
	}
	return s.runtime.ApplyPolicyBinding(ac)
}

// PolicyHealth is the Spec 149 /status policy block.
func (s *Server) PolicyHealth() runtime.PolicyHealth {
	if s == nil || s.runtime == nil {
		return runtime.PolicyHealth{State: runtime.PolicyStateNoPolicy}
	}
	return s.runtime.PolicyHealth()
}
