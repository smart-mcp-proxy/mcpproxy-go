package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/connect"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/diagnostics"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/httpx"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/launch"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/logs"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/management"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/mcplogin"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/oauth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/observability"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/preflight"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/profile"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/registries"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/reqcontext"
	internalRuntime "github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/secret"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/security"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/telemetry"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/transport"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/updatecheck"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/core"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/limiter"
)

const (
	asyncToggleTimeout = 5 * time.Second
	secretTypeKeyring  = "keyring"

	// defaultAPIRequestTimeout bounds an ordinary /api/v1 request.
	defaultAPIRequestTimeout = 60 * time.Second

	// codeExecPath is the one REST route that runs caller-supplied code.
	codeExecPath = "/api/v1/code/exec"

	// codeExecRequestTimeout is the parent deadline for POST /api/v1/code/exec.
	// The handler derives the precise budget from the caller's timeout_ms, but
	// a context only ever shrinks against its parent, so the parent has to
	// cover the longest execution the code_execution tool accepts (600000ms)
	// plus slack for request and response IO. Under the blanket 60s deadline
	// every longer execution was cancelled at 60s regardless of what the
	// caller asked for.
	codeExecRequestTimeout = 630 * time.Second
)

// sseHeartbeatInterval is how often /events sends a keep-alive "ping" frame.
// A var, not a const, so tests can shrink it and observe a session-principal
// refresh landing on a heartbeat tick specifically (Spec 107 FR-005 — the
// refresher runs "before each frame", heartbeats included) without waiting
// out the real interval.
var sseHeartbeatInterval = 30 * time.Second

// longRunningAPIBudgets lists the /api/v1 paths that need more than
// defaultAPIRequestTimeout, keyed by request path.
func longRunningAPIBudgets() map[string]time.Duration {
	return map[string]time.Duration{
		codeExecPath: codeExecRequestTimeout,
	}
}

// apiRequestTimeout builds the /api/v1 request-deadline middleware. Paths
// listed in budgets get their own deadline; everything else gets
// defaultBudget. Each budget's handler chain is built once at setup rather
// than per request.
func apiRequestTimeout(defaultBudget time.Duration, budgets map[string]time.Duration) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		fallback := middleware.Timeout(defaultBudget)(next)
		wrapped := make(map[string]http.Handler, len(budgets))
		for path, budget := range budgets {
			wrapped[path] = middleware.Timeout(budget)(next)
		}
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if handler, ok := wrapped[r.URL.Path]; ok {
				handler.ServeHTTP(w, r)
				return
			}
			fallback.ServeHTTP(w, r)
		})
	}
}

// SetPatchAfterParseHookForTest installs the PATCH /api/v1/servers/{id}
// after-parse seam (Spec 116 T001). Test-only.
func (s *Server) SetPatchAfterParseHookForTest(fn func(serverName string)) {
	s.patchAfterParse = fn
}

// ServerController defines the interface for core server functionality
type ServerController interface {
	IsRunning() bool
	IsReady() bool
	GetListenAddress() string
	GetUpstreamStats() map[string]interface{}
	StartServer(ctx context.Context) error
	StopServer() error
	GetStatus() interface{}
	StatusChannel() <-chan interface{}
	EventsChannel() <-chan internalRuntime.Event
	// SubscribeEvents creates a new per-client event subscription channel.
	// Each SSE client should get its own channel to avoid competing for events.
	SubscribeEvents() chan internalRuntime.Event
	// UnsubscribeEvents closes and removes the subscription channel.
	UnsubscribeEvents(chan internalRuntime.Event)
	// Attention returns the current needs-attention list (Spec 109 FR-001).
	Attention() []contracts.AttentionItem

	// Server management
	GetAllServers() ([]map[string]interface{}, error)
	AddServer(ctx context.Context, serverConfig *config.ServerConfig) error // T001: Add server
	RemoveServer(ctx context.Context, serverName string) error              // T002: Remove server
	UpdateServer(ctx context.Context, serverName string, updates *config.ServerConfig) error
	EnableServer(serverName string, enabled bool) error
	GetToolApprovalStatus(serverName, toolName string) (string, error)
	// RunPreflight evaluates a required-tools preflight against local state
	// only (Spec 098). The core owns the index/storage/stateview wiring; this
	// interface is the only way the REST layer reaches it — same precedent as
	// GetToolApprovalStatus above.
	RunPreflight(ctx context.Context, params preflight.Params) (preflight.Outcome, error)
	// RecordPreflight persists one preflight run synchronously and returns the
	// write error, so the handler can answer 503 when the durable record
	// required by FR-014 could not be written.
	RecordPreflight(rec internalRuntime.PreflightActivity) error
	RestartServer(serverName string) error
	ForceReconnectAllServers(reason string) error
	GetDockerRecoveryStatus() *storage.DockerRecoveryState
	// IsDockerAvailable reports genuine Docker daemon reachability via a real
	// probe (not the synthetic recovery-state value returned when isolation is
	// off). Used by /api/v1/docker/status — see MCP-2478.
	IsDockerAvailable() bool
	QuarantineServer(serverName string, quarantined bool) error
	GetQuarantinedServers() ([]map[string]interface{}, error)
	UnquarantineServer(serverName string) error
	// GetManagementService returns the unified lifecycle/diagnostics service.
	// Typed, not interface{}: handlers must get a compile-time contract rather
	// than re-deriving a method set with ad-hoc assertions that fail at
	// runtime (ARC-04). May be nil before the service is installed.
	GetManagementService() management.Service
	DiscoverServerTools(ctx context.Context, serverName string) error

	// Tools and search
	GetServerTools(serverName string) ([]map[string]interface{}, error)
	SearchTools(query string, limit int) ([]map[string]interface{}, error)
	// SearchToolsScoped is SearchTools filtered to servers inScope admits
	// BEFORE the ranked cut (Spec 107 T075a): the top-`limit` of an exhaustive
	// search filtered to the caller's entitlement, with unfiltered scores.
	SearchToolsScoped(query string, limit int, inScope func(serverName string) bool) ([]map[string]interface{}, error)

	// Logs
	GetServerLogs(serverName string, tail int) ([]contracts.LogEntry, error)

	// Config and OAuth
	ReloadConfiguration() error
	GetConfigPath() string
	GetLogDir() string
	TriggerOAuthLogin(serverName string) error

	// Secrets management
	GetSecretResolver() *secret.Resolver
	// GetCurrentConfig returns the live config snapshot, or nil when none is
	// installed. Typed so apiKeyAuthMiddleware cannot be handed a value it
	// fails to recognise and then wave through unauthenticated (SEC-02).
	GetCurrentConfig() *config.Config
	NotifySecretsChanged(ctx context.Context, operation, secretName string) error

	// Tool call history. The ToolCallScope argument is the caller's server
	// entitlement (nil = unrestricted, #1166 follow-up); it is passed DOWN
	// rather than applied to the result because these reads also report a
	// `total`, and a post-filter would leave the total counting records the
	// page no longer contains.
	GetToolCalls(limit, offset int, scope storage.ToolCallScope) ([]*contracts.ToolCallRecord, int, error)
	GetToolCallByID(id string) (*contracts.ToolCallRecord, error)
	GetServerToolCalls(serverName string, limit int) ([]*contracts.ToolCallRecord, error)
	ReplayToolCall(ctx context.Context, id string, arguments map[string]interface{}) (*contracts.ToolCallRecord, error)
	GetToolCallsBySession(sessionID string, limit, offset int, scope storage.ToolCallScope) ([]*contracts.ToolCallRecord, int, error)

	// Session management. status filters on session status ("active" /
	// "closed"); an empty string means no filter.
	GetRecentSessions(f storage.SessionFilter) ([]*contracts.MCPSession, int, error)
	GetSessionByID(sessionID string) (*contracts.MCPSession, error)

	// Configuration management
	ValidateConfig(cfg *config.Config) ([]config.ValidationError, error)
	ApplyConfig(cfg *config.Config, cfgPath string) (*internalRuntime.ConfigApplyResult, error)
	GetConfig() (*config.Config, error)
	// DefaultInstructions returns the built-in default MCP instructions text
	// (independent of any user-configured custom value), so /api/v1/status can
	// surface it to the Web UI as the instructions placeholder (MCP-2176).
	DefaultInstructions() string

	// Token statistics
	GetTokenSavings() (*contracts.ServerTokenMetrics, error)

	// Tool execution
	CallTool(ctx context.Context, toolName string, arguments map[string]interface{}) (interface{}, error)

	// Registry browsing (Phase 7)
	ListRegistries() ([]interface{}, error)
	// SearchRegistryServers returns the registry's servers plus a cache
	// freshness indicator (spec 070 FR-007). A registry requiring an
	// unconfigured key surfaces as a wrapped registries.ErrRegistryKeyMissing.
	SearchRegistryServers(registryID, tag, query string, limit int) ([]interface{}, *contracts.RegistryCacheInfo, error)
	// RefreshRegistryCache drops a registry's cached server lists (FR-007).
	RefreshRegistryCache(registryID string) (int, error)
	// AddServerFromRegistryRef resolves a registry reference server-side and
	// persists it quarantined (spec 070 keystone). On failure it returns a
	// stable cross-surface error code (*contracts.RegistryAddError) alongside
	// the raw error so the handler can map code → HTTP status.
	AddServerFromRegistryRef(ctx context.Context, registryID, serverID, name string, env map[string]string, enabled *bool) (*config.ServerConfig, *contracts.RegistryAddError, error)
	// AddRegistrySourceRef adds a user-supplied generic registry source
	// (MCP-866), always tagged custom/unverified. On failure it returns a stable
	// cross-surface error code alongside the raw error.
	AddRegistrySourceRef(url, protocol, id, name string) (*config.RegistryEntry, *contracts.RegistryAddError, error)
	// RemoveRegistrySourceRef removes a user-added custom registry source
	// (MCP-1057). Built-ins are refused (registry_shadows_builtin) and an unknown
	// id yields registry_not_found. On failure it returns a stable cross-surface
	// error code alongside the raw error.
	RemoveRegistrySourceRef(id string) (*config.RegistryEntry, *contracts.RegistryAddError, error)
	// EditRegistrySourceRef updates a user-added custom registry source
	// (MCP-1072): name, url, servers-url. Built-ins are refused
	// (registry_shadows_builtin), an unknown id yields registry_not_found, and a
	// non-https url yields invalid_registry_url. On failure it returns a stable
	// cross-surface error code alongside the raw error.
	EditRegistrySourceRef(id, name, url, serversURL string) (*config.RegistryEntry, *contracts.RegistryAddError, error)

	// Version and updates
	GetVersionInfo() *updatecheck.VersionInfo
	RefreshVersionInfo() *updatecheck.VersionInfo
	// RecordUpdateFailure records one desktop auto-update failure occurrence
	// (Spec 095) as the diagnostics code matching stage. It evaluates the
	// telemetry gate and performs the durable increment behind ONE call so the
	// handler cannot observe a gate/record race. recorded=false means the gate
	// was closed at event time (config opt-out, env opt-out, CI, dev build) and
	// nothing was persisted — a deliberate no-op, not a failure.
	RecordUpdateFailure(stage string) (recorded bool, err error)
	// UpdatePolicy reports the effective update policy (Spec 092 FR-015).
	// Separate from GetVersionInfo because that one returns nil BOTH when
	// checking is disabled and when no result exists yet — the tray must be
	// able to tell those apart before deciding whether it may run its own
	// feed check.
	UpdatePolicy() updatecheck.Policy

	// Activity logging (RFC-003)
	ListActivities(filter storage.ActivityFilter) ([]*storage.ActivityRecord, int, error)
	GetActivity(id string) (*storage.ActivityRecord, error)
	StreamActivities(ctx context.Context, filter storage.ActivityFilter) <-chan *storage.ActivityRecord
	// AggregateToolUsage rolls up tool_call activity per (server,tool) since the
	// given time. Backs the global tools page usage columns (spec 050).
	AggregateToolUsage(since time.Time) (map[string]storage.ToolUsageStat, error)
	// UsageSnapshot returns the actor-owned in-memory usage aggregate snapshot
	// (spec 069 A2). The /api/v1/activity/usage endpoint reads it without a
	// full-log scan (SC-005). May be nil before the activity service is ready.
	UsageSnapshot() *internalRuntime.UsageAggregate

	// Tool-level quarantine (Spec 032)
	ListToolApprovals(serverName string) ([]*storage.ToolApprovalRecord, error)
	ApproveTools(serverName string, toolNames []string, approvedBy string) error
	ApproveAllTools(serverName string, approvedBy string) (int, error)
	// ApproveToolsReviewed / ApproveAllToolsReviewed are the review-bound
	// forms (Spec 117 PR-2, #1566): expected maps tool name to the review
	// fingerprint the client showed; nil is an unbound (legacy) request. A
	// mismatch returns *toolreview.StaleToolReviewError and writes nothing.
	ApproveToolsReviewed(serverName string, toolNames []string, expected map[string]string, approvedBy string) (int, error)
	ApproveAllToolsReviewed(serverName string, expected map[string]string, approvedBy string) (int, error)
	// BlockTools / BlockAllTools atomically approve+disable tools (MCP-2198):
	// all-or-nothing so a tool is never left approved+enabled.
	BlockTools(serverName string, toolNames []string, blockedBy string) (int, error)
	BlockAllTools(serverName string, blockedBy string) (int, error)
	GetToolApproval(serverName, toolName string) (*storage.ToolApprovalRecord, error)

	// Skills over MCP (Spec 125, PR-1). Administrator-only reads of the skills
	// catalog and a refresh trigger; nothing here is offered to agents yet.
	SkillsStatus(serverName string) internalRuntime.SkillsServerStatus
	ListSkillRecords(serverName string) ([]*storage.SkillApprovalRecord, error)
	SkillFileText(serverName, skillPath, relPath string, approvedCopy bool) ([]byte, storage.SkillFile, error)
	SkillAvailable(serverName string, rec *storage.SkillApprovalRecord) bool
	// Scoped callers (PR-3): approved copies of available skills only.
	ListAvailableSkills(serverName string) ([]*internalRuntime.AvailableSkill, error)
	// EmitActivitySkillAccess records a scoped caller's read of skills (FR-024).
	EmitActivitySkillAccess(a internalRuntime.SkillAccessActivity)
	AvailableSkillFile(serverName, skillPath, relPath string) ([]byte, storage.SkillFile, *internalRuntime.AvailableSkill, error)
	RefreshServerSkills(ctx context.Context, serverName string) error
	// Spec 125 PR-2: the approval gate. Both are review- and
	// incarnation-bound in the runtime; ctx carries the actor.
	ApproveSkillsReviewedAt(ctx context.Context, serverName string, skillPaths []string, expected map[string]string, approvedBy string, expectedIncarnation int64) (int, error)
	SetSkillsBlockedAt(ctx context.Context, serverName string, skillPaths []string, blocked bool, by string, expectedIncarnation int64) (int, error)

	// Onboarding wizard (Spec 046)
	GetOnboardingState() (*storage.OnboardingState, error)
	SaveOnboardingState(state *storage.OnboardingState) error
	// UpdateOnboardingState runs fn against the current onboarding state and
	// persists it atomically (Spec 109-b, T035): every writer of the record
	// must use this instead of a separate Get+Save pair, so a concurrent
	// writer's field is never dropped.
	UpdateOnboardingState(fn func(*storage.OnboardingState) error) error

	// Activation state (Spec 044) — read-only access used by the v2
	// onboarding wizard's Verify tab to detect whether any MCP client has
	// successfully called this mcpproxy. Returns FirstMCPClientEver and
	// MCPClientsSeenEver from the activation bucket.
	GetActivationFirstMCPClient() (firstEver bool, seen []string)
}

// Server provides HTTP API endpoints with chi router
type Server struct {
	// eventsSince is when this core process started (processStart); upstream
	// events from before it are no evidence about a server's state now
	// (Spec 124, release QA F2). A field so tests can move it.
	eventsSince time.Time
	controller  ServerController
	// patchAfterParse is a Spec 116 test seam (nil in production): it runs in
	// PATCH /api/v1/servers/{id} after the body was parsed and validated.
	patchAfterParse   func(serverName string)
	logger            *zap.SugaredLogger
	httpLogger        *zap.Logger // Separate logger for HTTP requests
	router            *chi.Mux
	observability     *observability.Manager
	tokenStore        TokenStore                      // Agent token CRUD (T022)
	dataDir           string                          // Data directory for HMAC key (T022)
	feedbackSubmitter FeedbackSubmitter               // Feedback submission (Spec 036)
	connectService    *connect.Service                // Client connect/disconnect operations
	clientsService    *internalRuntime.ClientsService // Client credentials and bindings (Spec 108 FR-026)
	// oauthLoginService is the Spec 132 browser-login service (admin REST).
	oauthLoginService *internalRuntime.OAuthLoginService
	// remoteOAuthReset is Spec 145 `mcpproxy oauth remote reset` (FR-025a).
	remoteOAuthReset func() (int, error)
	// remoteOAuthService is the Spec 145 remote browser-login service.
	remoteOAuthService *internalRuntime.RemoteOAuthService
	// credentialsService is the Spec 115 issue/revoke path shared with the
	// MCP `credentials` tool (tokens and custom clients).
	credentialsService *internalRuntime.CredentialsService
	// forgetClientCredential overrides clientsService.Forget in tests only
	// (to inject a revoke failure after a completed disconnect).
	forgetClientCredential func(ctx context.Context, a internalRuntime.Actor, clientID string, disconnected bool) (*internalRuntime.ClientCredentialView, error)
	profilesService        ProfilesAPI        // Profiles service (Spec 108-f FR-034)
	policyService          PolicyAPI          // Policy runtime (Spec 149 slice 3)
	servicesService        ServicesAPI        // Configured helper processes (config "services")
	securityController     SecurityController // Security scanner operations (Spec 039)

	// sensitiveMasker masks detected secrets out of payloads before they are
	// serialised (see maskActivityPayloads, maskEventPayload,
	// maskToolCallRecord). Installed whatever the detection config says —
	// records flagged while detection was on must stay masked after it is
	// turned off. nil only in tests and in embeddings that never call
	// SetSensitiveMasker, where every path degrades to serving what it was
	// given.
	sensitiveMasker *security.Detector

	// patchConfigMu serializes PATCH /api/v1/config's read-merge-apply
	// sequence. The handler reads the live config, deep-merges the client's
	// keys, then applies the FULL merged snapshot — two concurrent PATCHes
	// (say, deep scan from the Security page and a toggle from Settings in
	// another tab) would otherwise both merge from the same snapshot and the
	// later apply would silently drop the earlier one's change.
	patchConfigMu sync.Mutex

	// telemetryRegistry is the Tier 2 counter aggregator (Spec 042). May be
	// nil before SetTelemetryRegistry is called; middlewares use the nil-safe
	// telemetry helpers so the call sites do not need to nil-check.
	telemetryRegistry *telemetry.CounterRegistry

	// telemetryPayloadProvider returns the live telemetry.Service so the
	// /api/v1/telemetry/payload endpoint can render the next heartbeat payload
	// with runtime stats attached. May be nil before SetTelemetryPayloadProvider
	// is called.
	telemetryPayloadProvider func() *telemetry.Service

	// usageCache is the short-TTL read cache for GET /api/v1/activity/usage
	// (Spec 069 FR-005). Keyed by the request's query params; entries expire
	// after the configured usage_cache_ttl so wide-window reads are cheap and
	// staleness is bounded.
	usageCacheMu sync.Mutex
	usageCache   map[string]usageCacheEntry

	// activeProfile is the server-level default active profile surfaced to UI
	// clients (Web UI / tray) via GET/PUT /api/v1/profiles/active (Profiles v2
	// T2). Empty means "all servers". It is a UI-facing default and does not
	// override a live MCP session's set_profile selection.
	activeProfileMu sync.RWMutex
	activeProfile   string

	// preflightWaitSem is the dedicated wait budget for POST /api/v1/preflight
	// (Spec 098 FR-012): a buffered channel used as a non-blocking semaphore, so
	// a flood of waiting preflights degrades to immediate answers instead of
	// queueing. nil (a Server not built by NewServer) reads as "exhausted",
	// which is the safe direction.
	preflightWaitSem chan struct{}
	// preflightPollOverride lowers the 250 ms poll floor. Tests set it; nothing
	// in production does.
	preflightPollOverride time.Duration
	// preflightNowOverride replaces time.Now as the source of the wait start,
	// so tests can observe the exact budget the server computed. Tests set it;
	// nothing in production does.
	preflightNowOverride func() time.Time

	// sessionPrincipalResolver resolves a session cookie or bearer JWT to an
	// AuthContext (Spec 107 US4). nil in the personal build; installed by the
	// server edition via SetSessionPrincipalResolver. See session_principal.go.
	sessionPrincipalResolver SessionPrincipalResolver
}

// usageCacheEntry is one cached usage response with the time it was stored.
//
// It records when the entry was WRITTEN rather than when it expires, because
// usage_cache_ttl is hot-reloadable and the TTL is the documented bound on how
// far the Usage figures may lag the Activity Log (F1, #1046). An absolute
// expiry banked from the old TTL would outlive a lowered one — the operator
// would tighten the bound and the served answer would ignore it.
type usageCacheEntry struct {
	resp   *contracts.UsageAggregateResponse
	stored time.Time
}

// usageCacheMaxEntries bounds the usage cache; on overflow it is cleared
// wholesale (entries are short-lived and the working set is tiny in practice).
const usageCacheMaxEntries = 64

// getUsageCache returns a cached response for key that is still within ttl, or
// nil. Freshness is judged against the ttl passed in — the one in force NOW —
// so a hot-reloaded usage_cache_ttl takes effect on the entries already held.
func (s *Server) getUsageCache(key string, ttl time.Duration) *contracts.UsageAggregateResponse {
	if ttl <= 0 {
		return nil
	}
	s.usageCacheMu.Lock()
	defer s.usageCacheMu.Unlock()
	entry, ok := s.usageCache[key]
	if !ok || time.Since(entry.stored) >= ttl {
		return nil
	}
	return entry.resp
}

// putUsageCache stores resp under key. ttl only gates whether caching happens
// at all; how long the entry stays fresh is decided at read time.
func (s *Server) putUsageCache(key string, resp *contracts.UsageAggregateResponse, ttl time.Duration) {
	if ttl <= 0 {
		return
	}
	s.usageCacheMu.Lock()
	defer s.usageCacheMu.Unlock()
	if s.usageCache == nil || len(s.usageCache) >= usageCacheMaxEntries {
		s.usageCache = make(map[string]usageCacheEntry)
	}
	s.usageCache[key] = usageCacheEntry{resp: resp, stored: time.Now()}
}

// SetTelemetryRegistry attaches the Tier 2 counter registry. Spec 042. Must
// be called before the router serves requests for the surface and REST
// endpoint counters to populate.
func (s *Server) SetTelemetryRegistry(reg *telemetry.CounterRegistry) {
	s.telemetryRegistry = reg
}

// SetTelemetryPayloadProvider attaches a provider that returns the live
// telemetry service. Used by the /api/v1/telemetry/payload endpoint to render
// the next heartbeat payload with runtime stats. Spec 042.
func (s *Server) SetTelemetryPayloadProvider(fn func() *telemetry.Service) {
	s.telemetryPayloadProvider = fn
}

// NewServer creates a new HTTP API server
func NewServer(controller ServerController, logger *zap.SugaredLogger, obs *observability.Manager) *Server {
	// Create HTTP logger for API request logging
	httpLogger, err := logs.CreateHTTPLogger(nil) // Use default config
	if err != nil {
		logger.Warnf("Failed to create HTTP logger: %v", err)
		httpLogger = zap.NewNop() // Use no-op logger as fallback
	}

	s := &Server{
		eventsSince:      processStart,
		controller:       controller,
		logger:           logger,
		httpLogger:       httpLogger,
		router:           chi.NewRouter(),
		observability:    obs,
		preflightWaitSem: make(chan struct{}, preflightWaitSlots),
	}

	s.setupRoutes()
	return s
}

// SetTokenStore configures agent token management on the server.
// This must be called after NewServer and before serving requests
// to enable the /api/v1/tokens endpoints.
func (s *Server) SetTokenStore(store TokenStore, dataDir string) {
	s.tokenStore = store
	s.dataDir = dataDir
}

// SetFeedbackSubmitter configures the feedback submission handler (Spec 036).
func (s *Server) SetFeedbackSubmitter(submitter FeedbackSubmitter) {
	s.feedbackSubmitter = submitter
}

// SetConnectService configures the client connect/disconnect service.
func (s *Server) SetConnectService(svc *connect.Service) {
	s.connectService = svc
	s.wireClientsService()
}

// SetCredentialsService configures the Spec 115 credential lifecycle service
// behind POST/DELETE /api/v1/tokens and POST /api/v1/clients.
func (s *Server) SetCredentialsService(svc *internalRuntime.CredentialsService) {
	s.credentialsService = svc
}

// SetClientsService configures the clients service behind the client
// binding route and the connect credential path (Spec 108).
func (s *Server) SetClientsService(svc *internalRuntime.ClientsService) {
	s.clientsService = svc
	s.wireClientsService()
}

// SetRemoteOAuthReset configures the Spec 145 remote-mode reset (FR-025a).
func (s *Server) SetRemoteOAuthReset(reset func() (int, error)) {
	s.remoteOAuthReset = reset
}

// SetRemoteOAuthService configures the Spec 145 remote browser-login service
// behind the /oauth/remote/clients and /oauth/remote/requests routes.
func (s *Server) SetRemoteOAuthService(svc *internalRuntime.RemoteOAuthService) {
	s.remoteOAuthService = svc
}

// SetOAuthLoginService configures the Spec 132 browser-login service behind the
// /oauth/authorizations routes and the per-login revoke (personal edition).
func (s *Server) SetOAuthLoginService(svc *internalRuntime.OAuthLoginService) {
	s.oauthLoginService = svc
}

// wireClientsService connects the clients service to the REST server's
// on-demand credential observations and, when the connect service is set, to
// the connect port behind the admin-key upgrade (Spec 108-f F11, F22). Either
// setter may run first.
func (s *Server) wireClientsService() {
	if s.clientsService == nil {
		return
	}
	s.clientsService.SetObserver(s.recordCredentialObservation)
	if s.connectService != nil {
		s.clientsService.SetUpgradePort(s.connectService)
	}
}

// SetSensitiveMasker configures the detector used to mask secrets out of
// payloads on their way to a client. Its per-category switches decide what
// counts as a secret; its `enabled` flag does not gate masking (see
// Detector.MaskText). Never calling this leaves payloads unmasked.
func (s *Server) SetSensitiveMasker(detector *security.Detector) {
	s.sensitiveMasker = detector
}

// Router returns the underlying chi.Mux for external route registration.
// This is used by the server edition to mount OAuth routes outside
// the default API key authentication group.
func (s *Server) Router() *chi.Mux {
	return s.router
}

// currentAdminAPIKey returns the currently-configured admin API key, read
// fresh from the controller on every call, or "" when config is unavailable
// (nothing to redact then; apiKeyAuthMiddleware refuses such requests).
//
// SEC-01 gap fix (PR #1350, live-verification follow-up): every
// oauth.LogSafeRequestPath / LogSafeQueryString / LogSafeRequestURL call site
// below passes this so the admin key is redacted by EXACT VALUE wherever it
// appears in a path, query or referer — the one rule that catches it with no
// vendor shape to key on. Reading it fresh (rather than caching it once) means
// a key rotated between requests is covered immediately, with nothing to keep
// in sync; the cost is one more RLock through the controller per log line,
// the same one apiKeyAuthMiddleware already pays for every authenticated
// request. See oauth.redactKnownSecrets for the full false-positive analysis.
func (s *Server) currentAdminAPIKey() string {
	if s.controller == nil {
		return ""
	}
	cfg := s.controller.GetCurrentConfig()
	if cfg == nil {
		return ""
	}
	return cfg.APIKey
}

// apiKeyAuthMiddleware creates middleware for API key authentication.
// Connections from Unix socket/named pipe (tray) are trusted and skip API key validation.
// Supports both global API key (admin) and agent tokens (mcp_agt_ prefix) with scope enforcement.
func (s *Server) apiKeyAuthMiddleware() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// SECURITY: Trust connections from tray (Unix socket/named pipe)
			// These connections are authenticated via OS-level permissions (UID/SID matching)
			source := transport.GetConnectionSource(r.Context())
			if source == transport.ConnectionSourceTray {
				s.logger.Debugw("Tray connection - skipping API key validation",
					zap.String("path", oauth.LogSafeRequestPath(r.URL.Path, s.currentAdminAPIKey())),
					zap.String("remote_addr", r.RemoteAddr),
					zap.String("source", string(source)))
				ctx := auth.WithAuthContext(r.Context(), auth.AdminContext())
				next.ServeHTTP(w, r.WithContext(ctx))
				return
			}

			// SECURITY: no configuration means there is nothing to
			// authenticate against, so the request cannot be authenticated —
			// refuse it. This used to forward the request to the handler
			// ("testing scenario"), which is an unauthenticated REST API for
			// any controller that returns nil here (SEC-02).
			cfg := s.controller.GetCurrentConfig()
			if cfg == nil {
				s.logger.Errorw("Request rejected - configuration unavailable, cannot authenticate",
					zap.String("path", r.URL.Path),
					zap.String("remote_addr", r.RemoteAddr))
				s.writeError(w, r, http.StatusServiceUnavailable, "Configuration not available - cannot authenticate request")
				return
			}

			// SECURITY: API key is REQUIRED for all TCP connections to REST API
			// Empty API key is not allowed - this prevents accidental exposure
			if cfg.APIKey == "" {
				s.logger.Warnw("TCP connection rejected - API key not configured",
					zap.String("path", oauth.LogSafeRequestPath(r.URL.Path, cfg.APIKey)),
					zap.String("remote_addr", r.RemoteAddr))
				s.writeError(w, r, http.StatusUnauthorized, "API key authentication required but not configured. Please set MCPPROXY_API_KEY or configure api_key in config file.")
				return
			}

			s.authenticateWithPrecedence(w, r, next, cfg)
		})
	}
}

// authenticateWithPrecedence implements the FR-001 credential precedence
// (Spec 107, contracts/rest-endpoints.md §8): exactly one credential source
// is evaluated. Presence of a source is header/query MEMBERSHIP
// (r.Header.Values, r.URL.Query().Has), not a non-empty value, so a present
// but WRONG (or empty) X-API-Key, Authorization: Bearer or ?apikey= is a
// terminal 401 and never falls through to a cookie sitting on the same
// request. The mcpproxy_session cookie is consulted only when none of the
// three is present at all.
func (s *Server) authenticateWithPrecedence(w http.ResponseWriter, r *http.Request, next http.Handler, cfg *config.Config) {
	// 1. X-API-Key header (membership, not non-empty value).
	if values := r.Header.Values("X-API-Key"); len(values) > 0 {
		s.authenticateExplicitToken(w, r, next, cfg, values[0])
		return
	}

	// 2. Authorization: Bearer header (membership).
	if values := r.Header.Values("Authorization"); len(values) > 0 {
		s.authenticateBearer(w, r, next, cfg, values[0])
		return
	}

	// 3. ?apikey= query parameter (membership).
	if r.URL.Query().Has("apikey") {
		s.authenticateExplicitToken(w, r, next, cfg, r.URL.Query().Get("apikey"))
		return
	}

	// 4. mcpproxy_session cookie — only reached when none of the above is present.
	if cookie, err := r.Cookie(httpSessionCookieName); err == nil {
		if s.tryInstallSessionPrincipal(w, r, next, auth.CredentialKindCookie, cookie.Value) {
			return
		}
	}

	s.logger.Warnw("TCP connection with missing API key",
		zap.String("path", oauth.LogSafeRequestPath(r.URL.Path, cfg.APIKey)),
		zap.String("remote_addr", r.RemoteAddr))
	s.writeError(w, r, http.StatusUnauthorized, "Invalid or missing API key")
}

// authenticateExplicitToken handles a token presented via X-API-Key or
// ?apikey=: an agent token, the global admin key, or nothing else — these two
// sources never resolve a session principal (only Authorization: Bearer and
// the cookie do).
func (s *Server) authenticateExplicitToken(w http.ResponseWriter, r *http.Request, next http.Handler, cfg *config.Config, token string) {
	if token != "" && s.isLiveOAuthAccessToken(token) {
		s.rejectClientCredentialOnREST(w, r)
		return
	}
	if token != "" && strings.HasPrefix(token, auth.ClientTokenPrefixStr) {
		s.rejectClientCredentialOnREST(w, r)
		return
	}
	if token != "" && strings.HasPrefix(token, auth.TokenPrefixStr) {
		s.handleAgentTokenAuth(w, r, next, cfg.APIKey, token)
		return
	}
	// Timing-safe compare. ConstantTimeEqual also rejects an empty token, so
	// it subsumes the previous `token != ""` guard.
	if auth.ConstantTimeEqual(token, cfg.APIKey) {
		s.logger.Debugw("TCP connection with valid API key",
			zap.String("path", oauth.LogSafeRequestPath(r.URL.Path, cfg.APIKey)),
			zap.String("remote_addr", r.RemoteAddr))
		ctx := auth.WithAuthContext(r.Context(), auth.AdminContext())
		next.ServeHTTP(w, r.WithContext(ctx))
		return
	}
	s.logger.Warnw("TCP connection with invalid API key",
		zap.String("path", oauth.LogSafeRequestPath(r.URL.Path, cfg.APIKey)),
		zap.String("remote_addr", r.RemoteAddr))
	s.writeError(w, r, http.StatusUnauthorized, "Invalid or missing API key")
}

// authenticateBearer handles Authorization: Bearer — an agent token, the
// global admin key, or a user JWT resolved as a session principal
// (kind=bearer_jwt) through the edition hook.
func (s *Server) authenticateBearer(w http.ResponseWriter, r *http.Request, next http.Handler, cfg *config.Config, authHeader string) {
	token := bearerToken(authHeader)

	if token != "" && s.isLiveOAuthAccessToken(token) {
		s.rejectClientCredentialOnREST(w, r)
		return
	}
	if token != "" && strings.HasPrefix(token, auth.ClientTokenPrefixStr) {
		s.rejectClientCredentialOnREST(w, r)
		return
	}
	if token != "" && strings.HasPrefix(token, auth.TokenPrefixStr) {
		s.handleAgentTokenAuth(w, r, next, cfg.APIKey, token)
		return
	}
	// Timing-safe compare. ConstantTimeEqual also rejects an empty token, so
	// it subsumes the previous `token != ""` guard.
	if auth.ConstantTimeEqual(token, cfg.APIKey) {
		s.logger.Debugw("TCP connection with valid API key",
			zap.String("path", oauth.LogSafeRequestPath(r.URL.Path, cfg.APIKey)),
			zap.String("remote_addr", r.RemoteAddr))
		ctx := auth.WithAuthContext(r.Context(), auth.AdminContext())
		next.ServeHTTP(w, r.WithContext(ctx))
		return
	}

	if s.tryInstallSessionPrincipal(w, r, next, auth.CredentialKindBearerJWT, token) {
		return
	}

	s.logger.Warnw("TCP connection with invalid API key",
		zap.String("path", oauth.LogSafeRequestPath(r.URL.Path, cfg.APIKey)),
		zap.String("remote_addr", r.RemoteAddr))
	s.writeError(w, r, http.StatusUnauthorized, "Invalid or missing API key")
}

// isLiveOAuthAccessToken reports whether token is a browser-login access token
// (mcp_oat_) while browser login is on or was used (Spec 132): like a client
// credential it is valid on MCP endpoints only. With the feature off and never
// used the prefix means nothing and the request is handled as before.
func (s *Server) isLiveOAuthAccessToken(token string) bool {
	if !strings.HasPrefix(strings.TrimSpace(token), mcplogin.AccessTokenPrefix) {
		return false
	}
	svc := s.oauthLoginService
	return svc != nil && (svc.Enabled() || svc.EverUsed())
}

// rejectClientCredentialOnREST is the FR-023 refusal: a Spec 108-c client
// credential (kind=client, mcp_cli_ secret prefix) authenticates on MCP
// endpoints only. Recognised by the prefix BEFORE any store lookup — a
// client credential can never read activity, config or other clients over
// REST, even one presented with a malformed or since-revoked record.
func (s *Server) rejectClientCredentialOnREST(w http.ResponseWriter, r *http.Request) {
	s.logger.Warnw("client credential presented on the REST API; refused",
		zap.String("path", r.URL.Path),
		zap.String("remote_addr", r.RemoteAddr))
	s.writeError(w, r, http.StatusForbidden, "client credentials are valid on MCP endpoints only")
}

// handleAgentTokenAuth validates an agent token and sets the appropriate AuthContext.
//
// adminAPIKey is the caller's already-resolved cfg.APIKey (zcode review round
// 1, PR #1350 follow-up): both call sites above already hold cfg, so passing
// it through avoids a second, redundant s.controller.GetCurrentConfig() read
// on every agent-token-authenticated request that currentAdminAPIKey() would
// otherwise perform.
func (s *Server) handleAgentTokenAuth(w http.ResponseWriter, r *http.Request, next http.Handler, adminAPIKey, token string) {
	if s.tokenStore == nil || s.dataDir == "" {
		s.logger.Warnw("Agent token presented but token store not configured",
			zap.String("path", oauth.LogSafeRequestPath(r.URL.Path, adminAPIKey)),
			zap.String("remote_addr", r.RemoteAddr))
		s.writeError(w, r, http.StatusUnauthorized, "Agent tokens are not configured on this server")
		return
	}

	hmacKey, err := auth.GetOrCreateHMACKey(s.dataDir)
	if err != nil {
		s.logger.Errorw("Failed to get HMAC key for agent token validation", zap.Error(err))
		s.writeError(w, r, http.StatusInternalServerError, "Internal server error")
		return
	}

	agentToken, err := s.tokenStore.ValidateAgentToken(token, hmacKey)
	if err != nil {
		s.logger.Warnw("Agent token validation failed",
			zap.String("path", oauth.LogSafeRequestPath(r.URL.Path, adminAPIKey)),
			zap.String("remote_addr", r.RemoteAddr),
			zap.String("error", err.Error()))
		s.writeError(w, r, http.StatusUnauthorized, fmt.Sprintf("Agent token invalid: %s", err.Error()))
		return
	}

	// FR-023, second half ("and by kind after it"): a client credential
	// reached this far only if its secret's prefix went unrecognised above
	// (defence in depth against a future prefix regression) — refuse by
	// KIND too, never dispatching a client credential's request as an
	// ordinary agent token.
	if agentToken.Kind == auth.KindClient {
		s.rejectClientCredentialOnREST(w, r)
		return
	}

	// Update last-used timestamp in background
	go func() {
		if updateErr := s.tokenStore.UpdateAgentTokenLastUsedByHash(agentToken.TokenHash); updateErr != nil {
			s.logger.Warnw("Failed to update agent token last-used timestamp",
				zap.String("name", agentToken.Name),
				zap.Error(updateErr))
		}
	}()

	// Built through the shared constructor so every field the MCP path carries
	// reaches the REST path too — notably ProfilePin, which this path dropped
	// before Spec 098. PREFLIGHT's evaluation scope is token scope ∩ token pin ∩
	// requested profile (preflight.ResolveScope), so a dropped pin silently
	// widened what a pinned token could resolve there.
	//
	// Spec 118 (#1686): the pin is then BOUND into the context's AllowedServers
	// (bindCallerToPin, pin_boundary.go) — grant ∩ the pinned profile's reach,
	// resolved from the live configuration for this one request — so every
	// read door under /api/v1, which answers from auth.CanEnumerateServer,
	// and every grant-as-filter seam see the pinned token's visible set and
	// not the raw "*" a --profile token is minted with. The requested
	// ?profile= stays an ergonomic filter on top (a pinned caller may name only
	// its own pin). The boundary and the ergonomic filters are laid out at the
	// top of scope_subtree.go.
	authCtx := s.bindCallerToPin(agentToken.AuthContext())
	ctx := auth.WithAuthContext(r.Context(), authCtx)

	s.logger.Debugw("Agent token authenticated",
		zap.String("agent_name", agentToken.Name),
		zap.String("token_prefix", agentToken.TokenPrefix),
		zap.String("path", oauth.LogSafeRequestPath(r.URL.Path, adminAPIKey)),
		zap.String("remote_addr", r.RemoteAddr))

	next.ServeHTTP(w, r.WithContext(ctx))
}

// ExtractToken extracts the authentication token from the request.
// It checks (in order): X-API-Key header, Authorization: Bearer header, ?apikey= query param.
// Returns an empty string if no token is found.
func ExtractToken(r *http.Request) string {
	// 1. Check X-API-Key header
	if key := r.Header.Get("X-API-Key"); key != "" {
		return key
	}

	// 2. Check Authorization: Bearer header
	if token := bearerToken(r.Header.Get("Authorization")); token != "" {
		return token
	}

	// 3. Check query parameter (for SSE and Web UI initial load)
	if key := r.URL.Query().Get("apikey"); key != "" {
		return key
	}

	return ""
}

// bearerToken returns the credential from an Authorization header value that
// uses the Bearer scheme, or "" otherwise. The scheme name is matched
// case-insensitively (RFC 7235 §2.1, RFC 6750 §2.1).
func bearerToken(authHeader string) string {
	const scheme = "Bearer "
	if len(authHeader) < len(scheme) || !strings.EqualFold(authHeader[:len(scheme)], scheme) {
		return ""
	}
	return authHeader[len(scheme):]
}

// correlationIDMiddleware injects correlation ID and request source into context
func (s *Server) correlationIDMiddleware() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Generate or retrieve correlation ID
			correlationID := r.Header.Get("X-Correlation-ID")
			if correlationID == "" {
				correlationID = reqcontext.GenerateCorrelationID()
			}

			// Inject correlation ID and request source into context
			ctx := reqcontext.WithCorrelationID(r.Context(), correlationID)
			ctx = reqcontext.WithRequestSource(ctx, reqcontext.SourceRESTAPI)

			// Spec 124 FR-002/FR-003: a REST call has no MCP connection, so
			// its work session is derived from the request. The surface names
			// the client, and the optional run name splits the caller's work.
			ctx = reqcontext.WithClientSurface(ctx, restClientSurface(r))
			ctx = reqcontext.WithRunHeader(ctx, r.Header.Get(reqcontext.RunNameHeader))

			// Add correlation ID to response headers for client tracking
			w.Header().Set("X-Correlation-ID", correlationID)

			// Continue with enriched context
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// ServeHTTP implements http.Handler
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.router.ServeHTTP(w, r)
}

// requireServerOp wraps a mutating /servers handler with the shared
// agent-operation policy (internal/auth). Agent tokens (non-admin) are rejected
// with 403 for any operation on the denylist — the same set the MCP
// upstream_servers / quarantine_security tools deny — so the REST surface can
// never drift from MCP and let an agent perform over HTTP what it cannot over
// MCP (issues #877/#878).
//
// Admin API keys pass, and OS-authenticated socket (tray) connections pass
// because the auth middleware authenticates them as admin. A nil AuthContext
// (the middleware's test/no-config passthrough, unreachable once a real config
// is loaded) also passes — auth.AuthorizeServerOp centralises that decision.
func (s *Server) requireServerOp(op string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		authCtx := auth.AuthContextFromContext(r.Context())
		if !auth.AuthorizeServerOp(authCtx, op) {
			s.writeError(w, r, http.StatusForbidden, "operation requires admin access")
			return
		}
		next(w, r)
	}
}

// trustedProxiesProvider yields the LIVE trusted_proxies list through the
// controller's config (Spec 107 FR-027), evaluated per request.
func (s *Server) trustedProxiesProvider() config.TrustedProxiesProvider {
	return func() []string {
		if s.controller == nil {
			return nil
		}
		if cfg, err := s.controller.GetConfig(); err == nil && cfg != nil {
			return cfg.TrustedProxies
		}
		return nil
	}
}

// trustedHostsProvider yields the LIVE trusted_hosts list through the
// controller's config, evaluated per request so hot-reload takes effect
// without a restart. Same shape as trustedProxiesProvider: the nil guards are
// load-bearing because test controllers return a nil config.
func (s *Server) trustedHostsProvider() func() []string {
	return func() []string {
		if s.controller == nil {
			return nil
		}
		if cfg, err := s.controller.GetConfig(); err == nil && cfg != nil {
			return cfg.TrustedHosts
		}
		return nil
	}
}

// corsMiddleware replaces the former unconditional
// "Access-Control-Allow-Origin: *" (SEC-04). It echoes the request Origin only
// when that origin passes the same allowlist the MCP surface uses
// (httpx.OriginAllowed: loopback on any port, or a host in config
// trusted_hosts) and emits nothing at all otherwise - including when there is
// no Origin header, which is every non-browser client. The embedded Web UI is
// same-origin under /ui/, so nothing legitimate needs the wildcard.
//
// The OPTIONS short-circuit stays ahead of apiKeyAuthMiddleware: browsers
// never send credentials on a preflight, so gating it behind the API key would
// break legitimate cross-origin use.
func (s *Server) corsMiddleware() func(http.Handler) http.Handler {
	trustedHosts := s.trustedHostsProvider()
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Add, never Set: another layer may already have written a Vary
			// and clobbering it would poison shared caches.
			w.Header().Add("Vary", "Origin")

			origin := r.Header.Get("Origin")
			if origin != "" && httpx.OriginAllowed(origin, trustedHosts()) {
				// Echo the concrete origin rather than "*", even when
				// trusted_hosts is ["*"]: a reflected origin is what lets a
				// browser cache the response per origin alongside Vary, and
				// "*" is illegal on a credentialed response. (Reflecting an
				// arbitrary origin is NOT itself a substitute for the
				// allowlist — trusted_hosts ["*"] deliberately disables it.)
				w.Header().Set("Access-Control-Allow-Origin", origin)
				w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
				w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, X-API-Key")
			}

			if r.Method == http.MethodOptions {
				w.WriteHeader(http.StatusOK)
				return
			}

			next.ServeHTTP(w, r)
		})
	}
}

// setupRoutes configures all API routes
func (s *Server) setupRoutes() {
	s.logger.Debug("Setting up HTTP API routes")

	// Observability middleware (if available)
	if s.observability != nil {
		s.router.Use(s.observability.HTTPMiddleware())
		s.logger.Debug("Observability middleware configured")
	}

	// Core middleware
	// Request ID middleware MUST be first to ensure all responses have X-Request-Id header
	s.router.Use(requestIDMiddleware(s.currentAdminAPIKey))
	s.router.Use(RequestIDLoggerMiddleware(s.logger)) // Add request_id to logger context
	s.router.Use(s.httpLoggingMiddleware())           // Custom HTTP API logging
	s.router.Use(middleware.Recoverer)
	s.router.Use(s.correlationIDMiddleware()) // Correlation ID and request source tracking
	s.logger.Debug("Core middleware configured (request ID, logging, recovery, correlation ID)")

	// CORS headers for browser access (SEC-04). Registered with Use so it
	// covers every route on this router, /events included.
	s.router.Use(s.corsMiddleware())

	// Health and readiness endpoints (Kubernetes-compatible with legacy aliases)
	// See healthzHandler() and readyzHandler() for swagger documentation
	livenessHandler := func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	}
	readinessHandler := func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if s.controller.IsReady() {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ready":true}`))
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"ready":false}`))
	}

	// Observability /metrics endpoint (MCP-32). Independent of the health
	// endpoints below: enabling metrics must not change readiness semantics.
	//
	// SEC-07: the exporter is admin-only. It was registered on the bare router,
	// outside the /api/v1 group, so it answered any caller that could reach the
	// listener with fleet-wide tool/server counters and API topology. It now
	// carries the same credential chain as /events (same With() pattern) plus an
	// admin gate, because apiKeyAuthMiddleware alone still admits scope-restricted
	// agent tokens — which must not read fleet-wide aggregates. Scrapers
	// authenticate with the global API key (X-API-Key, or Prometheus'
	// `authorization: {credentials: <api key>}`); the tray keeps its Unix-socket
	// bypass. The health/readiness probes below stay deliberately open.
	if s.observability != nil {
		if metrics := s.observability.Metrics(); metrics != nil {
			tagMetrics := TagRequestMeta(reqcontext.MountAPI, s.trustedProxiesProvider())
			s.router.
				With(tagMetrics, s.apiKeyAuthMiddleware(), s.requireAdminReadMiddleware("Admin credentials required to read metrics")).
				Handle("/metrics", metrics.Handler())
		}
	}

	// Health and readiness endpoints. The observability health manager only
	// takes over when it is actually enabled; otherwise the controller-backed
	// handlers remain authoritative. A config-gated feature (metrics/tracing)
	// must be a no-op for readiness when health is not enabled (MCP-32).
	if s.observability != nil && s.observability.Health() != nil {
		health := s.observability.Health()
		s.router.Get("/healthz", health.HealthzHandler())
		s.router.Get("/readyz", health.ReadyzHandler())
	} else {
		for _, path := range []string{"/livez", "/healthz", "/health"} {
			s.router.Get(path, livenessHandler)
		}
		for _, path := range []string{"/readyz", "/ready"} {
			s.router.Get(path, readinessHandler)
		}
	}

	// Always register /ready as backup endpoint for tray compatibility
	s.router.Get("/ready", readinessHandler)

	// API v1 routes with timeout and authentication middleware
	s.router.Route("/api/v1", func(r chi.Router) {
		// Apply timeout and API key authentication middleware to API routes only.
		// The deadline is per-route: the long-running routes carry their own
		// budget, everything else gets defaultAPIRequestTimeout.
		r.Use(apiRequestTimeout(defaultAPIRequestTimeout, longRunningAPIBudgets()))
		// Spec 107 T050: {ClientIP, Mount: api} for the audit line, with the
		// forwarded IP believed only from a trusted proxy (live list).
		r.Use(TagRequestMeta(reqcontext.MountAPI, s.trustedProxiesProvider()))
		r.Use(s.apiKeyAuthMiddleware())
		// Issue #1698: the authenticated caller rides in the context so the
		// runtime names them on config_change / quarantine_change rows.
		r.Use(s.actorContextMiddleware())
		// Spec 042: Tier 2 telemetry middlewares. Both fetch the registry via
		// a closure so the registry can be installed after route setup.
		r.Use(SurfaceClassifierMiddleware(func() *telemetry.CounterRegistry { return s.telemetryRegistry }))
		r.Use(RESTEndpointHistogramMiddleware(func() *telemetry.CounterRegistry { return s.telemetryRegistry }))
		// Spec 149 FR-038: optional If-Match and policy_revision on the Spec 108
		// profile and binding doors.
		r.Use(s.policyRevisionMiddleware)

		// Status endpoint
		r.Get("/status", s.handleGetStatus)

		// Info endpoint (server version, web UI URL, etc.)
		r.Get("/info", s.handleGetInfo)

		// Routing mode endpoint
		r.Get("/routing", s.handleGetRouting)
		s.registerClientRoutes(r)

		s.registerServiceRoutes(r)

		// Profiles (Profiles v2 T2) — list + default active get/set for UI surfaces
		r.Get("/profiles", s.handleListProfiles)
		// Spec 108-f: profile CRUD, rename, try, effective tools and the access
		// explainer, in BOTH editions (profiles are admin-owned config in either).
		// The static /profiles/active and /profiles/try routes win over {name}.
		// guarded: BindingGuardDelta (FR-008a) - every write goes through the
		// profiles service, whose MutateConfig runs the guard over the whole
		// candidate state before anything is written.
		r.Post("/profiles", s.requireServerOp(auth.ServerOpConfigWrite, s.handleCreateProfile))
		// exempt: nothing is written (a draft is searched against the index).
		r.Post("/profiles/try", s.requireServerOp(auth.ServerOpConfigWrite, s.handleTryProfile))
		r.Get("/profiles/active", s.handleGetActiveProfile)
		r.Get("/profiles/{name}", s.handleGetProfile)
		r.Put("/profiles/{name}", s.requireServerOp(auth.ServerOpConfigWrite, s.handleUpdateProfile))         // guarded: MutateConfig
		r.Delete("/profiles/{name}", s.requireServerOp(auth.ServerOpConfigWrite, s.handleDeleteProfile))      // guarded: MutateConfig
		r.Post("/profiles/{name}/rename", s.requireServerOp(auth.ServerOpConfigWrite, s.handleRenameProfile)) // guarded: MutateConfig
		r.Get("/profiles/{name}/effective-tools", s.handleProfileEffectiveTools)
		r.Get("/access/explain", s.requireServerOp(auth.ServerOpConfigWrite, s.handleAccessExplain))
		r.Get("/access/suggest", s.requireServerOp(auth.ServerOpConfigWrite, s.handleAccessSuggest)) // read-only: applies nothing
		// #1166 round 11: the ONLY mutating route in this group, and it was
		// ungated. The active profile is server-level shared state — it decides
		// which servers the Web UI and the tray render — so a READ-scoped agent
		// token could reshape the operator's view. Same gate as every other
		// config-level write.
		r.Put("/profiles/active", s.requireServerOp(auth.ServerOpConfigWrite, s.handleSetActiveProfile))

		// Spec 149 slice 3: the policy document, revisions and proposals.
		s.registerPolicyRoutes(r)

		// Needs-attention list (Spec 109 FR-001): filtered per caller class,
		// same rule as /servers (contracts/rest-api.md#attention).
		r.Get("/attention", s.handleGetAttention)

		// Server management
		r.Get("/servers", s.handleGetServers)
		// Mutating server routes are agent-token-gated via the shared policy
		// (issues #877/#878) so an agent cannot do over REST what the MCP
		// upstream_servers denylist blocks.
		r.Post("/servers", s.requireServerOp(auth.ServerOpAdd, s.handleAddServer))                     // T001: Add server
		r.Post("/servers/import", s.requireServerOp(auth.ServerOpAdd, s.handleImportServers))          // Import from file upload
		r.Post("/servers/import/json", s.requireServerOp(auth.ServerOpAdd, s.handleImportServersJSON)) // Import from JSON/TOML content
		r.Get("/servers/import/paths", s.handleGetCanonicalConfigPaths)                                // Get canonical config paths
		r.Get("/review", s.handleGetReviewQueue)
		r.Post("/servers/import/path", s.requireServerOp(auth.ServerOpAdd, s.handleImportFromPath)) // Import from file path
		r.Post("/servers/reconnect", s.requireServerOp(auth.ServerOpRestart, s.handleForceReconnectServers))
		// T076-T077: Bulk operation routes
		r.Post("/servers/restart_all", s.requireServerOp(auth.ServerOpRestart, s.handleRestartAll))
		r.Post("/servers/enable_all", s.requireServerOp(auth.ServerOpEnable, s.handleEnableAll))
		r.Post("/servers/disable_all", s.requireServerOp(auth.ServerOpDisable, s.handleDisableAll))
		r.Route("/servers/{id}", func(r chi.Router) {
			// chi routes on RawPath, so the {id} param arrives percent-encoded.
			// Official modelcontextprotocol/registry v0.1 ids are namespace/name,
			// so the slash reaches handlers as %2F. Decode it once here so every
			// /servers/{id}/* sub-resource handler (tools, logs, restart, approve,
			// scan, …) does its exact-match server lookup against the real name
			// rather than 404ing on the encoded literal (MCP-1118, same class as
			// MCP-1056). Centralising the decode also prevents new sub-resource
			// routes from silently reintroducing the gap.
			r.Use(decodeServerIDParam)
			// #1166 follow-up: ONE scope gate for the whole subtree, so a new
			// sub-resource inherits it instead of shipping open. Registered
			// after decodeServerIDParam so it sees the decoded name. For a
			// scoped caller an unentitled server and an absent one are the same
			// 404; admins are unaffected. See scopedServerSubtree.
			r.Use(s.scopedServerSubtree)
			// Mutating per-server routes carry the shared agent-token gate
			// (issues #877/#878).
			r.Patch("/", s.requireServerOp(auth.ServerOpPatch, s.handlePatchServer))                                   // Partial update server config
			r.Delete("/", s.requireServerOp(auth.ServerOpRemove, s.handleRemoveServer))                                // T002: Remove server
			r.Post("/config-to-secret", s.requireServerOp(auth.ServerOpConfigToSecret, s.handleConvertConfigToSecret)) // Move a header / env value into OS keyring
			r.Post("/rename", s.requireServerOp(auth.ServerOpRename, s.handleRenameServer))
			r.Post("/enable", s.requireServerOp(auth.ServerOpEnable, s.handleEnableServer))
			r.Post("/disable", s.requireServerOp(auth.ServerOpDisable, s.handleDisableServer))
			r.Post("/restart", s.requireServerOp(auth.ServerOpRestart, s.handleRestartServer))
			r.Post("/login", s.requireServerOp(auth.ServerOpLogin, s.handleServerLogin))
			r.Post("/logout", s.requireServerOp(auth.ServerOpLogout, s.handleServerLogout))
			r.Post("/quarantine", s.requireServerOp(auth.ServerOpQuarantine, s.handleQuarantineServer))
			r.Post("/unquarantine", s.requireServerOp(auth.ServerOpUnquarantine, s.handleUnquarantineServer))
			r.Post("/discover-tools", s.requireServerOp(auth.ServerOpDiscoverTools, s.handleDiscoverServerTools))
			// Alias of discover-tools named for the upstream_servers 'refresh'
			// operation (issue #873): pure rediscover + reindex, no state change.
			r.Post("/refresh", s.requireServerOp(auth.ServerOpRefresh, s.handleRefreshServer))
			r.Get("/tools", s.handleGetServerTools)
			// Spec 125 PR-1: skills catalog, administrator-only.
			r.Get("/skills", s.handleGetServerSkills)
			r.Get("/skills/content", s.handleGetServerSkillContent)
			r.Post("/skills/refresh", s.handleRefreshServerSkills)
			// Spec 125 PR-2: the approval gate, administrator-only.
			r.Post("/skills/approve", s.handleApproveServerSkills)
			r.Post("/skills/block", s.handleBlockServerSkills)
			r.Post("/skills/unblock", s.handleUnblockServerSkills)
			// Spec 146: reviewed upstream instructions, administrator-only.
			r.Get("/instructions", s.handleGetServerInstructions)
			r.Post("/instructions/approve", s.handleApproveServerInstructions)
			r.Post("/instructions/block", s.handleBlockServerInstructions)
			r.Post("/instructions/unblock", s.handleUnblockServerInstructions)
			r.Get("/review", s.handleGetServerReview)
			r.Get("/logs", s.handleGetServerLogs)
			// Spec 044: per-server diagnostics with stable error_code.
			r.Get("/diagnostics", s.handleGetServerDiagnostics)
			r.Get("/tool-calls", s.handleGetServerToolCalls)

			// Tool-level quarantine (Spec 032). Approving/blocking a tool is a
			// security-state mutation the MCP quarantine_security tool denies to
			// agents; gate the REST twins the same way (issue #878 class).
			r.Post("/tools/approve", s.requireServerOp(auth.ServerOpApproveTools, s.handleApproveTools))
			// Atomic block = approve+disable (MCP-2198). Server-side so the
			// pair is all-or-nothing — a tool is never left approved+enabled.
			r.Post("/tools/block", s.requireServerOp(auth.ServerOpBlockTools, s.handleBlockTools))
			r.Post("/tools/{tool}/enabled", s.handleSetToolEnabled)
			// Bulk per-tool enable/disable. Mirrors /servers/enable_all
			// + /servers/disable_all but scoped to a single server's tools.
			r.Post("/tools/enable_all", s.handleSetAllToolsEnabled(true))
			r.Post("/tools/disable_all", s.handleSetAllToolsEnabled(false))
			r.Get("/tools/{tool}/diff", s.handleGetToolDiff)
			r.Get("/tools/export", s.handleExportToolDescriptions)

			// Security scanner scan/approval routes (Spec 039). Scan start/cancel
			// and security approve/reject mutate a server's scan/approval state,
			// so they carry the same agent-token gate (issue #878 class).
			r.Post("/scan", s.requireServerOp(auth.ServerOpScan, s.handleStartScan))
			r.Get("/scan/status", s.handleGetScanStatus)
			r.Get("/scan/report", s.handleGetScanReport)
			r.Post("/scan/cancel", s.requireServerOp(auth.ServerOpScan, s.handleCancelScan))
			r.Get("/scan/files", s.handleGetScanFiles)
			r.Post("/security/approve", s.requireServerOp(auth.ServerOpSecurityApprove, s.handleSecurityApprove))
			r.Post("/security/reject", s.requireServerOp(auth.ServerOpSecurityReject, s.handleSecurityReject))
			r.Get("/integrity", s.handleCheckIntegrity)
		})

		// Search
		r.Get("/index/search", s.handleSearchTools)

		// Global tools overview — every tool across all servers (spec 050, issue #437)
		r.Get("/tools", s.handleGetGlobalTools)

		// Docker recovery status
		r.Get("/docker/status", s.handleGetDockerStatus)

		// Secrets management. Writing/deleting/migrating keyring entries mutates
		// upstream credentials and restarts affected servers, so mutating routes
		// are agent-token-gated (issue #878 class); reads stay open.
		r.Route("/secrets", func(r chi.Router) {
			r.Get("/refs", s.handleGetSecretRefs)
			r.Get("/config", s.handleGetConfigSecrets)
			r.Post("/migrate", s.requireServerOp(auth.ServerOpSecretWrite, s.handleMigrateSecrets))
			r.Post("/", s.requireServerOp(auth.ServerOpSecretWrite, s.handleSetSecret))
			r.Delete("/{name}", s.requireServerOp(auth.ServerOpSecretWrite, s.handleDeleteSecret))
		})

		// Diagnostics
		r.Get("/diagnostics", s.handleGetDiagnostics)
		r.Get("/doctor", s.handleGetDiagnostics) // Alias for consistency with CLI command
		// Spec 044: per-server diagnostics + fix invocation. Fixers execute
		// administrative actions (OAuth reauth, scanner disable, config
		// migration), so invocation is admin-only.
		r.Post("/diagnostics/fix", s.requireServerOp(auth.ServerOpDiagnosticsFix, s.handleInvokeFix))

		// Telemetry payload preview (Spec 042) — renders the next heartbeat
		// payload with runtime stats attached. No network call is made.
		r.Get("/telemetry/payload", s.handleGetTelemetryPayload)

		// Update-failure recording (Spec 095) — the tray posts one closed-enum
		// stage per terminal update-session failure. Strictly validated; the
		// telemetry gate is evaluated by the controller at event time.
		r.Post("/telemetry/update-failure", s.handleRecordUpdateFailure)

		// Token statistics
		r.Get("/stats/tokens", s.handleGetTokenStats)

		// Tool call history
		r.Get("/tool-calls", s.handleGetToolCalls)
		r.Get("/tool-calls/{id}", s.handleGetToolCallDetail)
		r.Post("/tool-calls/{id}/replay", s.handleReplayToolCall)

		// Session management
		r.Get("/sessions", s.handleGetSessions)
		r.Get("/sessions/{id}", s.handleGetSessionDetail)

		// Spec 124: work sessions and their failure timeline. Scoped, unlike
		// /sessions above: the caller sees its own sessions, narrowed to the
		// servers in its reach.
		r.Get("/work-sessions", s.handleListWorkSessions)
		r.Get("/work-sessions/{id}", s.handleGetWorkSession)
		r.Get("/work-sessions/{id}/timeline", s.handleWorkSessionTimeline)

		// Tool execution
		r.Post("/tools/call", s.handleCallTool)

		// Required-tools preflight (Spec 098). POST because the check takes a
		// body, but it is strictly read-only — zero upstream I/O, zero runtime
		// mutation — so it carries no requireServerOp gate and agent tokens may
		// call it (they get the scope-silenced disclosure tier).
		r.Post("/preflight", s.handlePreflight)

		// Code execution endpoint (for CLI client mode)
		r.Post("/code/exec", NewCodeExecHandler(s.controller, s.logger).ServeHTTP)

		// Stored scripts (Spec 097). Read-only by design: scripts are authored
		// in the filesystem, never through the API.
		r.Get("/code/scripts", s.handleListScripts)

		// Configuration management. Applying/patching config can add, remove,
		// enable, disable or quarantine upstream servers (mcpServers), so these
		// mutating routes carry the agent-token gate too — otherwise an agent
		// bypasses the /servers gate by rewriting config wholesale (issue #878).
		// validate is read-only (no state change) and stays open.
		r.Get("/config", s.handleGetConfig)
		r.Post("/config/validate", s.handleValidateConfig)
		r.Post("/config/apply", s.requireServerOp(auth.ServerOpConfigWrite, s.handleApplyConfig))
		r.Patch("/config", s.requireServerOp(auth.ServerOpConfigWrite, s.handlePatchConfig))
		r.Patch("/config/docker-isolation", s.requireServerOp(auth.ServerOpConfigWrite, s.handlePatchDockerIsolation))

		// Registry browsing (Phase 7). Browsing (GET) stays open; mutating a
		// registry source or adding a server from a registry is admin-only
		// (the latter mirrors the MCP 'add_from_registry' denial).
		r.Get("/registries", s.handleListRegistries)
		r.Post("/registries", s.requireServerOp(auth.ServerOpConfigWrite, s.handleAddRegistrySource))           // MCP-866 user-added registry source
		r.Put("/registries/{id}", s.requireServerOp(auth.ServerOpConfigWrite, s.handleEditRegistrySource))      // MCP-1072 edit user-added source
		r.Delete("/registries/{id}", s.requireServerOp(auth.ServerOpConfigWrite, s.handleRemoveRegistrySource)) // MCP-1057 remove user-added source
		r.Get("/registries/{id}/servers", s.handleSearchRegistryServers)
		r.Post("/registries/{id}/refresh", s.handleRefreshRegistryCache)                                                            // spec 070 FR-007
		r.Post("/registries/{id}/servers/{serverId}/add", s.requireServerOp(auth.ServerOpAddFromRegistry, s.handleAddFromRegistry)) // spec 070 keystone add

		// Catalog (Spec 109 FR-060): source-agnostic, ranked search across
		// every enabled registry. Open like GET /registries/{id}/servers —
		// "added" is the only field filtered per caller scope (FR-007).
		r.Get("/catalog/search", s.handleCatalogSearch)

		// Activity logging (RFC-003)
		r.Get("/activity", s.handleListActivity)
		r.Get("/activity/summary", s.handleActivitySummary)
		r.Get("/activity/usage", s.handleActivityUsage)
		r.Get("/activity/export", s.handleExportActivity)
		r.Get("/activity/{id}", s.handleGetActivityDetail)

		// Annotation coverage (Spec 035)
		r.Get("/annotations/coverage", s.handleAnnotationCoverage)

		// Agent token management (Spec 028)
		r.Route("/tokens", func(r chi.Router) {
			r.Post("/", s.handleCreateToken)
			r.Get("/", s.handleListTokens)
			r.Route("/{name}", func(r chi.Router) {
				r.Get("/", s.handleGetToken)
				r.Delete("/", s.handleRevokeToken)
				r.Delete("/permanent", s.handleDeleteToken)
				r.Post("/regenerate", s.handleRegenerateToken)
			})
		})

		// Feedback submission (Spec 036)
		r.With(s.requireAdminReadMiddleware("Admin credentials required to submit feedback")).Post("/feedback", s.handleFeedback)

		// Client connect/disconnect. Config reads disclose local paths and
		// connection state; writes can modify user-owned client files or embed
		// credentials. All reads and writes require administrator access.
		connectRead := s.requireAdminReadMiddleware("Admin credentials required to read client connection status")
		r.With(connectRead).Get("/connect", s.handleGetConnectStatus)
		r.With(connectRead).Get("/connect/{client}", s.handleGetConnectClientStatus)
		r.With(connectRead).Get("/connect/{client}/preview", s.handleConnectClientPreview)
		r.Post("/connect/{client}", s.requireServerOp(auth.ServerOpConfigWrite, s.handleConnectClient))
		r.Post("/connect/{client}/undo", s.requireServerOp(auth.ServerOpConfigWrite, s.handleUndoConnectClient))
		r.Delete("/connect/{client}", s.requireServerOp(auth.ServerOpConfigWrite, s.handleDisconnectClient))

		// Onboarding wizard (Spec 046)
		r.Get("/onboarding/state", s.handleGetOnboardingState)
		r.Post("/onboarding/mark", s.handleMarkOnboardingState)

		// Security scanner management routes (Spec 039). Installing/removing/
		// configuring scanners and batch scans mutate security state, so the
		// mutating routes are agent-token-gated; reads (list/status/overview/
		// queue/history) stay open.
		r.Route("/security", func(r chi.Router) {
			r.Get("/scanners", s.handleListScanners)
			r.Post("/scanners/{id}/enable", s.requireServerOp(auth.ServerOpScan, s.handleInstallScanner))
			r.Post("/scanners/{id}/disable", s.requireServerOp(auth.ServerOpScan, s.handleRemoveScanner))
			r.Put("/scanners/{id}/config", s.requireServerOp(auth.ServerOpScan, s.handleConfigureScanner))
			r.Get("/scanners/{id}/status", s.handleGetScannerStatus)
			r.Get("/overview", s.handleSecurityOverview)

			// Spec 101 TPA signature bundle. Status and history are admin-read;
			// the mutations (a rollback overrides the downgrade watermark) are
			// refused to agent tokens.
			r.Get("/bundle", s.handleGetSecurityBundle)
			r.Get("/bundle/history", s.handleGetSecurityBundleHistory)
			r.Post("/bundle/rollback", s.requireServerOp(auth.ServerOpBundleManage, s.handleRollbackSecurityBundle))
			r.Post("/bundle/unpin", s.requireServerOp(auth.ServerOpBundleManage, s.handleUnpinSecurityBundle))
			r.Post("/bundle/reload", s.requireServerOp(auth.ServerOpBundleManage, s.handleReloadSecurityBundle))
			r.Post("/bundle/refresh", s.requireServerOp(auth.ServerOpBundleManage, s.handleRefreshSecurityBundle))

			// Legacy routes (backwards compatibility)
			r.Post("/scanners/install", s.requireServerOp(auth.ServerOpScan, s.handleInstallScanner))
			r.Delete("/scanners/{id}", s.requireServerOp(auth.ServerOpScan, s.handleRemoveScanner))

			// Batch scan operations
			r.Post("/scan-all", s.requireServerOp(auth.ServerOpScan, s.handleScanAll))
			r.Get("/queue", s.handleGetQueueProgress)
			r.Post("/cancel-all", s.requireServerOp(auth.ServerOpScan, s.handleCancelAllScans))

			// Scan history
			r.Get("/scans", s.handleListScanHistory)
			r.Get("/scans/{jobId}/report", s.handleGetScanReportByJobID)
		})
	})

	// SSE events (protected by API key) - support both GET and HEAD
	tagEvents := TagRequestMeta(reqcontext.MountAPI, s.trustedProxiesProvider())
	s.router.With(tagEvents, s.apiKeyAuthMiddleware()).Method("GET", "/events", http.HandlerFunc(s.handleSSEEvents))
	s.router.With(tagEvents, s.apiKeyAuthMiddleware()).Method("HEAD", "/events", http.HandlerFunc(s.handleSSEEvents))

	// Note: Swagger UI is mounted directly on the main mux (not via HTTP API server)
	// See internal/server/server.go for swagger handler registration

	s.logger.Debugw("HTTP API routes setup completed",
		"api_routes", "/api/v1/*",
		"sse_route", "/events",
		"health_routes", "/healthz,/readyz,/livez,/ready")
}

// httpLoggingMiddleware creates custom HTTP request logging middleware
func (s *Server) httpLoggingMiddleware() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()

			// Create a response writer wrapper to capture status code
			ww := &responseWriter{ResponseWriter: w, statusCode: 200}

			// Process request
			next.ServeHTTP(ww, r)

			duration := time.Since(start)

			// Log request details to http.log.
			//
			// SEC-01: `query` and `referer` both carry `?apikey=` — it is an
			// accepted credential source (see resolveAuth), the Web UI's SSE
			// stream and the tray client send the ROOT admin key that way, and
			// the Web UI is opened as /ui/?apikey=<KEY> so same-origin
			// subresource requests put it in the Referer too. Unredacted, this
			// line wrote the admin credential to disk on every request. The
			// renderers are internal/oauth's — one rule for every log sink.
			//
			// SEC-01 follow-up (PR #1350): the admin key has no vendor shape and
			// is bare hex, so neither the name rule nor the value-shaped detector
			// those renderers otherwise run can catch it as a raw PATH segment
			// (`/api/v1/status/<key>`) or a Referer fragment with no `apikey=`
			// wrapper. currentAdminAPIKey() gives each renderer the live secret so
			// it is caught by EXACT VALUE wherever it lands, on top of the
			// existing name/shape rules. One controller read per request line.
			adminKey := s.currentAdminAPIKey()
			s.httpLogger.Info("HTTP API Request",
				zap.String("method", r.Method),
				zap.String("path", oauth.LogSafeRequestPath(r.URL.Path, adminKey)),
				zap.String("query", oauth.LogSafeQueryString(r.URL.RawQuery, adminKey)),
				zap.String("remote_addr", r.RemoteAddr),
				zap.String("user_agent", r.UserAgent()),
				zap.Int("status", ww.statusCode),
				zap.Duration("duration", duration),
				zap.String("referer", oauth.LogSafeRequestURL(r.Referer(), adminKey)),
				zap.Int64("content_length", r.ContentLength),
			)
		})
	}
}

// responseWriter wraps http.ResponseWriter to capture status code
type responseWriter struct {
	http.ResponseWriter
	statusCode int
}

func (rw *responseWriter) WriteHeader(code int) {
	rw.statusCode = code
	rw.ResponseWriter.WriteHeader(code)
}

// Flush implements http.Flusher interface by delegating to the underlying ResponseWriter
func (rw *responseWriter) Flush() {
	if flusher, ok := rw.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

// Health and readiness documentation handlers (for swagger generation only)
// The actual handlers are registered in setupRoutes() and may come from observability package

// healthzHandler godoc
// @Summary      Get health status
// @Description  Get comprehensive health status including all component health (Kubernetes-compatible liveness probe)
// @Tags         health
// @Produce      json
// @Success      200 {object} observability.HealthResponse "Service is healthy"
// @Failure      503 {object} observability.HealthResponse "Service is unhealthy"
// @Router       /healthz [get]
func _healthzHandler() {} //nolint:unused // swagger documentation stub

// readyzHandler godoc
// @Summary      Get readiness status
// @Description  Get readiness status including all component readiness checks (Kubernetes-compatible readiness probe)
// @Tags         health
// @Produce      json
// @Success      200 {object} observability.ReadinessResponse "Service is ready"
// @Failure      503 {object} observability.ReadinessResponse "Service is not ready"
// @Router       /readyz [get]
func _readyzHandler() {} //nolint:unused // swagger documentation stub

// JSON response helpers

func (s *Server) writeJSON(w http.ResponseWriter, status int, data interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(data); err != nil {
		s.logger.Errorw("Failed to encode JSON response", "error", err)
	}
}

// writeError writes an error response including request_id from the request context
// T014: Updated signature to include request for request_id extraction
func (s *Server) writeError(w http.ResponseWriter, r *http.Request, status int, message string) {
	requestID := reqcontext.GetRequestID(r.Context())
	s.writeJSON(w, status, contracts.NewErrorResponseWithRequestID(message, requestID))
}

// writeToolBlocked answers a refused dispatch with 403: the refusal text and,
// when a policy rule decided, its machine-readable body (Spec 149).
func (s *Server) writeToolBlocked(w http.ResponseWriter, r *http.Request, refusal *profile.ToolBlockedError) {
	resp := contracts.NewErrorResponseWithRequestID(refusal.Error(), reqcontext.GetRequestID(r.Context()))
	if len(refusal.Policy) > 0 {
		resp.Policy = refusal.Policy
	}
	s.writeJSON(w, http.StatusForbidden, resp)
}

// getRequestLogger returns a logger with request_id attached, or falls back to the server logger
// T019: Helper for request-scoped logging
func (s *Server) getRequestLogger(r *http.Request) *zap.SugaredLogger {
	if r == nil {
		return s.logger
	}
	if logger := GetLogger(r.Context()); logger != nil {
		return logger
	}
	return s.logger
}

func (s *Server) writeSuccess(w http.ResponseWriter, data interface{}) {
	s.writeJSON(w, http.StatusOK, contracts.NewSuccessResponse(data))
}

// API v1 handlers

// handleGetStatus godoc
// @Summary Get server status
// @Description Get comprehensive server status including running state, listen address, upstream statistics, and timestamp. For a scoped caller (an agent token; for a profile-pinned token, its allowed_servers intersected with the pin) upstream_stats lists only the servers it may enumerate and every counter is recomputed over them.
// @Description telemetry (admin only): effective telemetry state {enabled, source: env|config|default, disabled_by}
// @Tags status
// @Produce json
// @Security ApiKeyAuth
// @Security ApiKeyQuery
// @Success 200 {object} contracts.SuccessResponse "Server status information"
// @Failure 500 {object} contracts.ErrorResponse "Internal server error"
// @Router /api/v1/status [get]
func (s *Server) handleGetStatus(w http.ResponseWriter, r *http.Request) {
	// Get routing mode from config
	routingMode := config.RoutingModeRetrieveTools
	// …and the data directory, which is where the tray's autostart sidecar
	// lives. It is not always ~/.mcpproxy — MCPPROXY_HOME relocates the whole
	// instance root, tray and core together (GH #936).
	autostartDataDir := ""
	var runningCfg *config.Config
	if cfg, err := s.controller.GetConfig(); err == nil && cfg != nil {
		runningCfg = cfg
		if cfg.RoutingMode != "" {
			routingMode = cfg.RoutingMode
		}
		autostartDataDir = cfg.DataDir
	}
	// Same source of truth as /api/v1/routing: what /mcp actually bound, not
	// what the config now says. Two surfaces reporting "the routing mode" must
	// not be able to disagree.
	routingMode = s.servedRoutingMode(routingMode)

	// One traversal, used for both the top-level field and the nested snapshot,
	// so the two cannot disagree and the O(servers) walk happens once (#1084).
	//
	// #1166: `upstream_stats.servers` is keyed by every server name, so this
	// route was a complete inventory enumeration on the single most-polled
	// door. Scope it once, here, and BOTH the top-level field and the nested
	// snapshot narrow together — the #1084 single-traversal property is what
	// makes one filter enough.
	liveUpstreamStats := filterUpstreamStatsServers(r.Context(), s.controller.GetUpstreamStats())

	response := map[string]interface{}{
		"running":        s.controller.IsRunning(),
		"edition":        editionValue,
		"listen_addr":    s.controller.GetListenAddress(),
		"upstream_stats": liveUpstreamStats,
		"status":         withLiveUpstreamStats(r.Context(), s.controller.GetStatus(), liveUpstreamStats),
		"routing_mode":   routingMode,
		"timestamp":      time.Now().Unix(),
		// Unix seconds at which this core process started, so a UI can render a
		// real uptime instead of guessing from when its own page loaded (F36).
		"started_at": processStart.Unix(),
		// MCP-2176: built-in default MCP instructions. The Web UI renders this
		// as the instructions textarea placeholder so the displayed default
		// never drifts from the backend's resolveInstructions("") value. Always
		// the built-in default, never the user's current custom value.
		"default_instructions": s.controller.DefaultInstructions(),
	}
	// Spec 149: the policy block. The file path and error text are local
	// administration detail: scoped callers get the state and revision only.
	if ph, ok := s.controller.(policyHealthProvider); ok {
		h := ph.PolicyHealth()
		if ac := auth.AuthContextFromContext(r.Context()); ac != nil && !ac.IsAdmin() {
			h = internalRuntime.PolicyHealth{State: h.State, Revision: h.Revision}
		}
		response["policy"] = h
	}

	// Spec 044 (FR-018): expose process-level env_kind + env_markers so the
	// tray and CLI can surface the classifier verdict without waiting for the
	// next heartbeat. DetectEnvKindOnce is cached, so repeated calls are free.
	envKind, envMarkers := telemetry.DetectEnvKindOnce()
	response["env_kind"] = string(envKind)
	response["env_markers"] = envMarkers

	// Spec 044 (T041): expose the activation funnel snapshot alongside
	// env_kind. Read-only — mutation happens on MCP/connect events, never
	// through this endpoint. nil when the telemetry service (or activation
	// store) is not wired (e.g. very early startup).
	//
	// #1166 round 11: OMITTED for a scoped caller. /status stays open to an
	// agent token because it is a liveness surface agents legitimately poll —
	// but this block is pure operator plane and has no per-server part to
	// project. mcp_clients_seen_ever is the operator's entire MCP-client
	// inventory, the same class /sessions and /onboarding/state answer 403 for;
	// retrieve_tools_calls_24h and configured_ide_count are exact
	// deployment-wide counters, the count-oracle shape this very route already
	// removed from upstream_stats.total_servers. Withholding the key rather
	// than denying the route is safe for clients: `activation` is already
	// absent whenever telemetry is unwired, so every consumer tolerates it.
	if !auth.IsScopedCaller(r.Context()) && s.telemetryPayloadProvider != nil {
		if svc := s.telemetryPayloadProvider(); svc != nil {
			if store := svc.ActivationStore(); store != nil {
				if db := svc.ActivationDB(); db != nil {
					if st, err := store.Load(db); err == nil {
						response["activation"] = st
					}
				}
			}
		}
	}

	// Spec 109 FR-044a (user-test F-03): the EFFECTIVE telemetry state, so the
	// Web and macOS notices and the Settings toggle can say "off, disabled by
	// MCPPROXY_TELEMETRY=false" instead of a fixed "sends anonymous usage
	// statistics". Operator plane like `activation`: withheld from scoped
	// callers. Resolved from the RUNNING config (telemetry.enabled hot-reloads;
	// env is process-wide). GET /api/v1/config deliberately stays the stored
	// value, because it is a GET-then-POST-back document.
	if !auth.IsScopedCaller(r.Context()) && runningCfg != nil {
		response["telemetry"] = telemetry.ResolveEffectiveState(runningCfg)
	}

	// Spec 044 (US3): expose launch_source + autostart_enabled. launch_source
	// is the cached classifier result (no installer-clearing side-effect here
	// — this endpoint is read-only). autostart_enabled reads the tray-owned
	// sidecar with its 1h TTL; nil on Linux / tray not running / malformed.
	response["launch_source"] = string(telemetry.DetectLaunchSourceOnce())
	response["autostart_enabled"] = telemetry.AutostartReaderForDataDir(autostartDataDir).Read()

	// Spec 109-k FR-080a: advertise which scope filters (profile/client/token)
	// this build accepts, so a build accepts a parameter exactly when it
	// advertises it. Omitted while the list is empty (Spec 108-e fills it).
	if features := scopeFiltersFeatureValue(); len(features) > 0 {
		response["features"] = map[string]interface{}{
			"scope_filters": features,
		}
	}

	s.writeSuccess(w, response)
}

// handleGetRouting godoc
// @Summary Get routing mode information
// @Description Get the current routing mode and available MCP endpoints.
// @Description routing_mode is what /mcp is actually serving; pending_routing_mode carries a
// @Description restart-pending value persisted on disk (empty when there is none).
// @Description tool_response_mode and direct_tool_response_mode report the two serialization axes, resolved.
// @Tags status
// @Produce json
// @Security ApiKeyAuth
// @Security ApiKeyQuery
// @Success 200 {object} contracts.SuccessResponse "Routing mode information"
// @Router /api/v1/routing [get]
func (s *Server) handleGetRouting(w http.ResponseWriter, _ *http.Request) {
	routingMode := config.RoutingModeRetrieveTools
	if cfg, err := s.controller.GetConfig(); err == nil && cfg != nil && cfg.RoutingMode != "" {
		routingMode = cfg.RoutingMode
	}
	routingMode = s.servedRoutingMode(routingMode)

	// Build mode description
	var description string
	switch routingMode {
	case config.RoutingModeDirect:
		description = "All upstream tools exposed directly via serverName__toolName naming"
	case config.RoutingModeCodeExecution:
		description = "JavaScript orchestration via code_execution tool with tool catalog"
	default:
		description = "BM25 search via retrieve_tools + call_tool variants (default)"
	}

	// Serialization axes (Spec 085 / Spec 102). Reported RESOLVED, never raw:
	// the Web UI header switcher renders one selected option per axis, and an
	// unset value must show as "Full" rather than as nothing selected. Both are
	// hot-reloadable, unlike routing_mode below.
	toolResponseMode := config.ToolResponseModeFull
	directToolResponseMode := config.DirectToolResponseModeFull
	// Code execution is off by default and its surface has NO other tool-calling
	// path (buildCodeExecModeTools omits call_tool_*), so picking that routing
	// mode with the flag off produces a surface that can discover tools and call
	// none of them. The switcher has to be able to warn before the operator
	// commits to a restart.
	codeExecutionEnabled := false
	if cfg, err := s.controller.GetConfig(); err == nil && cfg != nil {
		if cfg.ToolResponseMode != "" {
			toolResponseMode = cfg.ToolResponseMode
		}
		if cfg.DirectToolResponseMode != "" {
			directToolResponseMode = cfg.DirectToolResponseMode
		}
		codeExecutionEnabled = cfg.EnableCodeExecution
	}

	// routing_mode above is what /mcp is ACTUALLY serving: a routing-mode change
	// is written to disk but deliberately not adopted in memory (ApplyConfig's
	// restart-required contract), because /mcp binds its mode to an http.ServeMux
	// pattern at startup. Reporting only the served value leaves the operator
	// with a switcher that appears to do nothing; reporting only the configured
	// one is the drift DetectConfigChanges was fixed to stop. So report both.
	pendingRoutingMode, restartRequired := s.pendingRoutingMode(routingMode)

	response := map[string]interface{}{
		"routing_mode": routingMode,
		"description":  description,
		"endpoints": map[string]interface{}{
			"default":        "/mcp",
			"direct":         "/mcp/all",
			"code_execution": "/mcp/code",
			"retrieve_tools": "/mcp/call",
		},
		"available_modes": []string{
			config.RoutingModeRetrieveTools,
			config.RoutingModeDirect,
			config.RoutingModeCodeExecution,
		},
		"code_execution_enabled":    codeExecutionEnabled,
		"tool_response_mode":        toolResponseMode,
		"direct_tool_response_mode": directToolResponseMode,
		"pending_routing_mode":      pendingRoutingMode,
		"restart_required":          restartRequired,
	}

	s.writeSuccess(w, response)
}

// servedRoutingMode returns the routing mode /mcp ACTUALLY bound at startup,
// falling back to the configured value passed in.
//
// The config can move underneath a running process — a restart-pending API
// change, or a hand-edited file the watcher hot-reloads — while /mcp stays
// bound to the mcp-go server instance it registered on the ServeMux. Reporting
// the config there names a surface /mcp is not serving, and the Web UI renders
// it as "serving now". The fallback covers a controller that records nothing
// (stdio transport, tests).
func (s *Server) servedRoutingMode(configured string) string {
	if served, ok := s.controller.(interface{ ServedRoutingMode() string }); ok {
		if mode := served.ServedRoutingMode(); mode != "" {
			return mode
		}
	}
	return configured
}

// pendingRoutingMode reports the routing mode the next start would adopt, when
// that differs from the one this process is serving.
//
// Sourced from the runtime's DESIRED config (what is on disk) rather than by
// reading the file here: the runtime already tracks it, so a Web-UI poll costs
// no disk I/O and cannot race a config commit half-way through a rename. Any
// controller that does not expose it reports nothing pending — a status
// endpoint must never invent a restart prompt it cannot substantiate.
func (s *Server) pendingRoutingMode(servedMode string) (pending string, restartRequired bool) {
	desiredCtrl, ok := s.controller.(interface {
		GetDesiredConfig() (*config.Config, error)
	})
	if !ok {
		return "", false
	}
	desired, err := desiredCtrl.GetDesiredConfig()
	if err != nil || desired == nil {
		return "", false
	}
	desiredMode := config.ResolveRoutingMode(desired.RoutingMode)
	if desiredMode == config.ResolveRoutingMode(servedMode) {
		return "", false
	}
	return desiredMode, true
}

// desiredConfigForPatch returns the merge base for a read-modify-write of the
// configuration: the desired (on-disk) config when the controller exposes it,
// otherwise the running one.
func (s *Server) desiredConfigForPatch() (*config.Config, error) {
	if desiredCtrl, ok := s.controller.(interface {
		GetDesiredConfig() (*config.Config, error)
	}); ok {
		cfg, err := desiredCtrl.GetDesiredConfig()
		if err == nil && cfg != nil {
			return cfg, nil
		}
	}
	return s.controller.GetConfig()
}

// handleGetInfo godoc
// @Summary Get server information
// @Description Get essential server metadata including version, web UI URL, endpoint addresses, and update availability
// @Description web_ui_url carries the ?apikey= credential ONLY for an authenticated admin; a scoped agent token receives the bare URL
// @Description This endpoint is designed for tray-core communication and version checking
// @Description Use refresh=true query parameter to force an immediate update check against GitHub
// @Description The launched_by field reports durable launch provenance ("tray", "installer", or "" for user-launched/unknown)
// @Tags status
// @Produce json
// @Param refresh query boolean false "Force immediate update check against GitHub"
// @Security ApiKeyAuth
// @Security ApiKeyQuery
// @Success 200 {object} contracts.APIResponse{data=contracts.InfoResponse} "Server information with optional update info"
// @Failure 500 {object} contracts.ErrorResponse "Internal server error"
// @Router /api/v1/info [get]
func (s *Server) handleGetInfo(w http.ResponseWriter, r *http.Request) {
	listenAddr := s.controller.GetListenAddress()

	// Build web UI URL from listen address (includes API key if configured)
	webUIURL := s.buildWebUIURLWithAPIKey(listenAddr, r)

	// Get version from build info or environment
	version := GetBuildVersion()

	// Update information - refresh if requested
	refresh := r.URL.Query().Get("refresh") == "true"
	var versionInfo *updatecheck.VersionInfo
	if refresh {
		versionInfo = s.controller.RefreshVersionInfo()
	} else {
		versionInfo = s.controller.GetVersionInfo()
	}
	if versionInfo != nil && versionInfo.CurrentVersion != "" {
		// The checker's current version is the ldflags build version for
		// every packaged build, but for go-install builds it is promoted to
		// the module version recorded in build info (Spec 079 US2) — the
		// ldflags default would render "development" on the status/Web UI
		// surfaces next to a real go-install update command.
		version = versionInfo.CurrentVersion
	}

	response := map[string]interface{}{
		"version":     version,
		"web_ui_url":  webUIURL,
		"listen_addr": listenAddr,
		"endpoints": map[string]interface{}{
			"http":   listenAddr,
			"socket": getSocketPath(), // Returns socket path if enabled, empty otherwise
		},
		// Spec 092 FR-001a: durable launch provenance. A tray that attaches to
		// an already-running core (possibly started by an *earlier* tray that
		// no longer exists) reads this to decide whether it owns the process
		// and may supersede it, instead of relying on in-memory ownership that
		// dies with the launching tray. "" means user/unknown → consent
		// required (FR-002).
		"launched_by": launchedByFn(),
		// Spec 092 FR-002: the core's own PID. An attached tray has no Process
		// handle and the core exposes no shutdown endpoint, so this is the only
		// stop mechanism available to it — and the difference between a consent
		// action that works and one that can only print instructions.
		"pid": pidFn(),
		// Spec 092 FR-015: the effective update policy, ALWAYS present. The
		// `update` object below is absent both when checking is disabled and
		// when no check has produced a result yet, so it cannot be used to
		// infer permission; this field states it.
		"update_policy": s.controller.UpdatePolicy(),
	}
	if versionInfo != nil {
		response["update"] = versionInfo.ToAPIResponse()
	}

	s.writeSuccess(w, response)
}

// buildWebUIURL constructs the web UI URL based on listen address and request
func buildWebUIURL(listenAddr string, r *http.Request) string {
	if listenAddr == "" {
		return ""
	}

	// Determine protocol from request
	protocol := "http"
	if r.TLS != nil {
		protocol = "https"
	}

	// If listen address is just a port, use localhost
	if strings.HasPrefix(listenAddr, ":") {
		return fmt.Sprintf("%s://127.0.0.1%s/ui/", protocol, listenAddr)
	}

	// Use the listen address as-is
	return fmt.Sprintf("%s://%s/ui/", protocol, listenAddr)
}

// buildWebUIURLWithAPIKey constructs the web UI URL, appending the GLOBAL ADMIN
// API key as a `?apikey=` query ONLY for a caller entitled to hold it.
//
// #1166 round 10, PRIVILEGE ESCALATION. GET /api/v1/info was registered with no
// gate at all and handed this string to anybody who could reach the route —
// including a read-only agent token scoped to one server, which received
//
//	"web_ui_url":"http://127.0.0.1:8080/ui/?apikey=<the admin key>"
//
// and could then re-authenticate as an admin. That made every scope control on
// this mux moot: a scoped caller simply read the key out of /info and stopped
// being scoped. The defect predates this branch; it must not survive it.
//
// The route is NOT denied, and the field is NOT dropped. /info is version,
// endpoint, pid, provenance and update-policy metadata that agents and the CLI
// legitimately poll, and the base URL discloses nothing the same payload's
// `listen_addr` does not. Exactly one thing in it is privileged — the
// credential in the query string — so exactly that is what is withheld. A
// scoped caller gets `http://127.0.0.1:8080/ui/` and no way in.
//
// The predicate is CanRevealSecrets, not IsAdmin: it is the same test the other
// raw-credential doors answer from (#1148/#1167), it fails CLOSED on a nil
// AuthContext, and it refuses the unauthenticated /mcp back-compat admin
// context, which has proved no identity. Absence is treated as unprivileged
// HERE, unlike auth.CanEnumerateServer, because the two questions differ: not
// knowing who is calling is a reason to withhold a credential and not a reason
// to hide a server's name. Every real operator path carries an explicit admin
// context — the API key over TCP, the Unix socket, the Windows named pipe — so
// nothing first-party changes.
func (s *Server) buildWebUIURLWithAPIKey(listenAddr string, r *http.Request) string {
	baseURL := buildWebUIURL(listenAddr, r)
	if baseURL == "" {
		return ""
	}

	if !auth.AuthContextFromContext(r.Context()).CanRevealSecrets() {
		return baseURL
	}

	// Add API key if configured
	cfg, err := s.controller.GetConfig()
	if err == nil && cfg != nil && cfg.APIKey != "" {
		parsed, parseErr := url.Parse(baseURL)
		if parseErr != nil {
			return ""
		}
		query := parsed.Query()
		query.Set("apikey", cfg.APIKey)
		parsed.RawQuery = query.Encode()
		return parsed.String()
	}

	return baseURL
}

// buildVersion is set during build using -ldflags
var buildVersion = "development"

// launchedByFn resolves this process's launch provenance for /api/v1/info
// (Spec 092 FR-001a). Indirected through a variable so handler tests can
// exercise every provenance value without mutating the process-wide capture
// in internal/launch.
var launchedByFn = launch.LaunchedBy

// pidFn reports this core process's OS pid for /api/v1/info (Spec 092 FR-002).
// Indirected for the same reason as launchedByFn: a handler test must be able
// to assert the wiring without depending on the test binary's own pid.
var pidFn = os.Getpid

// editionValue identifies the MCPProxy edition (personal or server).
var editionValue = "personal"

// processStart is captured at package initialization — i.e. when the core
// process starts — and served as `started_at` on /api/v1/status.
//
// Audit F36: the Dashboard used to derive uptime from the first moment the PAGE
// saw the core running, so it read "just started" on every reload no matter how
// long the core had actually been up. Uptime is the server's fact to report.
var processStart = time.Now()

// GetBuildVersion returns the build version from build-time variables.
// This should be set during build using -ldflags.
func GetBuildVersion() string {
	return buildVersion
}

// SetEdition sets the edition value (called from main during startup).
func SetEdition(edition string) {
	editionValue = edition
}

// GetEdition returns the current edition.
func GetEdition() string {
	return editionValue
}

// getSocketPath returns the socket path if socket communication is enabled
func getSocketPath() string {
	// This would ideally be retrieved from the config
	// For now, return empty string as socket info is not critical for this endpoint
	return ""
}

// handleGetServers godoc
// @Summary List all upstream MCP servers
// @Description Get a list of all configured upstream MCP servers with their connection status and statistics
// @Tags servers
// @Produce json
// @Security ApiKeyAuth
// @Security ApiKeyQuery
// @Param profile query string false "Restrict to the profile's effective servers; tool_count becomes the number of that server's tools visible under the profile (Spec 108 FR-032)"
// @Success 200 {object} contracts.GetServersResponse "Server list with statistics"
// @Failure 400 {object} contracts.ErrorResponse "Unsupported scope filter (client/token), or '-' on a server filter"
// @Failure 404 {object} contracts.ErrorResponse "Unknown or unreachable profile"
// @Failure 500 {object} contracts.ErrorResponse "Internal server error"
// @Router /api/v1/servers [get]
func (s *Server) handleGetServers(w http.ResponseWriter, r *http.Request) {
	// Spec 108 FR-032: GET /servers honours profile (rows limited to the
	// profile's effective servers, tool_count = the tools visible under it);
	// client and token are not server filters, and `status`/`q` stay
	// client-side.
	if !rejectUnsupportedScopeFilters(w, r, "profile") {
		return
	}
	viewAs, ok := s.parseViewAs(w, r)
	if !ok {
		return
	}
	var viewAsEval ViewAsEvaluator
	if viewAs != nil {
		if viewAsEval, ok = s.resolveViewAs(w, r, viewAs); !ok {
			return
		}
	}
	// Try to use management service if available
	if mgmtSvc := s.controller.GetManagementService(); mgmtSvc != nil {
		// Use new management service path
		servers, stats, err := mgmtSvc.ListServers(r.Context())

		if err != nil {
			s.logger.Errorw("Failed to list servers via management service", "error", err)
			s.writeError(w, r, http.StatusInternalServerError, "Failed to get servers")
			return
		}

		// Convert []*Server to []Server
		serverValues := make([]contracts.Server, len(servers))
		for i, srv := range servers {
			if srv != nil {
				serverValues[i] = *srv
			}
		}

		// Enrich with quarantine stats
		s.enrichServersWithQuarantineStats(serverValues)
		s.enrichServersWithInstructionsStatus(r.Context(), serverValues)

		// SecurityScan is now populated by management.ListServers via the
		// SecurityScanEnricher wired in internal/server.NewServerWithConfigPath.
		// Keeping the enrichment there means REST and the SSE servers.changed
		// embed (which goes through runtime.buildServersChangedPayload →
		// ListServers) share one site and can't drift out of parity.

		// Redact sensitive header values unless explicitly opted out via
		// `reveal_secret_headers: true` in config. The Web UI and macOS
		// tray edit forms work without seeing the real values because
		// PATCH /api/v1/servers/{id} deep-merges (omitted keys preserved),
		// so they send only the diff — redacted-but-unchanged values
		// stay out of the patch and the backend keeps the real string.
		// See PR #425 for the original threat model.
		s.redactServerSecrets(r.Context(), serverValues)
		s.enrichServersWithIdleSleep(serverValues)

		// Dereference stats pointer
		var statsValue contracts.ServerStats
		if stats != nil {
			statsValue = *stats
		}

		// #1166: enumeration is scoped LAST, so a reviewer sees one obvious
		// final gate. The stats must narrow with the array or total_servers
		// stays an exact count oracle for what the filter just hid.
		serverValues = visibleServers(r.Context(), serverValues)
		statsValue = recomputeServerStats(r.Context(), serverValues, statsValue)
		if viewAsEval != nil {
			serverValues = s.limitServersToProfile(r.Context(), serverValues, viewAs, viewAsEval)
			statsValue = statsForServers(serverValues)
		} else if limited, ok := s.limitServersToCallerPin(r.Context(), serverValues); ok {
			serverValues = limited
			statsValue = statsForServers(serverValues)
		}

		response := contracts.GetServersResponse{
			Servers: serverValues,
			Stats:   statsValue,
		}
		s.writeSuccess(w, response)
		return
	}

	// Fallback to legacy path if management service not available
	genericServers, err := s.controller.GetAllServers()
	if err != nil {
		s.logger.Errorw("Failed to get servers", "error", err)
		s.writeError(w, r, http.StatusInternalServerError, "Failed to get servers")
		return
	}

	// Convert to typed servers
	servers := contracts.ConvertGenericServersToTyped(genericServers)

	// Enrich with quarantine stats
	s.enrichServersWithQuarantineStats(servers)
	s.enrichServersWithInstructionsStatus(r.Context(), servers)

	// See note above the management-service path for redaction rationale.
	s.redactServerSecrets(r.Context(), servers)
	s.enrichServersWithIdleSleep(servers)

	// #1166, legacy branch. This branch is invisible to a test suite whose
	// default mock returns a non-nil management service, which is exactly how
	// a one-branch fix ships looking complete.
	servers = visibleServers(r.Context(), servers)
	// Filtering the upstream-stats map BEFORE the conversion is free
	// correctness: ConvertUpstreamStatsToServerStats derives every counter by
	// walking stats["servers"], so the counts narrow with it.
	stats := contracts.ConvertUpstreamStatsToServerStats(filterUpstreamStatsServers(r.Context(), s.controller.GetUpstreamStats()))
	if viewAsEval != nil {
		servers = s.limitServersToProfile(r.Context(), servers, viewAs, viewAsEval)
		stats = statsForServers(servers)
	} else if limited, ok := s.limitServersToCallerPin(r.Context(), servers); ok {
		servers = limited
		stats = statsForServers(servers)
	}

	response := contracts.GetServersResponse{
		Servers: servers,
		Stats:   stats,
	}

	s.writeSuccess(w, response)
}

// flattenNullableMap turns a request-side `map[string]*string` (which uses
// nil values to signal "delete" under JSON Merge Patch semantics) into the
// `map[string]string` shape config.ServerConfig stores. Nil entries are
// dropped — they have no meaning on POST (add) and are handled separately
// by the deep-merge loop on PATCH.
func flattenNullableMap(m map[string]*string) map[string]string {
	if len(m) == 0 {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, vp := range m {
		if vp != nil {
			out[k] = *vp
		}
	}
	return out
}

// redactServerSecrets walks each server in the slice and masks the secret-
// bearing fields: sensitive header values (Authorization, X-API-Key, Cookie,
// …), env-var secrets, URL query credentials, and any URL secrets echoed into
// the last_error / health.detail strings. Sensitive values render as the
// masked-display format `••••<last2> (<N> chars)` (references pass through);
// error strings use the `***REDACTED***` sentinel. Skips redaction only when
// `reveal_secret_headers: true` is set in the loaded config AND the caller is
// an authenticated admin, matching the `upstream_servers` MCP tool exactly
// (issue #1167).
//
// The UI edit-and-save flow works without seeing the real values because
// PATCH /api/v1/servers/{id} deep-merges (omitted keys preserved), so the
// client computes a diff and only sends the keys that actually changed.
// Redacted-but-unchanged values never round-trip — the backend keeps the
// real string on disk.
func (s *Server) redactServerSecrets(ctx context.Context, servers []contracts.Server) {
	// #1167: this used to read the flag alone, with no ctx parameter at all —
	// identity was not merely unchecked, it was unreachable at this frame.
	// Both callers hold the *http.Request, so the caller is threaded in and
	// the answer comes from the shared predicate.
	if s.revealSecrets(ctx) {
		return
	}
	for i := range servers {
		redactServerSecretFields(&servers[i])
	}
}

// redactServerSecretFields masks the secret-bearing fields of a single server
// in place.
//
// The field list AND the rules live in oauth.RedactServerSecretFields because
// THREE doors serve this struct — the REST list/get path here, the `/events`
// SSE stream in internal/runtime, and the clients reading either — and each
// used to carry its own copy. That is how `args` and `oauth.extra_params`
// ended up masked on the MCP surface and published in the clear on both of
// these (issue #1148, round 4 finding 3), and how a credential under a benign
// env/header name stayed in the clear here after the field list was shared but
// the value-shaped detector was not (round 6 finding 2). Parity is load-bearing
// beyond the leak: the Web UI's mergeServers treats each payload as
// authoritative, so a masked-vs-plaintext mismatch would flicker on every
// delivery.
func redactServerSecretFields(server *contracts.Server) {
	oauth.RedactServerSecretFields(server)
}

// idleSleepSource names the layer that supplied an effective idle-sleep
// timeout (Spec 144 FR-036): the per-server override wins over the global
// setting, which wins over the built-in default.
func idleSleepSource(global, server *config.Duration) string {
	switch {
	case server != nil:
		return "server"
	case global != nil:
		return "global"
	default:
		return "default"
	}
}

// idleSleepStateProvider is implemented by a controller that can expose the
// lifecycle timestamps behind the REST `sleep` object (Spec 144 FR-026).
// Optional: controllers that cannot (test doubles, older embeddings) still
// serve the rest of the payload, with the timestamps omitted.
type idleSleepStateProvider interface {
	IdleSleepStates() map[string]contracts.IdleSleepState
}

// enrichServersWithIdleSleep adds the RAW per-server override (absent stays
// absent) plus the resolved timeout and its source to each REST server
// payload (Spec 144 FR-036), and the structured `sleep` object (Spec 144
// FR-026). Servers the desired config does not know are left untouched rather
// than given a fabricated value.
func (s *Server) enrichServersWithIdleSleep(servers []contracts.Server) {
	cfg := s.controller.GetCurrentConfig()
	if cfg == nil {
		return
	}
	var sleepStates map[string]contracts.IdleSleepState
	if provider, ok := s.controller.(idleSleepStateProvider); ok {
		sleepStates = provider.IdleSleepStates()
	}
	for i := range servers {
		var sc *config.ServerConfig
		for _, candidate := range cfg.Servers {
			if candidate != nil && candidate.Name == servers[i].Name {
				sc = candidate
				break
			}
		}
		if sc == nil {
			continue
		}
		if sc.IdleSleepTimeout != nil {
			raw := config.Duration(*sc.IdleSleepTimeout)
			servers[i].IdleSleepTimeout = &raw
		}
		resolved := cfg.ResolveIdleSleepTimeout(sc)
		effective := config.Duration(resolved)
		servers[i].IdleSleepTimeoutEffective = &effective
		servers[i].IdleSleepTimeoutSource = idleSleepSource((*config.Duration)(cfg.IdleSleepTimeout), (*config.Duration)(sc.IdleSleepTimeout))

		// FR-026: timer state from the effective config, lifecycle state from
		// the core, reported independently. A server asleep when its timeout
		// became 0s reads {enabled:false, sleeping:true} until its next start.
		sleep := contracts.SleepInfo{
			Enabled:  resolved > 0,
			Sleeping: servers[i].Sleeping,
		}
		if sleep.Enabled {
			sleep.Timeout = resolved.String()
			if state, ok := sleepStates[servers[i].Name]; ok {
				if !state.LastActivityAt.IsZero() {
					lastActivity := state.LastActivityAt
					sleep.LastActivityAt = &lastActivity
				}
				if sleep.Sleeping && !state.SleepingSince.IsZero() {
					since := state.SleepingSince
					sleep.Since = &since
				}
			}
		}
		servers[i].Sleep = &sleep
		// A sleeping server is disconnected on purpose; connected:true would
		// contradict the lifecycle state this object reports.
		if sleep.Sleeping {
			servers[i].Connected = false
		}
	}
}

// enrichServersWithQuarantineStats adds quarantine metrics (pending/changed tool counts)
// to each server in the list. This enables the frontend to show quarantine badges.
func (s *Server) enrichServersWithQuarantineStats(servers []contracts.Server) {
	for i := range servers {
		records, err := s.controller.ListToolApprovals(servers[i].Name)
		if err != nil {
			s.logger.Debugw("Failed to get tool approvals for server",
				"server", servers[i].Name, "error", err)
			continue
		}

		var pending, changed, blocked int
		for _, rec := range records {
			if rec.Disabled {
				blocked++
			}
			switch rec.Status {
			case storage.ToolApprovalStatusPending:
				pending++
			case storage.ToolApprovalStatusChanged:
				changed++
			}
		}

		if pending > 0 || changed > 0 || blocked > 0 {
			servers[i].Quarantine = &contracts.QuarantineStats{
				PendingCount: pending,
				ChangedCount: changed,
				BlockedCount: blocked,
			}
		}
	}
}

// AddServerRequest represents a request to add a new server.
//
// PATCH semantics for the map-typed fields (`headers`, `env`) follow
// JSON Merge Patch (RFC 7396):
//   - A key present with a non-null value upserts that key on the
//     stored map.
//   - A key present with a JSON null value deletes that key.
//   - A key absent from the request is preserved as-is.
//
// This lets the Web UI / macOS tray edit forms work without seeing
// the real values of sensitive headers — the backend redacts them on
// read, the client computes a diff against the redacted state, and
// only keys that genuinely changed round-trip. Redacted-but-untouched
// values stay out of the patch entirely, so the backend keeps the
// real string on disk.
//
// The MCP `upstream_servers patch` tool uses the same `null = delete`
// convention; the two interfaces are now in sync.
//
// `map[string]*string` is the canonical Go shape for this: encoding/json
// decodes a missing key into no map entry, a present non-null value
// into a non-nil `*string`, and a present `null` into a nil `*string`.
//
// POST (add) ignores nil entries — they have no meaning at create time.
type AddServerRequest struct {
	Name           string             `json:"name"`
	URL            string             `json:"url,omitempty"`
	Command        string             `json:"command,omitempty"`
	Args           []string           `json:"args,omitempty"`
	Env            map[string]*string `json:"env,omitempty"`
	Headers        map[string]*string `json:"headers,omitempty"`
	WorkingDir     string             `json:"working_dir,omitempty"`
	Protocol       string             `json:"protocol,omitempty"`
	Enabled        *bool              `json:"enabled,omitempty"`
	Quarantined    *bool              `json:"quarantined,omitempty"`
	ReconnectOnUse *bool              `json:"reconnect_on_use,omitempty"`
	// AutoApproveToolChanges is the per-server intent to auto-approve
	// new/changed tools past the trust baseline (MCP-2930). Tri-state *bool:
	// a nil pointer means "leave unchanged" on PATCH; a present value
	// (including false) is applied. Mirrors config.ServerConfig's *bool
	// semantics — do NOT collapse to a plain bool, or an omitted field would
	// silently reset a previously-set value.
	AutoApproveToolChanges *bool `json:"auto_approve_tool_changes,omitempty"`
	// ExposePrompts is the per-server override for prompt aggregation (F9):
	// whether this server's advertised MCP prompts are merged into mcpproxy's
	// prompts/list. Tri-state *bool mirroring config.ServerConfig.ExposePrompts —
	// a nil pointer means "leave unchanged" on PATCH (and "inherit the default
	// aggregate behavior" on create); a present value (including false) is applied.
	ExposePrompts *bool `json:"expose_prompts,omitempty"`
	// ExposeResources is the per-server override for resource aggregation
	// (Spec 139). Tri-state *bool: nil = leave unchanged on PATCH / inherit on
	// create; a present value (including false) is applied.
	ExposeResources *bool `json:"expose_resources,omitempty"`
	// ExposeSkills is the per-server skills override (MCP skills extension).
	// Tri-state *bool mirroring config.ServerConfig.ExposeSkills: nil means
	// "leave unchanged" on PATCH and "inherit" on create.
	ExposeSkills *bool `json:"expose_skills,omitempty"`
	// ClientFeatures lists which of the calling client's features this server
	// may use: elicitation, sampling, roots. On PATCH a nil slice (field
	// omitted) leaves the stored list unchanged and [] clears it.
	ClientFeatures []string `json:"client_features,omitempty"`
	// ForwardHeaders is the per-server allowlist of inbound MCP client header
	// NAMES forwarded to this server on tools/call (Spec 112). Names only, never
	// values. On PATCH a nil slice (field omitted) leaves the stored allowlist
	// unchanged and an empty array ([]) clears it. Invalid, denied, duplicate
	// and static-header-colliding names are rejected with 400.
	ForwardHeaders []string `json:"forward_headers,omitempty"`
	// DependsOn names the services this server waits for (config "services").
	// On PATCH a nil slice (field omitted) leaves the stored list unchanged and
	// [] clears it.
	DependsOn []string `json:"depends_on,omitempty"`
	// TrustMode is the per-server trust tier (spec 086): "auto", "scan", or
	// "manual". Empty means "leave unchanged" on PATCH (and inherit the migrated
	// default on create). A non-empty value is applied to ServerConfig.TrustMode
	// and resolved by EffectiveTrustMode (an unrecognized value fails closed to
	// manual). This is the REST seam for changing the trust tier via
	// POST/PATCH /api/v1/servers.
	TrustMode string `json:"trust_mode,omitempty"`
	// Empty preserves an update; detailed explicitly resets a redacted policy.
	ToolArgumentErrorMode string `json:"tool_argument_error_mode,omitempty"`
	// InitTimeout is the per-server MCP `initialize` handshake deadline override
	// (MCP-3322 / GH #760), serialized as a duration string (e.g. "120s"). A nil
	// pointer means "leave unchanged" on PATCH; a present value is applied.
	// Mirrors config.ServerConfig.InitTimeout's *Duration tri-state.
	InitTimeout *config.Duration `json:"init_timeout,omitempty" swaggertype:"string"`
	// IdleSleepTimeout is the per-server idle-sleep override (Spec 144). It is
	// tri-state on the wire: absent = leave unchanged on PATCH (and inherit on
	// create), explicit JSON null = CLEAR the override back to unset, a
	// duration string = set it (including "0s", an explicit opt-out). A plain
	// *config.Duration cannot tell absent from null, hence NullableDuration;
	// `omitzero` keeps an absent key absent (a pointer field would decode null
	// to nil without ever calling UnmarshalJSON).
	IdleSleepTimeout NullableDuration `json:"idle_sleep_timeout,omitzero" swaggertype:"string"`
	// MaxConcurrentRequests / QueueSize / QueueTimeout are the per-server
	// concurrency overrides (spec 093 / GH #955, FR-020 scope (c)). Each is
	// tri-state: a nil pointer means "leave unchanged" on PATCH and "inherit
	// server_concurrency_defaults" on create; an explicit 0 disables that
	// setting for this server; a positive value overrides it. Do NOT collapse
	// them to plain values — an omitted field would then silently reset a
	// configured limit.
	MaxConcurrentRequests *int             `json:"max_concurrent_requests,omitempty"`
	QueueSize             *int             `json:"queue_size,omitempty"`
	QueueTimeout          *config.Duration `json:"queue_timeout,omitempty" swaggertype:"string"`
	// Isolation carries per-server Docker isolation overrides (enabled,
	// mode_override, image, network_mode, extra_args, working_dir). A nil
	// pointer means "do not touch isolation config". A present object is
	// applied field-by-field ON TOP of the persisted overrides, so omitting a
	// field leaves it alone; clear an individual override by sending it
	// explicitly (`"enabled": null`, `"image": ""`).
	Isolation *IsolationRequest   `json:"isolation,omitempty"`
	OAuth     *config.OAuthConfig `json:"oauth,omitempty" extensions:"x-nullable"`
	// RemoveOAuth is set by the PATCH handler when the body carries
	// `"oauth": null`, which decodes to the same nil OAuth as an omitted key.
	RemoveOAuth bool `json:"-"`
}

// IsolationRequest is the request-body representation of
// config.IsolationConfig, using pointer fields for PATCH semantics:
// a nil pointer means "leave this field alone", a present value
// (including empty string or empty slice) means "set it".
//
// Read and write use DISJOINT key names for the isolation flag, deliberately:
// on a read, `isolation.enabled` is the EFFECTIVE state (see
// contracts.IsolationConfig), so a client that GETs a server and PATCHes the
// isolation object back would otherwise convert "inherits the global setting"
// into a permanent explicit override — the original bug arriving from the other
// direction (GH #1142). `enabled` is therefore refused on writes, loudly,
// rather than being silently applied or silently dropped; the writable key is
// `enabled_override`, which is also the key reads emit the raw value under.
type IsolationRequest struct {
	// EnabledOverride is the tri-state per-server override — the RAW value, the
	// same one reads return as `enabled_override`. It has THREE meaningful wire
	// states, and collapsing them is what silently un-isolated servers
	// (GH #1142):
	//   - absent          → leave the persisted override untouched
	//   - null            → clear the override, back to inheriting the global
	//   - true / false    → set an explicit opt-in / opt-out
	EnabledOverride NullableBool `json:"enabled_override,omitempty" swaggertype:"boolean"`
	// Enabled exists ONLY to detect and reject an echoed-back read. It is the
	// effective state on the read surface and is never writable; see validate().
	Enabled NullableBool `json:"enabled,omitempty" swaggertype:"boolean"`
	// ModeOverride sets `isolation.mode` ("docker" | "sandbox" | "none").
	// nil leaves the persisted value alone; an empty string clears it. An
	// unrecognized value is rejected with a 400 rather than persisted.
	ModeOverride *string   `json:"mode_override,omitempty"`
	Image        *string   `json:"image,omitempty"`
	NetworkMode  *string   `json:"network_mode,omitempty"`
	ExtraArgs    *[]string `json:"extra_args,omitempty"`
	WorkingDir   *string   `json:"working_dir,omitempty"`
}

// isolationEnabledReadOnlyMessage is the operator-facing 400 body for a write
// that carries the read-only `isolation.enabled`. Like invalidTrustModeMessage
// it names the field to use instead, so the mistake is self-diagnosing from the
// response alone.
const isolationEnabledReadOnlyMessage = "isolation.enabled is read-only: on reads it reports the EFFECTIVE isolation state " +
	"(global setting + per-server override + structural gates), so echoing it back would turn a server that merely " +
	"inherits the global setting into an explicit override. Use isolation.enabled_override instead: " +
	"true = always isolate, false = never isolate, null = clear the override and inherit the global setting; " +
	"omit the key to leave it unchanged"

// validate rejects the write-time errors that would otherwise be persisted:
// an echoed-back read-only field, and an isolation mode the spawn path does not
// implement (which would be written to BBolt and the config file, then fail the
// NEXT daemon start's config validation).
func (r *IsolationRequest) validate() error {
	if r == nil {
		return nil
	}
	if r.Enabled.Set {
		return errors.New(isolationEnabledReadOnlyMessage)
	}
	if r.ModeOverride != nil {
		mode := config.IsolationMode(*r.ModeOverride)
		if err := config.ValidateIsolationModeOverride(&mode); err != nil {
			return err
		}
	}
	return nil
}

// NullableBool distinguishes an absent JSON key from an explicit `null` and
// from a real boolean, which a plain *bool cannot do. Used for tri-state PATCH
// fields where "clear this back to the default" has to be expressible.
type NullableBool struct {
	// Set is true when the key was present in the request body at all.
	Set bool
	// Value is the decoded boolean, or nil when the key was present as `null`.
	Value *bool
}

// UnmarshalJSON records that the key was present, and decodes its value unless
// it was the literal `null`.
func (n *NullableBool) UnmarshalJSON(data []byte) error {
	n.Set = true
	if string(data) == "null" {
		n.Value = nil
		return nil
	}
	var b bool
	if err := json.Unmarshal(data, &b); err != nil {
		return err
	}
	n.Value = &b
	return nil
}

// MarshalJSON encodes the decoded value; an unset or explicitly-null field
// encodes as `null`. NOTE that `null` is the CLEAR-the-override shape on the
// way in, so an unset field must not survive a re-marshal — that is what
// IsolationRequest.MarshalJSON deletes.
func (n NullableBool) MarshalJSON() ([]byte, error) {
	if !n.Set || n.Value == nil {
		return []byte("null"), nil
	}
	return json.Marshal(*n.Value)
}

// NullableDuration distinguishes an absent JSON key from an explicit `null`
// and from a real duration, which a plain *config.Duration cannot do: both
// absence and `null` decode to a nil pointer. Used for the tri-state
// idle_sleep_timeout PATCH field, where "clear this back to inherit" has to be
// expressible (Spec 144 idle_sleep_timeout, FR-037). It carries
// config.IdleSleepDuration, the idle-sleep pointer type that accepts a bare
// numeric 0 as the explicit off (FR-033); every other duration field stays on
// the strict config.Duration.
type NullableDuration struct {
	// Set is true when the key was present in the request body at all.
	Set bool
	// Value is the decoded duration, or nil when the key was present as `null`.
	Value *config.IdleSleepDuration
}

// UnmarshalJSON records that the key was present, and decodes its value unless
// it was the literal `null`.
func (n *NullableDuration) UnmarshalJSON(data []byte) error {
	n.Set = true
	if string(data) == "null" {
		n.Value = nil
		return nil
	}
	var d config.IdleSleepDuration
	if err := json.Unmarshal(data, &d); err != nil {
		return err
	}
	n.Value = &d
	return nil
}

// IsZero makes `omitzero` drop a key the request never carried, while a
// present-but-null key (Set true, Value nil) still marshals as null.
func (n NullableDuration) IsZero() bool { return !n.Set }

// MarshalJSON encodes a set value, and null for an explicit null.
func (n NullableDuration) MarshalJSON() ([]byte, error) {
	if !n.Set || n.Value == nil {
		return []byte("null"), nil
	}
	return json.Marshal(*n.Value)
}

// MarshalJSON drops the tri-state fields the request never set.
//
// NullableBool's own "unset" encoding is `null`, and `null` on the way IN is
// the clear-the-override shape — so encoding an untouched request with the
// default marshaller would produce a body that wipes the persisted override
// (and one that trips the read-only `enabled` check). Deleting the keys keeps
// "absent" absent, which is the whole point of the tri-state.
//
// It re-encodes through the struct rather than listing the fields again, so a
// new field cannot silently miss this treatment.
func (r IsolationRequest) MarshalJSON() ([]byte, error) {
	type plain IsolationRequest // shed the method set to avoid recursion
	raw, err := json.Marshal(plain(r))
	if err != nil {
		return nil, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, err
	}
	if !r.EnabledOverride.Set {
		delete(fields, "enabled_override")
	}
	if !r.Enabled.Set {
		delete(fields, "enabled")
	}
	return json.Marshal(fields)
}

// resolve materializes the request into a complete config.IsolationConfig,
// starting from the server's PERSISTED overrides and applying only the fields
// the request actually carried.
//
// Resolving here (rather than in the controller's field-by-field merge) is what
// makes three things work at once: an omitted `enabled` cannot become an
// explicit opt-out, an explicit null CAN clear the override, and the fields this
// request type does not expose (mode, log driver/size/files) survive untouched
// — which in turn lets UpdateServer replace the block wholesale.
func (r *IsolationRequest) resolve(existing *config.IsolationConfig) *config.IsolationConfig {
	if r == nil {
		return nil
	}
	out := config.CopyIsolationConfig(existing)
	if out == nil {
		out = &config.IsolationConfig{}
	}

	if r.EnabledOverride.Set {
		if r.EnabledOverride.Value == nil {
			out.Enabled = nil // back to "inherit global"
		} else {
			out.Enabled = config.BoolPtr(*r.EnabledOverride.Value)
		}
	}
	if r.ModeOverride != nil {
		if *r.ModeOverride == "" {
			out.Mode = nil
		} else {
			mode := config.IsolationMode(*r.ModeOverride)
			out.Mode = &mode
		}
	}
	if r.Image != nil {
		out.Image = *r.Image
	}
	if r.NetworkMode != nil {
		out.NetworkMode = *r.NetworkMode
	}
	if r.ExtraArgs != nil {
		out.ExtraArgs = append([]string(nil), (*r.ExtraArgs)...)
	}
	if r.WorkingDir != nil {
		out.WorkingDir = *r.WorkingDir
	}
	return out
}

// handleAddServer godoc
// @Summary Add a new upstream server
// @Description Add a new MCP upstream server to the configuration. New servers are quarantined by default for security. Isolation: `isolation.enabled` is READ-ONLY (it reports the effective state on reads) and is rejected with 400; set the per-server override via `isolation.enabled_override` (true | false | null to clear, omit to leave unchanged). An unrecognized `isolation.mode_override` is rejected with 400.
// @Tags servers
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Security ApiKeyQuery
// @Param server body AddServerRequest true "Server configuration"
// @Success 200 {object} contracts.ServerActionResponse "Server added successfully"
// @Failure 400 {object} contracts.ErrorResponse "Bad request - invalid configuration"
// @Failure 409 {object} contracts.ErrorResponse "Conflict - server with this name already exists"
// @Failure 500 {object} contracts.ErrorResponse "Internal server error"
// @Failure 403 {object} contracts.ErrorResponse "Forbidden (agent tokens cannot mutate servers)"
// @Router /api/v1/servers [post]
// invalidTrustModeMessage renders the operator-facing 400 body for a rejected
// trust_mode (GH #938). It always names the offending value AND the accepted
// vocabulary so a typo is self-diagnosing from the response alone.
func invalidTrustModeMessage(mode string) string {
	return fmt.Sprintf("invalid trust_mode %q: must be one of: %s (values are case-sensitive; omit the field to leave it unchanged)",
		mode, strings.Join(config.ValidTrustModes(), ", "))
}

func (s *Server) handleAddServer(w http.ResponseWriter, r *http.Request) {
	var req AddServerRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.writeError(w, r, http.StatusBadRequest, fmt.Sprintf("Invalid request body: %v", err))
		return
	}
	if err := config.ValidateToolArgumentErrorMode(req.ToolArgumentErrorMode); err != nil {
		s.writeError(w, r, http.StatusBadRequest, err.Error())
		return
	}

	// Validate required fields
	if req.Name == "" {
		s.writeError(w, r, http.StatusBadRequest, "Server name is required")
		return
	}

	// Must have either URL or command
	if req.URL == "" && req.Command == "" {
		s.writeError(w, r, http.StatusBadRequest, "Either 'url' or 'command' is required")
		return
	}

	// GH #938: reject an unrecognized trust_mode instead of persisting it.
	// EffectiveTrustMode() fails closed to manual on a bogus value, so accepting
	// "Scan" would leave the operator's typo echoed back by every read surface
	// while the runtime silently behaved as manual.
	if !config.IsValidTrustMode(req.TrustMode) {
		s.writeError(w, r, http.StatusBadRequest, invalidTrustModeMessage(req.TrustMode))
		return
	}

	// The idle-sleep bound is the same on every write door: a value the next
	// config validation would refuse is never persisted.
	if req.IdleSleepTimeout.Set && req.IdleSleepTimeout.Value != nil {
		if e := config.ValidateIdleSleepTimeout(req.IdleSleepTimeout.Value); e != nil {
			s.writeError(w, r, http.StatusBadRequest, e.Message)
			return
		}
	}

	// #1148 round 4: refuse an argv mask on create too. There is no stored
	// vector to bind one to here, so a mask can only be a placeholder copied
	// out of another server's read payload — never a value worth persisting.
	if err := oauth.CheckArgvMaskEcho("args", req.Args, nil); err != nil {
		s.writeError(w, r, http.StatusBadRequest, err.Error())
		return
	}

	// GH #1142: refuse a read-only `isolation.enabled` and an unrecognized
	// isolation mode BEFORE anything is persisted.
	if err := req.Isolation.validate(); err != nil {
		s.writeError(w, r, http.StatusBadRequest, err.Error())
		return
	}
	if err := req.OAuth.Validate(); err != nil {
		s.writeError(w, r, http.StatusBadRequest, err.Error())
		return
	}
	// Same check the MCP upstream_servers door runs: refresh_replay_enabled
	// without an explicit token_endpoint fails config validation on next load.
	if err := req.OAuth.ValidateRefreshReplay(); err != nil {
		s.writeError(w, r, http.StatusBadRequest, err.Error())
		return
	}

	// Auto-detect protocol if not specified
	protocol := req.Protocol
	if protocol == "" {
		if req.Command != "" {
			protocol = "stdio"
		} else if req.URL != "" {
			protocol = "streamable-http"
		}
	}

	// Default to enabled=true. Default quarantine follows the global
	// quarantine_enabled flag (issue #370): secure by default, but
	// operators can opt out via quarantine_enabled=false. Explicit
	// values on the request always win.
	enabled := true
	if req.Enabled != nil {
		enabled = *req.Enabled
	}
	// Spec 086 stage 3 (FR-011): the add-time quarantine default is per-server,
	// derived from the server's trust_mode — auto is admitted unquarantined,
	// scan|manual are quarantined on add. req.TrustMode is the only add-request
	// field consulted (CN-002 reads the mode from config/registry defaults, not a
	// separate admission override); the request Quarantined boolean (#370) still
	// wins after, as a distinct pre-existing escape hatch.
	quarantined := true
	if cfg := s.controller.GetCurrentConfig(); cfg != nil {
		// Carry BOTH the explicit trust_mode AND the legacy
		// auto_approve_tool_changes so EffectiveTrustMode() resolves the same
		// admission decision it will resolve on the persisted server: a client
		// that sets auto_approve_tool_changes:true but omits trust_mode must be
		// admitted as auto (not left quarantined while the saved server reads
		// auto — a contradictory state). (codex review, spec 086.)
		quarantined = cfg.QuarantineDefaultForServer(&config.ServerConfig{
			TrustMode:              req.TrustMode,
			AutoApproveToolChanges: req.AutoApproveToolChanges,
		})
	}
	if req.Quarantined != nil {
		quarantined = *req.Quarantined
	}

	// ADD ignores null entries — `null` is JSON Merge Patch's "delete"
	// signal which has no meaning on create. Drop nils when flattening.
	serverConfig := &config.ServerConfig{
		ToolArgumentErrorMode: req.ToolArgumentErrorMode,
		Name:                  req.Name,
		URL:                   req.URL,
		Command:               req.Command,
		Args:                  req.Args,
		Env:                   flattenNullableMap(req.Env),
		Headers:               flattenNullableMap(req.Headers),
		WorkingDir:            req.WorkingDir,
		Protocol:              protocol,
		Enabled:               enabled,
		Quarantined:           quarantined,
		OAuth:                 req.OAuth,
	}
	if req.Quarantined != nil {
		// The caller stated the value: record it as an operator statement so
		// the admission gate obeys it on later loads (it is written to
		// mcp_config.json instead of being dropped as a default).
		serverConfig.MarkQuarantineExplicitlySet(true)
	}
	if req.ReconnectOnUse != nil {
		serverConfig.ReconnectOnUse = *req.ReconnectOnUse
	}
	// MCP-2940: carry the per-server auto-approve intent through on create.
	// *bool nil-preserve semantics: only set when the caller provided it.
	if req.AutoApproveToolChanges != nil {
		serverConfig.AutoApproveToolChanges = req.AutoApproveToolChanges
	}
	// F9: carry the per-server prompt-aggregation override through on create.
	// Pointer-assign (config field is *bool) so an omitted field stays nil =
	// "inherit default aggregation".
	if req.ExposePrompts != nil {
		serverConfig.ExposePrompts = req.ExposePrompts
	}
	if req.ExposeResources != nil {
		serverConfig.ExposeResources = req.ExposeResources
	}
	if req.ExposeSkills != nil {
		serverConfig.ExposeSkills = req.ExposeSkills
	}
	if errs := config.ClientFeaturesValidationErrors("client_features", req.ClientFeatures); len(errs) > 0 {
		s.writeError(w, r, http.StatusBadRequest, joinValidationMessages(errs))
		return
	}
	serverConfig.ClientFeatures = append([]string(nil), req.ClientFeatures...)
	// Spec 112: carry the forward_headers allowlist through on create, after
	// validating the names (write-time layer of FR-005).
	if len(req.ForwardHeaders) > 0 {
		if errs := config.ForwardHeadersValidationErrors("forward_headers", req.ForwardHeaders, serverConfig.Headers); len(errs) > 0 {
			s.writeError(w, r, http.StatusBadRequest, joinValidationMessages(errs))
			return
		}
		serverConfig.ForwardHeaders = append([]string(nil), req.ForwardHeaders...)
	}
	serverConfig.DependsOn = append([]string(nil), req.DependsOn...)
	// Spec 086: carry the per-server trust_mode through on create. Empty means
	// "not specified" — leave it for the loader's legacy-flag migration to
	// populate; a present value wins.
	if req.TrustMode != "" {
		serverConfig.TrustMode = req.TrustMode
	}
	// MCP-3322: carry the per-server init_timeout override through on create.
	if req.InitTimeout != nil {
		serverConfig.InitTimeout = req.InitTimeout
	}
	// Spec 144: a JSON null on CREATE has no meaning (there is nothing to
	// clear); only a value creates the idle-sleep key.
	if req.IdleSleepTimeout.Set && req.IdleSleepTimeout.Value != nil {
		serverConfig.IdleSleepTimeout = req.IdleSleepTimeout.Value
	}
	// Spec 093: carry the per-server concurrency overrides through on create.
	// Tri-state pointers — only set when the caller actually provided them, so
	// an omitted field still inherits server_concurrency_defaults.
	if req.MaxConcurrentRequests != nil {
		serverConfig.MaxConcurrentRequests = req.MaxConcurrentRequests
	}
	if req.QueueSize != nil {
		serverConfig.QueueSize = req.QueueSize
	}
	if req.QueueTimeout != nil {
		serverConfig.QueueTimeout = req.QueueTimeout
	}
	// Carry the per-server Docker isolation override through on create. The
	// AddServerRequest has always declared (and documented) an Isolation
	// field, but only the PATCH/update path mapped it — on create it was
	// silently dropped, so a caller could not, for example, opt a host-run
	// stdio server OUT of isolation when global docker_isolation.enabled=true
	// (the server would be forced into a container and fail to start). Mirror
	// the update path's mapping so the field means the same thing on both
	// verbs. There is nothing persisted yet, so the patch resolves against nil.
	if req.Isolation != nil {
		serverConfig.Isolation = req.Isolation.resolve(nil)
	}

	// #1148 round 6: on CREATE there is no stored value to bind a mask back to,
	// so ANY mask this proxy rendered can only be a placeholder copied out of
	// another server's read payload — never a value worth persisting. Refusing
	// beats persisting literal text like `••••ab (12 chars)` as a credential,
	// which produces a server that fails to connect for a non-obvious reason.
	// The MCP `upstream_servers add` door runs the same check.
	if err := oauth.CheckServerWriteMasks("server.", serverConfig); err != nil {
		s.writeError(w, r, http.StatusBadRequest, err.Error())
		return
	}

	// Add server via controller
	logger := s.getRequestLogger(r) // T019: Use request-scoped logger
	if err := s.controller.AddServer(r.Context(), serverConfig); err != nil {
		var verr *config.InvalidServerUpdateError
		if errors.As(err, &verr) {
			s.writeError(w, r, http.StatusBadRequest, joinValidationMessages(verr.Errors))
			return
		}
		// Check if it's a duplicate name error
		if strings.Contains(err.Error(), "already exists") {
			s.writeError(w, r, http.StatusConflict, err.Error())
			return
		}
		logger.Errorw("Failed to add server", "server", req.Name, "error", err)
		s.writeError(w, r, http.StatusInternalServerError, fmt.Sprintf("Failed to add server: %v", err))
		return
	}

	logger.Infow("Server added successfully", "server", req.Name, "quarantined", quarantined)
	s.writeSuccess(w, contracts.ServerActionResponse{
		Server:  req.Name,
		Action:  "add",
		Success: true,
	})
}

// handleRemoveServer godoc
// @Summary Remove an upstream server
// @Description Remove an MCP upstream server from the configuration. This stops the server if running and removes it from config.
// @Tags servers
// @Produce json
// @Security ApiKeyAuth
// @Security ApiKeyQuery
// @Param id path string true "Server ID or name"
// @Success 200 {object} contracts.ServerActionResponse "Server removed successfully"
// @Failure 400 {object} contracts.ErrorResponse "Bad request"
// @Failure 404 {object} contracts.ErrorResponse "Server not found"
// @Failure 500 {object} contracts.ErrorResponse "Internal server error"
// @Failure 403 {object} contracts.ErrorResponse "Forbidden (agent tokens cannot mutate servers)"
// @Router /api/v1/servers/{id} [delete]
func (s *Server) handleRemoveServer(w http.ResponseWriter, r *http.Request) {
	serverID := chi.URLParam(r, "id")
	if serverID == "" {
		s.writeError(w, r, http.StatusBadRequest, "Server ID required")
		return
	}

	logger := s.getRequestLogger(r) // T019: Use request-scoped logger

	// Remove server via controller
	if err := s.controller.RemoveServer(r.Context(), serverID); err != nil {
		// Check if it's a not found error
		if strings.Contains(err.Error(), "not found") {
			s.writeError(w, r, http.StatusNotFound, err.Error())
			return
		}
		logger.Errorw("Failed to remove server", "server", serverID, "error", err)
		s.writeError(w, r, http.StatusInternalServerError, fmt.Sprintf("Failed to remove server: %v", err))
		return
	}

	logger.Infow("Server removed successfully", "server", serverID)
	s.writeSuccess(w, contracts.ServerActionResponse{
		Server:  serverID,
		Action:  "remove",
		Success: true,
	})
}

// patchError is a PATCH /api/v1/servers/{id} refusal produced while the
// update is resolved against the live entry (inside the config commit).
type patchError struct {
	status int
	msg    string
}

func (e *patchError) Error() string { return e.msg }

// ServerPatcher is implemented by controllers that resolve a partial server
// update inside their config commit (Spec 116 FR-006). resolve receives a copy
// of the LIVE entry read under the commit lock and returns the update to
// apply; an error from it aborts the commit with nothing written.
type ServerPatcher interface {
	PatchServer(ctx context.Context, serverName string, resolve func(cur *config.ServerConfig) (*config.ServerConfig, error)) error
}

// resolveServerPatch turns a PATCH body into the partial update to apply to
// existingSrv (the live entry; nil when unknown). Omitted fields, map merges,
// isolation and forward-header validation are all resolved against it, so
// running it inside the commit means a PATCH can never revert a newer write
// with values it read earlier (#1560).
func resolveServerPatch(serverName string, req *AddServerRequest, existingSrv *config.ServerConfig) (*config.ServerConfig, error) {
	// Build partial update config - only set fields that were provided
	updates := &config.ServerConfig{Name: serverName}
	hasUpdates := false
	if req.ToolArgumentErrorMode != "" {
		updates.ToolArgumentErrorMode = req.ToolArgumentErrorMode
		hasUpdates = true
	}

	if req.URL != "" {
		// #872: the read path masks secrets in the URL query string / userinfo
		// (redactServerSecrets → oauth.RedactServerSecretFields), but url is a
		// single string field with no field-level diff. If a client edits a
		// non-secret part and echoes the masked url back, restore the stored
		// real secrets so the mask is never persisted over them. Protects ALL
		// clients, not just the tray.
		//
		// #1148 round 6: this is oauth.UnmaskLiveURL, the SAME function the MCP
		// patch door calls — the whole-URL echo, then the sensitive-param and
		// per-parameter reverts, then a refusal for any mask left unbound. The
		// plain oauth.UnmaskURL used here before knew only the params it had
		// masked itself, so once the REST read door started masking a
		// credential under an unrecognised parameter name the mask was written
		// through as the credential.
		var storedURL string
		if existingSrv != nil {
			storedURL = existingSrv.URL
		}
		unmaskedURL, err := oauth.UnmaskLiveURL(req.URL, storedURL)
		if err != nil {
			return nil, &patchError{status: http.StatusBadRequest, msg: err.Error()}
		}
		updates.URL = unmaskedURL
		hasUpdates = true
	}
	if req.Command != "" {
		updates.Command = req.Command
		hasUpdates = true
	}
	if req.Args != nil {
		// #1148 round 4: `args` REPLACES the vector, and the read path masks
		// credential-shaped argv tokens. Unlike env/headers/url there is no
		// unmask contract for argv — an argv slot has no key to bind a stored
		// secret to, and the caller supplies the whole vector *and* `command`
		// in the same request — so an echoed mask is refused, not reverted.
		var storedArgs []string
		if existingSrv != nil {
			storedArgs = existingSrv.Args
		}
		if err := oauth.CheckArgvMaskEcho("args", req.Args, storedArgs); err != nil {
			return nil, &patchError{status: http.StatusBadRequest, msg: err.Error()}
		}
		updates.Args = req.Args
		hasUpdates = true
	}
	// PATCH semantics for headers and env follow JSON Merge Patch
	// (RFC 7396): keys with a non-null value upsert, keys with a null
	// value delete, omitted keys are preserved. This lets the Web UI /
	// macOS tray / CLI send a minimal diff so redacted-but-unchanged
	// values (returned by the GET path via `redactServerSecrets`)
	// never round-trip through the client.
	if req.Env != nil {
		merged := map[string]string{}
		if existingSrv != nil {
			for k, v := range existingSrv.Env {
				merged[k] = v
			}
		}
		for k, vp := range req.Env {
			if vp == nil {
				delete(merged, k)
			} else {
				merged[k] = *vp
			}
		}
		// #872: a client could echo a masked env value back (the tray diffs, but
		// other clients may send the full map). Revert any value that is exactly
		// the masked rendering of the stored one.
		//
		// #1148 round 6: UnmaskLiveEnvValues first, because the LIVE read door
		// masks a vendor-shaped credential under a benign variable name — a
		// rendering UnmaskEnvValues (which compares against oauth's own name
		// rule) cannot recognise. Both bind by KEY, so a value is only ever
		// restored to the variable it was read from.
		if existingSrv != nil {
			merged = oauth.UnmaskEnvValues(oauth.UnmaskLiveEnvValues(merged, existingSrv.Env), existingSrv.Env)
		}
		updates.Env = merged
		hasUpdates = true
	}
	if req.Headers != nil {
		merged := map[string]string{}
		if existingSrv != nil {
			for k, v := range existingSrv.Headers {
				merged[k] = v
			}
		}
		for k, vp := range req.Headers {
			if vp == nil {
				delete(merged, k)
			} else {
				merged[k] = *vp
			}
		}
		// #872 / #1148 round 6: revert any masked header value echoed back (see
		// the env note above — same two-step, same key binding).
		if existingSrv != nil {
			merged = oauth.UnmaskHeaders(oauth.UnmaskLiveHeaders(merged, existingSrv.Headers), existingSrv.Headers)
		}
		updates.Headers = merged
		hasUpdates = true
	}
	if req.WorkingDir != "" {
		updates.WorkingDir = req.WorkingDir
		hasUpdates = true
	}
	if req.Protocol != "" {
		updates.Protocol = req.Protocol
		hasUpdates = true
	}
	if req.Enabled != nil {
		updates.Enabled = *req.Enabled
		hasUpdates = true
	} else if existingSrv != nil {
		updates.Enabled = existingSrv.Enabled
	}
	if req.Quarantined != nil {
		updates.Quarantined = *req.Quarantined
		// Only a body that carries the field is an operator decision; UpdateServer
		// and the storage guard lower a recorded quarantine only for this case.
		updates.MarkQuarantineExplicitlySet(true)
		hasUpdates = true
	} else if existingSrv != nil {
		updates.Quarantined = existingSrv.Quarantined
	}
	if req.ReconnectOnUse != nil {
		updates.ReconnectOnUse = *req.ReconnectOnUse
		hasUpdates = true
	} else if existingSrv != nil {
		updates.ReconnectOnUse = existingSrv.ReconnectOnUse
	}
	// MCP-2940: auto_approve_tool_changes is a tri-state *bool, so unlike the
	// non-pointer bools above we preserve the EXISTING POINTER (which may be
	// nil = "never set") when the request omits the field — collapsing to a
	// plain bool here would erase the unset/false distinction the trust-baseline
	// logic (MCP-2931) relies on.
	if req.AutoApproveToolChanges != nil {
		updates.AutoApproveToolChanges = req.AutoApproveToolChanges
		hasUpdates = true
	} else if existingSrv != nil {
		updates.AutoApproveToolChanges = existingSrv.AutoApproveToolChanges
	}
	// F9: expose_prompts is a tri-state *bool — preserve the EXISTING POINTER
	// (which may be nil = "never set") when the request omits the field, so a
	// bare PATCH of an unrelated field does not wipe a configured override.
	if req.ExposePrompts != nil {
		updates.ExposePrompts = req.ExposePrompts
		hasUpdates = true
	} else if existingSrv != nil {
		updates.ExposePrompts = existingSrv.ExposePrompts
	}
	// expose_resources (Spec 139): same tri-state preserve-the-existing-pointer rule.
	if req.ExposeResources != nil {
		updates.ExposeResources = req.ExposeResources
		hasUpdates = true
	} else if existingSrv != nil {
		updates.ExposeResources = existingSrv.ExposeResources
	}
	// expose_skills: same tri-state preserve-the-existing-pointer rule.
	if req.ExposeSkills != nil {
		updates.ExposeSkills = req.ExposeSkills
		hasUpdates = true
	} else if existingSrv != nil {
		updates.ExposeSkills = existingSrv.ExposeSkills
	}
	// client_features: nil preserves the existing list, [] clears it.
	if req.ClientFeatures != nil {
		if errs := config.ClientFeaturesValidationErrors("client_features", req.ClientFeatures); len(errs) > 0 {
			return nil, &patchError{status: http.StatusBadRequest, msg: joinValidationMessages(errs)}
		}
		updates.ClientFeatures = append([]string{}, req.ClientFeatures...)
		hasUpdates = true
	} else if existingSrv != nil {
		updates.ClientFeatures = existingSrv.ClientFeatures
	}
	// Spec 112: forward_headers preserves the existing allowlist when the
	// request omits it (nil slice); a non-nil slice replaces it and an empty
	// one clears it. Validated against the static headers this PATCH will leave
	// in place, so a header change cannot introduce a collision either.
	{
		staticAfter := updates.Headers
		if req.Headers == nil && existingSrv != nil {
			staticAfter = existingSrv.Headers
		}
		switch {
		case req.ForwardHeaders != nil:
			if errs := config.ForwardHeadersValidationErrors("forward_headers", req.ForwardHeaders, staticAfter); len(errs) > 0 {
				return nil, &patchError{status: http.StatusBadRequest, msg: joinValidationMessages(errs)}
			}
			updates.ForwardHeaders = append([]string{}, req.ForwardHeaders...)
			hasUpdates = true
		case existingSrv != nil:
			if req.Headers != nil {
				if errs := config.ForwardHeadersValidationErrors("forward_headers", existingSrv.ForwardHeaders, staticAfter); len(errs) > 0 {
					return nil, &patchError{status: http.StatusBadRequest, msg: joinValidationMessages(errs)}
				}
			}
			updates.ForwardHeaders = existingSrv.ForwardHeaders
		}
	}
	if req.DependsOn != nil {
		updates.DependsOn = append([]string{}, req.DependsOn...)
		hasUpdates = true
	} else if existingSrv != nil {
		updates.DependsOn = existingSrv.DependsOn
	}
	// Spec 086: trust_mode is a plain string — empty means "leave unchanged", so
	// preserve the existing value when the request omits it (a bare PATCH of an
	// unrelated field must not reset the trust tier).
	if req.TrustMode != "" {
		updates.TrustMode = req.TrustMode
		hasUpdates = true
	} else if existingSrv != nil {
		updates.TrustMode = existingSrv.TrustMode
	}
	// MCP-3322: init_timeout is a tri-state *Duration — preserve the existing
	// pointer when the request omits it so an unrelated PATCH doesn't wipe a
	// configured deadline.
	if req.InitTimeout != nil {
		updates.InitTimeout = req.InitTimeout
		hasUpdates = true
	} else if existingSrv != nil {
		updates.InitTimeout = existingSrv.InitTimeout
	}
	// Spec 144 FR-037: idle_sleep_timeout is tri-state. Absent keeps the
	// stored override, explicit null CLEARS it back to unset (inherit), and a
	// duration sets it - subject to the same {0} ∪ [1m, 24h] bound every other
	// write door applies. A PATCH carrying only this key is a real update, so
	// even the clear path must set hasUpdates.
	if req.IdleSleepTimeout.Set {
		if req.IdleSleepTimeout.Value == nil {
			updates.MarkIdleSleepRemoved()
		} else if e := config.ValidateIdleSleepTimeout(req.IdleSleepTimeout.Value); e != nil {
			return nil, &patchError{status: http.StatusBadRequest, msg: e.Message}
		} else {
			updates.IdleSleepTimeout = req.IdleSleepTimeout.Value
		}
		hasUpdates = true
	} else if existingSrv != nil {
		updates.IdleSleepTimeout = existingSrv.IdleSleepTimeout
	}
	// Spec 093: the per-server concurrency overrides are tri-state pointers —
	// preserve the existing values when the request omits them so an unrelated
	// PATCH cannot wipe a configured limit.
	if req.MaxConcurrentRequests != nil {
		updates.MaxConcurrentRequests = req.MaxConcurrentRequests
		hasUpdates = true
	} else if existingSrv != nil {
		updates.MaxConcurrentRequests = existingSrv.MaxConcurrentRequests
	}
	if req.QueueSize != nil {
		updates.QueueSize = req.QueueSize
		hasUpdates = true
	} else if existingSrv != nil {
		updates.QueueSize = existingSrv.QueueSize
	}
	if req.QueueTimeout != nil {
		updates.QueueTimeout = req.QueueTimeout
		hasUpdates = true
	} else if existingSrv != nil {
		updates.QueueTimeout = existingSrv.QueueTimeout
	}
	// Isolation is resolved against the PERSISTED overrides, so an omitted
	// `enabled` cannot become an explicit opt-out and the fields the request
	// does not expose (mode, log driver) survive (GH #1142). The controller
	// then replaces the block wholesale.
	if req.Isolation != nil {
		var existingIso *config.IsolationConfig
		if existingSrv != nil {
			existingIso = existingSrv.Isolation
		}
		updates.Isolation = req.Isolation.resolve(existingIso)
		hasUpdates = true
	}
	// A present oauth block REPLACES the stored one, so a field can be
	// cleared; `null` deletes it; omitted leaves it unchanged. Masks echoed from a read
	// (client_secret, …) are reverted to the stored values first, then the
	// block is validated as on create. A change to the credential fields
	// clears the stored tokens and DCR client in the commit
	// (commitOAuthClearSet); policy-only fields do not.
	if req.OAuth != nil {
		o := *req.OAuth
		var storedOAuth *config.OAuthConfig
		if existingSrv != nil {
			storedOAuth = existingSrv.OAuth
		}
		if err := oauth.ResolveOAuthWrite(&o, storedOAuth); err != nil {
			return nil, &patchError{status: http.StatusBadRequest, msg: err.Error()}
		}
		updates.OAuth = &o
		hasUpdates = true
	} else if req.RemoveOAuth {
		updates.MarkOAuthRemoved()
		hasUpdates = true
	}

	if !hasUpdates {
		return nil, &patchError{status: http.StatusBadRequest, msg: "No fields to update"}
	}

	// #1148 round 6: the fail-closed net. The key-bound reverts above restored
	// every mask this proxy can bind back to the value it was read from;
	// anything still carrying one is refused rather than persisted over a live
	// credential. This is what covers the fields with no revert (args,
	// oauth.scopes, isolation.extra_args) AND every field added to
	// config.ServerConfig later — a new field fails CLOSED instead of silently
	// round-tripping its own mask into the config. See
	// oauth.ServerFieldMaskDecisions.
	if err := oauth.CheckServerWriteMasks("server.", updates); err != nil {
		return nil, &patchError{status: http.StatusBadRequest, msg: err.Error()}
	}

	return updates, nil
}

// patchServerMaxBody caps a PATCH body: a server's config is a few KiB.
const patchServerMaxBody = 1 << 20

// countTopLevelKey counts the keys of a JSON object that encoding/json would
// decode into the field named name (it matches names case-insensitively).
func countTopLevelKey(body []byte, name string) int {
	dec := json.NewDecoder(bytes.NewReader(body))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return 0
	}
	n := 0
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return n
		}
		if k, _ := t.(string); strings.EqualFold(k, name) {
			n++
		}
		var skip json.RawMessage
		if dec.Decode(&skip) != nil {
			return n
		}
	}
	return n
}

// handlePatchServer godoc
// @Summary Partially update an upstream server
// @Description Update specific fields of an existing upstream MCP server configuration. Isolation: `isolation.enabled` is READ-ONLY (it reports the effective state on reads) and is rejected with 400; set the per-server override via `isolation.enabled_override` (true | false | null to clear, omit to leave unchanged). An unrecognized `isolation.mode_override` is rejected with 400. A present `oauth` object replaces the stored block (send the whole block; masked values echoed from a read keep the stored secret) and `null` deletes it; changing its credential fields clears the stored OAuth tokens and dynamic client registration.
// @Tags servers
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Security ApiKeyQuery
// @Param id path string true "Server ID or name"
// @Param server body AddServerRequest true "Fields to update (all optional)"
// @Success 200 {object} contracts.SuccessResponse "Server updated successfully"
// @Failure 400 {object} contracts.ErrorResponse "Bad request - no fields or invalid body"
// @Failure 404 {object} contracts.ErrorResponse "Server not found"
// @Failure 413 {object} contracts.ErrorResponse "Request body larger than 1 MiB"
// @Failure 500 {object} contracts.ErrorResponse "Internal server error"
// @Failure 403 {object} contracts.ErrorResponse "Forbidden (agent tokens cannot mutate servers)"
// @Router /api/v1/servers/{id} [patch]
func (s *Server) handlePatchServer(w http.ResponseWriter, r *http.Request) {
	serverName := chi.URLParam(r, "id")
	if serverName == "" {
		s.writeError(w, r, http.StatusBadRequest, "Server ID required")
		return
	}

	var req AddServerRequest
	rawBody, readErr := io.ReadAll(http.MaxBytesReader(w, r.Body, patchServerMaxBody))
	var tooLarge *http.MaxBytesError
	if errors.As(readErr, &tooLarge) {
		s.writeError(w, r, http.StatusRequestEntityTooLarge, fmt.Sprintf("Request body is larger than %d bytes", patchServerMaxBody))
		return
	}
	if readErr != nil || json.Unmarshal(rawBody, &req) != nil {
		s.writeError(w, r, http.StatusBadRequest, "Invalid request body")
		return
	}
	// encoding/json merges a repeated `oauth` into req, but the raw block the
	// key check reads is only the last one, so one block per body.
	if countTopLevelKey(rawBody, "oauth") > 1 {
		s.writeError(w, r, http.StatusBadRequest, "oauth appears more than once in the request body: send one oauth block")
		return
	}
	var nullable struct {
		OAuth json.RawMessage `json:"oauth"`
	}
	if json.Unmarshal(rawBody, &nullable) == nil && string(nullable.OAuth) == "null" {
		req.RemoveOAuth = true
	}
	if err := oauth.CheckOAuthWriteKeys(nullable.OAuth); err != nil {
		s.writeError(w, r, http.StatusBadRequest, err.Error())
		return
	}
	if err := config.ValidateToolArgumentErrorMode(req.ToolArgumentErrorMode); err != nil {
		s.writeError(w, r, http.StatusBadRequest, err.Error())
		return
	}

	// GH #938: reject an unrecognized trust_mode before anything is persisted.
	// A PATCH that omits trust_mode sends "" and is unaffected ("" = leave
	// unchanged); only a present-but-bogus value is refused.
	if !config.IsValidTrustMode(req.TrustMode) {
		s.writeError(w, r, http.StatusBadRequest, invalidTrustModeMessage(req.TrustMode))
		return
	}

	// GH #1142: refuse a read-only `isolation.enabled` and an unrecognized
	// isolation mode BEFORE anything is persisted.
	if err := req.Isolation.validate(); err != nil {
		s.writeError(w, r, http.StatusBadRequest, err.Error())
		return
	}
	if h := s.patchAfterParse; h != nil {
		h(serverName)
	}

	resolve := func(existingSrv *config.ServerConfig) (*config.ServerConfig, error) {
		return resolveServerPatch(serverName, &req, existingSrv)
	}

	var err error
	if patcher, ok := s.controller.(ServerPatcher); ok {
		// Spec 116: resolved inside the config commit, on the live entry.
		err = patcher.PatchServer(r.Context(), serverName, resolve)
	} else {
		// A controller without a config commit resolves against its current
		// configuration (test doubles).
		var existingSrv *config.ServerConfig
		if cfg, cerr := s.controller.GetConfig(); cerr == nil && cfg != nil {
			for _, sc := range cfg.Servers {
				if sc != nil && sc.Name == serverName {
					existingSrv = sc
					break
				}
			}
		}
		var updates *config.ServerConfig
		if updates, err = resolve(existingSrv); err == nil {
			err = s.controller.UpdateServer(r.Context(), serverName, updates)
		}
	}

	logger := s.getRequestLogger(r)
	var perr *patchError
	if errors.As(err, &perr) {
		s.writeError(w, r, perr.status, perr.msg)
		return
	}
	var verr *config.InvalidServerUpdateError
	if errors.As(err, &verr) {
		s.writeError(w, r, http.StatusBadRequest, joinValidationMessages(verr.Errors))
		return
	}
	if err != nil {
		if strings.Contains(err.Error(), "not found") {
			s.writeError(w, r, http.StatusNotFound, err.Error())
			return
		}
		logger.Errorw("Failed to update server", "server", serverName, "error", err)
		s.writeError(w, r, http.StatusInternalServerError, fmt.Sprintf("Failed to update server: %v", err))
		return
	}

	logger.Infow("Server updated successfully", "server", serverName)
	s.writeSuccess(w, map[string]interface{}{
		"message":          fmt.Sprintf("Server '%s' updated successfully", serverName),
		"restart_required": true,
	})
}

// errOAuthSecretChanged refuses a config-to-secret whose OAuth client secret
// changed between the read and the commit.
var errOAuthSecretChanged = errors.New("oauth client secret changed concurrently")

// handleConvertConfigToSecret moves a literal header / env value, or the
// OAuth client secret, out of `mcp_config.json` and into the OS keyring,
// atomically. The client never needs to see the real value — useful when the
// API redacts sensitive values on the GET path. The body is:
//
//	{"scope": "header" | "env", "key": "Authorization", "secret_name": "my-server-auth"}
//	{"scope": "oauth", "key": "client_secret", "secret_name": "my-server-oauth-client-secret"}
//
// Moving the OAuth client secret keeps the server signed in: the reference
// resolves to the same value, so the commit does not clear its tokens.
//
// On success the server config is updated with the reference string
// `${keyring:<secret_name>}` and the response carries the same reference
// so the UI can render the keyring chip immediately without a refetch.
//
// @Summary Convert a header / env value or the OAuth client secret to a keyring secret
// @Description Atomically reads the real value from the server config, stores it in the OS keyring, and rewrites the config field to `${keyring:<name>}`. The body is `{"scope": "header"|"env"|"oauth", "key": "<header or env name, or client_secret>", "secret_name": "<keyring name>"}`. Moving `oauth.client_secret` keeps the server signed in, since the reference resolves to the same secret. Unblocks the UI's Convert-to-secret affordance for values the API redacts on the read path.
// @Tags servers
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Security ApiKeyQuery
// @Param id path string true "Server ID or name"
// @Success 200 {object} map[string]interface{} "Secret stored, config updated with reference"
// @Failure 400 {object} contracts.ErrorResponse "Bad scope/key/secret_name, or value is already a reference / empty"
// @Failure 404 {object} contracts.ErrorResponse "Server or key not found"
// @Failure 409 {object} contracts.ErrorResponse "The OAuth client secret changed while it was being stored"
// @Failure 500 {object} contracts.ErrorResponse "Secret resolver or config update failed"
// @Failure 403 {object} contracts.ErrorResponse "Forbidden (agent tokens cannot mutate servers)"
// @Router /api/v1/servers/{id}/config-to-secret [post]
func (s *Server) handleConvertConfigToSecret(w http.ResponseWriter, r *http.Request) {
	serverName := chi.URLParam(r, "id")
	if serverName == "" {
		s.writeError(w, r, http.StatusBadRequest, "Server ID required")
		return
	}

	var req struct {
		Scope      string `json:"scope"`
		Key        string `json:"key"`
		SecretName string `json:"secret_name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.writeError(w, r, http.StatusBadRequest, "Invalid request body")
		return
	}
	if req.Scope != "header" && req.Scope != "env" && req.Scope != "oauth" {
		s.writeError(w, r, http.StatusBadRequest, `"scope" must be "header", "env" or "oauth"`)
		return
	}
	if req.Key == "" {
		s.writeError(w, r, http.StatusBadRequest, `"key" is required`)
		return
	}
	if req.Scope == "oauth" && req.Key != "client_secret" {
		s.writeError(w, r, http.StatusBadRequest, `"key" must be "client_secret" for scope "oauth"`)
		return
	}
	if req.SecretName == "" {
		s.writeError(w, r, http.StatusBadRequest, `"secret_name" is required`)
		return
	}

	// Look up the real value from the current loaded config — the
	// API-redacted view that the client just saw is not the source of
	// truth.
	cfg, err := s.controller.GetConfig()
	if err != nil || cfg == nil {
		s.writeError(w, r, http.StatusInternalServerError, "Configuration not available")
		return
	}
	var sc *config.ServerConfig
	for _, c := range cfg.Servers {
		if c != nil && c.Name == serverName {
			sc = c
			break
		}
	}
	if sc == nil {
		s.writeError(w, r, http.StatusNotFound, fmt.Sprintf("server %q not found", serverName))
		return
	}

	var value string
	var present bool
	switch req.Scope {
	case "header":
		value, present = sc.Headers[req.Key]
	case "env":
		value, present = sc.Env[req.Key]
	case "oauth":
		if sc.OAuth != nil {
			value, present = sc.OAuth.ClientSecret, true
		}
	}
	if !present {
		s.writeError(w, r, http.StatusNotFound, fmt.Sprintf("%s %q not found on server %q", req.Scope, req.Key, serverName))
		return
	}
	if value == "" {
		s.writeError(w, r, http.StatusBadRequest, fmt.Sprintf("%s %q has no value to store", req.Scope, req.Key))
		return
	}
	if secret.IsSecretRef(value) {
		s.writeError(w, r, http.StatusBadRequest, fmt.Sprintf("%s %q is already a reference; nothing to convert", req.Scope, req.Key))
		return
	}

	resolver := s.controller.GetSecretResolver()
	if resolver == nil {
		s.writeError(w, r, http.StatusInternalServerError, "Secret resolver not available")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	// Store first, then patch. If the keyring write fails, the config is
	// unchanged. If the keyring write succeeds and the patch fails, the
	// secret is in the keyring under a name that's not yet referenced —
	// the operator can either delete it or retry. We log the partial
	// state so it's traceable.
	ref := secret.Ref{Type: secretTypeKeyring, Name: req.SecretName}
	if err := resolver.Store(ctx, ref, value); err != nil {
		s.logger.Errorw("config-to-secret: keyring store failed",
			"server", serverName, "scope", req.Scope, "key", req.Key, "error", err)
		s.writeError(w, r, http.StatusInternalServerError, fmt.Sprintf("failed to store secret: %v", err))
		return
	}
	referenceStr := fmt.Sprintf("${%s:%s}", secretTypeKeyring, req.SecretName)

	// Apply the swap as a deep-merge PATCH so we don't touch any other
	// keys on the server. Build the updates map with just the one field
	// we care about, from the entry the update is applied to.
	buildUpdates := func(cur *config.ServerConfig) *config.ServerConfig {
		updates := &config.ServerConfig{Name: serverName}
		switch req.Scope {
		case "oauth":
			// An oauth block in an update replaces the stored one, so send
			// the live block with only the secret swapped.
			if cur.OAuth != nil {
				o := *cur.OAuth
				o.ClientSecret = referenceStr
				updates.OAuth = &o
			}
		case "header":
			merged := map[string]string{}
			for k, v := range cur.Headers {
				merged[k] = v
			}
			merged[req.Key] = referenceStr
			updates.Headers = merged
		default:
			merged := map[string]string{}
			for k, v := range cur.Env {
				merged[k] = v
			}
			merged[req.Key] = referenceStr
			updates.Env = merged
		}
		// Preserve existing bool fields so the partial config doesn't reset them.
		updates.Enabled = cur.Enabled
		updates.Quarantined = cur.Quarantined
		updates.ReconnectOnUse = cur.ReconnectOnUse
		return updates
	}

	var updateErr error
	if patcher, ok := s.controller.(ServerPatcher); ok {
		// Spec 116: merged inside the config commit, on the live entry, so a
		// concurrent edit of another header or env key is not reverted.
		updateErr = patcher.PatchServer(ctx, serverName, func(cur *config.ServerConfig) (*config.ServerConfig, error) {
			// The keyring now holds the secret read before the commit; if the
			// live block changed since, referencing it would replace a newer
			// secret (or answer for a block that is gone).
			if req.Scope == "oauth" && (cur.OAuth == nil || cur.OAuth.ClientSecret != value) {
				return nil, errOAuthSecretChanged
			}
			return buildUpdates(cur), nil
		})
	} else {
		updateErr = s.controller.UpdateServer(ctx, serverName, buildUpdates(sc))
	}
	if errors.Is(updateErr, errOAuthSecretChanged) {
		s.writeError(w, r, http.StatusConflict, fmt.Sprintf("the OAuth client secret of %q changed while it was being stored; nothing was changed in the config, and keyring secret %q is not referenced", serverName, req.SecretName))
		return
	}
	if err := updateErr; err != nil {
		s.logger.Errorw("config-to-secret: keyring write succeeded but config update failed; secret is stored but not referenced",
			"server", serverName, "scope", req.Scope, "key", req.Key, "secret_name", req.SecretName, "error", err)
		s.writeError(w, r, http.StatusInternalServerError, fmt.Sprintf("secret stored as %q but config update failed: %v", req.SecretName, err))
		return
	}

	// Wake any servers that depend on the new secret. Best-effort.
	if err := s.controller.NotifySecretsChanged(ctx, "store", req.SecretName); err != nil {
		s.logger.Warnw("config-to-secret: failed to notify runtime of secret change",
			"name", req.SecretName, "error", err)
	}

	s.writeSuccess(w, map[string]interface{}{
		"message":   fmt.Sprintf("%s %q on %q now references keyring secret %q", req.Scope, req.Key, serverName, req.SecretName),
		"reference": referenceStr,
	})
}

// handleEnableServer godoc
// @Summary Enable an upstream server
// @Description Enable a specific upstream MCP server
// @Tags servers
// @Produce json
// @Security ApiKeyAuth
// @Security ApiKeyQuery
// @Param id path string true "Server ID or name"
// @Success 200 {object} contracts.ServerActionResponse "Server enabled successfully"
// @Failure 400 {object} contracts.ErrorResponse "Bad request"
// @Failure 404 {object} contracts.ErrorResponse "Server not found"
// @Failure 500 {object} contracts.ErrorResponse "Internal server error"
// @Failure 403 {object} contracts.ErrorResponse "Forbidden (agent tokens cannot mutate servers)"
// @Router /api/v1/servers/{id}/enable [post]
func (s *Server) handleEnableServer(w http.ResponseWriter, r *http.Request) {
	serverID := chi.URLParam(r, "id")
	if serverID == "" {
		s.writeError(w, r, http.StatusBadRequest, "Server ID required")
		return
	}

	// Try to use management service if available
	if mgmtSvc := s.controller.GetManagementService(); mgmtSvc != nil {
		err := mgmtSvc.EnableServer(r.Context(), serverID, true)

		if err != nil {
			s.logger.Errorw("Failed to enable server via management service", "server", serverID, "error", err)
			s.writeError(w, r, http.StatusInternalServerError, fmt.Sprintf("Failed to enable server: %v", err))
			return
		}

		response := contracts.ServerActionResponse{
			Server:  serverID,
			Action:  "enable",
			Success: true,
			Async:   false, // Management service is synchronous
		}
		s.writeSuccess(w, response)
		return
	}

	// Fallback to legacy async path
	async, err := s.toggleServerAsync(r.Context(), serverID, true)
	if err != nil {
		s.logger.Errorw("Failed to enable server", "server", serverID, "error", err)
		s.writeError(w, r, http.StatusInternalServerError, fmt.Sprintf("Failed to enable server: %v", err))
		return
	}

	if async {
		s.logger.Debugw("Server enable dispatched asynchronously", "server", serverID)
	} else {
		s.logger.Debugw("Server enable completed synchronously", "server", serverID)
	}

	response := contracts.ServerActionResponse{
		Server:  serverID,
		Action:  "enable",
		Success: true,
		Async:   async,
	}

	s.writeSuccess(w, response)
}

// handleDisableServer godoc
// @Summary Disable an upstream server
// @Description Disable a specific upstream MCP server
// @Tags servers
// @Produce json
// @Security ApiKeyAuth
// @Security ApiKeyQuery
// @Param id path string true "Server ID or name"
// @Success 200 {object} contracts.ServerActionResponse "Server disabled successfully"
// @Failure 400 {object} contracts.ErrorResponse "Bad request"
// @Failure 404 {object} contracts.ErrorResponse "Server not found"
// @Failure 500 {object} contracts.ErrorResponse "Internal server error"
// @Failure 403 {object} contracts.ErrorResponse "Forbidden (agent tokens cannot mutate servers)"
// @Router /api/v1/servers/{id}/disable [post]
func (s *Server) handleDisableServer(w http.ResponseWriter, r *http.Request) {
	serverID := chi.URLParam(r, "id")
	if serverID == "" {
		s.writeError(w, r, http.StatusBadRequest, "Server ID required")
		return
	}

	// Try to use management service if available
	if mgmtSvc := s.controller.GetManagementService(); mgmtSvc != nil {
		err := mgmtSvc.EnableServer(r.Context(), serverID, false)

		if err != nil {
			s.logger.Errorw("Failed to disable server via management service", "server", serverID, "error", err)
			s.writeError(w, r, http.StatusInternalServerError, fmt.Sprintf("Failed to disable server: %v", err))
			return
		}

		response := contracts.ServerActionResponse{
			Server:  serverID,
			Action:  "disable",
			Success: true,
			Async:   false, // Management service is synchronous
		}
		s.writeSuccess(w, response)
		return
	}

	// Fallback to legacy async path
	async, err := s.toggleServerAsync(r.Context(), serverID, false)
	if err != nil {
		s.logger.Errorw("Failed to disable server", "server", serverID, "error", err)
		s.writeError(w, r, http.StatusInternalServerError, fmt.Sprintf("Failed to disable server: %v", err))
		return
	}

	if async {
		s.logger.Debugw("Server disable dispatched asynchronously", "server", serverID)
	} else {
		s.logger.Debugw("Server disable completed synchronously", "server", serverID)
	}

	response := contracts.ServerActionResponse{
		Server:  serverID,
		Action:  "disable",
		Success: true,
		Async:   async,
	}

	s.writeSuccess(w, response)
}

// handleForceReconnectServers godoc
// @Summary Reconnect all servers
// @Description Force reconnection to all upstream MCP servers
// @Tags servers
// @Produce json
// @Security ApiKeyAuth
// @Security ApiKeyQuery
// @Param reason query string false "Reason for reconnection"
// @Success 200 {object} contracts.ServerActionResponse "All servers reconnected successfully"
// @Failure 500 {object} contracts.ErrorResponse "Internal server error"
// @Failure 403 {object} contracts.ErrorResponse "Forbidden (agent tokens cannot mutate servers)"
// @Router /api/v1/servers/reconnect [post]
func (s *Server) handleForceReconnectServers(w http.ResponseWriter, r *http.Request) {
	reason := r.URL.Query().Get("reason")

	if err := s.controller.ForceReconnectAllServers(reason); err != nil {
		s.logger.Errorw("Failed to trigger force reconnect for servers",
			"reason", reason,
			"error", err)
		s.writeError(w, r, http.StatusInternalServerError, fmt.Sprintf("Failed to reconnect servers: %v", err))
		return
	}

	response := contracts.ServerActionResponse{
		Server:  "*",
		Action:  "reconnect_all",
		Success: true,
	}

	s.writeSuccess(w, response)
}

// T073: handleRestartAll godoc
// @Summary Restart all servers
// @Description Restart all configured upstream MCP servers sequentially with partial failure handling
// @Tags servers
// @Produce json
// @Security ApiKeyAuth
// @Security ApiKeyQuery
// @Success 200 {object} management.BulkOperationResult "Bulk restart results with success/failure counts"
// @Failure 403 {object} contracts.ErrorResponse "Forbidden (management disabled)"
// @Failure 500 {object} contracts.ErrorResponse "Internal server error"
// @Router /api/v1/servers/restart_all [post]
func (s *Server) handleRestartAll(w http.ResponseWriter, r *http.Request) {
	// Get management service from controller
	mgmtSvc := s.controller.GetManagementService()
	if mgmtSvc == nil {
		s.logger.Error("Failed to get management service")
		s.writeError(w, r, http.StatusInternalServerError, "Management service not available")
		return
	}

	result, err := mgmtSvc.RestartAll(r.Context())
	if err != nil {
		s.logger.Errorw("RestartAll operation failed", "error", err)
		s.writeError(w, r, http.StatusInternalServerError, fmt.Sprintf("Failed to restart all servers: %v", err))
		return
	}

	s.writeSuccess(w, result)
}

// T074: handleEnableAll godoc
// @Summary Enable all servers
// @Description Enable all configured upstream MCP servers with partial failure handling
// @Tags servers
// @Produce json
// @Security ApiKeyAuth
// @Security ApiKeyQuery
// @Success 200 {object} management.BulkOperationResult "Bulk enable results with success/failure counts"
// @Failure 403 {object} contracts.ErrorResponse "Forbidden (management disabled)"
// @Failure 500 {object} contracts.ErrorResponse "Internal server error"
// @Router /api/v1/servers/enable_all [post]
func (s *Server) handleEnableAll(w http.ResponseWriter, r *http.Request) {
	// Get management service from controller
	mgmtSvc := s.controller.GetManagementService()
	if mgmtSvc == nil {
		s.logger.Error("Failed to get management service")
		s.writeError(w, r, http.StatusInternalServerError, "Management service not available")
		return
	}

	result, err := mgmtSvc.EnableAll(r.Context())
	if err != nil {
		s.logger.Errorw("EnableAll operation failed", "error", err)
		s.writeError(w, r, http.StatusInternalServerError, fmt.Sprintf("Failed to enable all servers: %v", err))
		return
	}

	s.writeSuccess(w, result)
}

// T075: handleDisableAll godoc
// @Summary Disable all servers
// @Description Disable all configured upstream MCP servers with partial failure handling
// @Tags servers
// @Produce json
// @Security ApiKeyAuth
// @Security ApiKeyQuery
// @Success 200 {object} management.BulkOperationResult "Bulk disable results with success/failure counts"
// @Failure 403 {object} contracts.ErrorResponse "Forbidden (management disabled)"
// @Failure 500 {object} contracts.ErrorResponse "Internal server error"
// @Router /api/v1/servers/disable_all [post]
func (s *Server) handleDisableAll(w http.ResponseWriter, r *http.Request) {
	// Get management service from controller
	mgmtSvc := s.controller.GetManagementService()
	if mgmtSvc == nil {
		s.logger.Error("Failed to get management service")
		s.writeError(w, r, http.StatusInternalServerError, "Management service not available")
		return
	}

	result, err := mgmtSvc.DisableAll(r.Context())
	if err != nil {
		s.logger.Errorw("DisableAll operation failed", "error", err)
		s.writeError(w, r, http.StatusInternalServerError, fmt.Sprintf("Failed to disable all servers: %v", err))
		return
	}

	s.writeSuccess(w, result)
}

// handleRestartServer godoc
// @Summary Restart an upstream server
// @Description Restart the connection to a specific upstream MCP server
// @Tags servers
// @Produce json
// @Security ApiKeyAuth
// @Security ApiKeyQuery
// @Param id path string true "Server ID or name"
// @Success 200 {object} contracts.ServerActionResponse "Server restarted successfully"
// @Failure 400 {object} contracts.ErrorResponse "Bad request"
// @Failure 404 {object} contracts.ErrorResponse "Server not found"
// @Failure 500 {object} contracts.ErrorResponse "Internal server error"
// @Failure 403 {object} contracts.ErrorResponse "Forbidden (agent tokens cannot mutate servers)"
// @Router /api/v1/servers/{id}/restart [post]
func (s *Server) handleRestartServer(w http.ResponseWriter, r *http.Request) {
	serverID := chi.URLParam(r, "id")
	if serverID == "" {
		s.writeError(w, r, http.StatusBadRequest, "Server ID required")
		return
	}

	// Try to use management service if available
	if mgmtSvc := s.controller.GetManagementService(); mgmtSvc != nil {
		err := mgmtSvc.RestartServer(r.Context(), serverID)

		if err != nil {
			// Check if error is OAuth-related (expected state, not a failure)
			errStr := err.Error()
			isOAuthError := strings.Contains(errStr, "OAuth authorization") ||
				strings.Contains(errStr, "oauth") ||
				strings.Contains(errStr, "authorization required") ||
				strings.Contains(errStr, "no valid token")

			if isOAuthError {
				// OAuth required is not a failure - restart succeeded but OAuth is needed
				s.logger.Infow("Server restart completed, OAuth login required",
					"server", serverID,
					"error", errStr)

				response := contracts.ServerActionResponse{
					Server:  serverID,
					Action:  "restart",
					Success: true,
					Async:   false,
				}
				s.writeSuccess(w, response)
				return
			}

			// Non-OAuth error - treat as failure
			s.logger.Errorw("Failed to restart server via management service", "server", serverID, "error", err)
			s.writeError(w, r, http.StatusInternalServerError, fmt.Sprintf("Failed to restart server: %v", err))
			return
		}

		response := contracts.ServerActionResponse{
			Server:  serverID,
			Action:  "restart",
			Success: true,
			Async:   false,
		}
		s.writeSuccess(w, response)
		return
	}

	// Fallback to legacy path
	// Use the new synchronous RestartServer method
	done := make(chan error, 1)
	restartCtx := context.WithoutCancel(r.Context())
	go func() {
		done <- s.restartServer(restartCtx, serverID)
	}()

	select {
	case err := <-done:
		if err != nil {
			// Check if error is OAuth-related (expected state, not a failure)
			errStr := err.Error()
			isOAuthError := strings.Contains(errStr, "OAuth authorization") ||
				strings.Contains(errStr, "oauth") ||
				strings.Contains(errStr, "authorization required") ||
				strings.Contains(errStr, "no valid token")

			if isOAuthError {
				// OAuth required is not a failure - restart succeeded but OAuth is needed
				s.logger.Infow("Server restart completed, OAuth login required",
					"server", serverID,
					"error", errStr)

				response := contracts.ServerActionResponse{
					Server:  serverID,
					Action:  "restart",
					Success: true,
					Async:   false,
				}
				s.writeSuccess(w, response)
				return
			}

			// Non-OAuth error - treat as failure
			s.logger.Errorw("Failed to restart server", "server", serverID, "error", err)
			s.writeError(w, r, http.StatusInternalServerError, fmt.Sprintf("Failed to restart server: %v", err))
			return
		}
		s.logger.Debugw("Server restart completed synchronously", "server", serverID)
	case <-time.After(35 * time.Second):
		// Longer timeout for restart (30s connect timeout + 5s buffer)
		s.logger.Debugw("Server restart executing asynchronously", "server", serverID)
		go func() {
			if err := <-done; err != nil {
				s.logger.Errorw("Asynchronous server restart failed", "server", serverID, "error", err)
			}
		}()
	}

	response := contracts.ServerActionResponse{
		Server:  serverID,
		Action:  "restart",
		Success: true,
		Async:   false,
	}

	s.writeSuccess(w, response)
}

// handleDiscoverServerTools godoc
// @Summary Discover tools for a specific server
// @Description Manually trigger tool discovery and indexing for a specific upstream MCP server. This forces an immediate refresh of the server's tool cache.
// @Tags servers
// @Produce json
// @Security ApiKeyAuth
// @Security ApiKeyQuery
// @Param id path string true "Server ID or name"
// @Success 200 {object} contracts.ServerActionResponse "Tool discovery triggered successfully"
// @Failure 400 {object} contracts.ErrorResponse "Bad request (missing server ID)"
// @Failure 404 {object} contracts.ErrorResponse "Server not found"
// @Failure 403 {object} contracts.ErrorResponse "Forbidden (agent tokens cannot discover tools)"
// @Failure 500 {object} contracts.ErrorResponse "Failed to discover tools"
// @Router /api/v1/servers/{id}/discover-tools [post]
func (s *Server) handleDiscoverServerTools(w http.ResponseWriter, r *http.Request) {
	// SECURITY (issues #873/#878): discover-tools is a write operation routing
	// through the same authoritative RefreshServerTools path as /refresh. The
	// agent-token gate lives in the route wrapper (requireServerOp) so it can
	// never drift from the MCP denylist; an agent blocked from 'refresh' cannot
	// bypass that restriction through this alias.
	serverID := chi.URLParam(r, "id")
	if serverID == "" {
		s.writeError(w, r, http.StatusBadRequest, "Server ID required")
		return
	}

	s.logger.Infow("Manual tool discovery triggered via API", "server", serverID)

	if err := s.controller.DiscoverServerTools(r.Context(), serverID); err != nil {
		s.logger.Errorw("Failed to discover tools for server", "server", serverID, "error", err)

		if strings.Contains(err.Error(), "not found") {
			s.writeError(w, r, http.StatusNotFound, fmt.Sprintf("Server not found: %s", serverID))
			return
		}

		s.writeError(w, r, http.StatusInternalServerError, fmt.Sprintf("Failed to discover tools: %v", err))
		return
	}

	response := contracts.ServerActionResponse{
		Server:  serverID,
		Action:  "discover_tools",
		Success: true,
		Async:   false,
	}
	s.writeSuccess(w, response)
}

// handleRefreshServer godoc
// @Summary Refresh a server's tools
// @Description Re-discover and re-index a specific upstream MCP server's tools without changing any security state. Alias of discover-tools, named for the upstream_servers 'refresh' operation; use it to make just-approved tools searchable immediately.
// @Tags servers
// @Produce json
// @Security ApiKeyAuth
// @Security ApiKeyQuery
// @Param id path string true "Server ID or name"
// @Success 200 {object} contracts.ServerActionResponse "Tool refresh triggered successfully"
// @Failure 400 {object} contracts.ErrorResponse "Bad request (missing server ID)"
// @Failure 404 {object} contracts.ErrorResponse "Server not found"
// @Failure 500 {object} contracts.ErrorResponse "Failed to refresh tools"
// @Failure 403 {object} contracts.ErrorResponse "Forbidden (agent tokens cannot refresh)"
// @Router /api/v1/servers/{id}/refresh [post]
func (s *Server) handleRefreshServer(w http.ResponseWriter, r *http.Request) {
	// SECURITY (issues #873/#878): 'refresh' is a write operation the MCP surface
	// blocks for agent tokens. The agent-token gate lives in the route wrapper
	// (requireServerOp) via the shared auth policy so REST cannot drift from MCP.
	serverID := chi.URLParam(r, "id")
	if serverID == "" {
		s.writeError(w, r, http.StatusBadRequest, "Server ID required")
		return
	}

	s.logger.Infow("Manual tool refresh triggered via API", "server", serverID)

	if err := s.controller.DiscoverServerTools(r.Context(), serverID); err != nil {
		s.logger.Errorw("Failed to refresh tools for server", "server", serverID, "error", err)

		if strings.Contains(err.Error(), "not found") {
			s.writeError(w, r, http.StatusNotFound, fmt.Sprintf("Server not found: %s", serverID))
			return
		}

		s.writeError(w, r, http.StatusInternalServerError, fmt.Sprintf("Failed to refresh tools: %v", err))
		return
	}

	response := contracts.ServerActionResponse{
		Server:  serverID,
		Action:  "refresh",
		Success: true,
		Async:   false,
	}
	s.writeSuccess(w, response)
}

func (s *Server) toggleServerAsync(ctx context.Context, serverID string, enabled bool) (bool, error) {
	errCh := make(chan error, 1)
	// The toggle may outlive the request (the handler answers 202 on a slow
	// one), so the caller's identity is kept and the cancellation dropped.
	toggleCtx := context.WithoutCancel(ctx)
	go func() {
		errCh <- s.enableServer(toggleCtx, serverID, enabled)
	}()

	select {
	case err := <-errCh:
		return false, err
	case <-time.After(asyncToggleTimeout):
		go func() {
			if err := <-errCh; err != nil {
				s.logger.Errorw("Asynchronous server toggle failed", "server", serverID, "enabled", enabled, "error", err)
			}
		}()
		return true, nil
	}
}

// handleServerLogin godoc
// @Summary Trigger OAuth login for server
// @Description Initiate OAuth authentication flow for a specific upstream MCP server. Returns structured OAuth start response with correlation ID for tracking.
// @Description A server that asked for its own sign-in (health.sign_in_url) is signed in only when the body echoes that URL as sign_in_url, after the user saw it; otherwise the answer is 409 with the URL in the error.
// @Tags servers
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Security ApiKeyQuery
// @Param id path string true "Server ID or name"
// @Description With no_browser true the daemon opens no browser for this login (also for the server's own sign-in page) and only returns auth_url; it never makes a headless daemon open one.
// @Param body body contracts.ServerLoginRequest false "Confirmed sign-in URL; no_browser to open no browser"
// @Success 200 {object} contracts.OAuthStartResponse "OAuth login initiated successfully"
// @Failure 400 {object} contracts.OAuthFlowError "OAuth error (client_id required, DCR failed, etc.)"
// @Failure 404 {object} contracts.ErrorResponse "Server not found"
// @Failure 409 {object} contracts.ErrorResponse "The server's own sign-in URL was not confirmed"
// @Failure 500 {object} contracts.ErrorResponse "Internal server error"
// @Failure 403 {object} contracts.ErrorResponse "Forbidden (agent tokens cannot mutate servers)"
// @Router /api/v1/servers/{id}/login [post]
func (s *Server) handleServerLogin(w http.ResponseWriter, r *http.Request) {
	serverID := chi.URLParam(r, "id")
	if serverID == "" {
		s.writeError(w, r, http.StatusBadRequest, "Server ID required")
		return
	}

	// Call management service TriggerOAuthLoginQuick (Spec 020 fix: returns actual browser status)
	mgmtSvc := s.controller.GetManagementService()
	if mgmtSvc == nil {
		s.logger.Error("Management service not available")
		s.writeError(w, r, http.StatusInternalServerError, "Management service not available")
		return
	}

	var req contracts.ServerLoginRequest
	if r.ContentLength != 0 {
		if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			s.writeError(w, r, http.StatusBadRequest, "Invalid request body")
			return
		}
	}
	var result *core.OAuthStartResult
	var err error
	opts := core.LoginOptions{NoBrowser: req.NoBrowser}
	if req.SignInURL != "" {
		result, err = mgmtSvc.OpenURLSignIn(r.Context(), serverID, req.SignInURL, opts)
	} else {
		result, err = mgmtSvc.TriggerOAuthLoginQuick(r.Context(), serverID, opts)
	}
	if err != nil {
		// The server's own sign-in page opens only once the caller confirms
		// the URL it shows the user; the message carries that URL. It may hold
		// one-time state, so it goes to the caller and not into the log.
		if errors.Is(err, core.ErrSignInNotConfirmed) {
			s.logger.Infow("Login refused: the caller did not confirm the server's sign-in page", "server", serverID)
			s.writeError(w, r, http.StatusConflict, err.Error())
			return
		}
		s.logger.Errorw("Failed to trigger OAuth login", "server", serverID, "error", err)

		// Spec 020: Check for structured OAuth errors and return them directly
		var oauthFlowErr *contracts.OAuthFlowError
		if errors.As(err, &oauthFlowErr) {
			// Add request ID from context for correlation
			oauthFlowErr.RequestID = reqcontext.GetRequestID(r.Context())
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			if encErr := json.NewEncoder(w).Encode(oauthFlowErr); encErr != nil {
				s.logger.Errorw("Failed to encode OAuth flow error response", "error", encErr)
			}
			return
		}

		var oauthValidationErr *contracts.OAuthValidationError
		if errors.As(err, &oauthValidationErr) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			if encErr := json.NewEncoder(w).Encode(oauthValidationErr); encErr != nil {
				s.logger.Errorw("Failed to encode OAuth validation error response", "error", encErr)
			}
			return
		}

		// Spec 123: the stored OAuth row cannot be decrypted; no login can
		// help until the key is restored or the row is deleted.
		if oauth.IsTokenUndecryptable(err) {
			s.writeError(w, r, http.StatusConflict, fmt.Sprintf("%s: %v", diagnostics.OAuthTokenUndecryptable, err))
			return
		}

		// Map errors to HTTP status codes (T019)
		if strings.Contains(err.Error(), "management disabled") || strings.Contains(err.Error(), "read-only") {
			s.writeError(w, r, http.StatusForbidden, err.Error())
			return
		}
		if strings.Contains(err.Error(), "not found") {
			s.writeError(w, r, http.StatusNotFound, fmt.Sprintf("Server not found: %s", serverID))
			return
		}
		s.writeError(w, r, http.StatusInternalServerError, fmt.Sprintf("Failed to trigger login: %v", err))
		return
	}

	// Phase 3 (Spec 020): Return OAuthStartResponse with actual browser status and auth_url
	correlationID := reqcontext.GetCorrelationID(r.Context())
	if correlationID == "" {
		correlationID = reqcontext.GetRequestID(r.Context())
	}

	// Use actual result from StartManualOAuthQuick
	browserOpened := result != nil && result.BrowserOpened
	authURL := ""
	browserError := ""
	if result != nil {
		authURL = result.AuthURL
		browserError = result.BrowserError
	}

	// Determine appropriate message based on browser status
	message := fmt.Sprintf("OAuth authentication started for server '%s'. Please complete authentication in browser.", serverID)
	if req.SignInURL != "" {
		message = fmt.Sprintf("Opened the sign-in page server '%s' asked for. Finish signing in in your browser.", serverID)
	}
	switch {
	case req.NoBrowser && !browserOpened && authURL != "":
		// Nothing was tried, so nothing failed (GH #2282).
		message = fmt.Sprintf("No browser opened, as asked. Open this URL to sign in: %s", authURL)
	case !browserOpened && authURL != "":
		message = fmt.Sprintf("Could not open browser automatically. Please open this URL manually: %s", authURL)
	}

	response := contracts.OAuthStartResponse{
		Success:       true,
		ServerName:    serverID,
		CorrelationID: correlationID,
		BrowserOpened: browserOpened,
		AuthURL:       authURL,
		BrowserError:  browserError,
		Message:       message,
	}

	s.writeSuccess(w, response)
}

// handleServerLogout godoc
// @Summary Clear OAuth token and disconnect server
// @Description Clear OAuth authentication token and disconnect a specific upstream MCP server. The server will need to re-authenticate before tools can be used again. The whole stored OAuth record goes, including a dynamically registered client, so the next sign-in registers a new one; this also works when no sign-in was completed. After the local logout the cleared token is revoked at the upstream's authorization server when its metadata lists a revocation_endpoint (RFC 7009, best effort, bounded); the response's revocation field reports the outcome, and a failed revocation does not fail the logout.
// @Tags servers
// @Produce json
// @Security ApiKeyAuth
// @Security ApiKeyQuery
// @Param id path string true "Server ID or name"
// @Success 200 {object} contracts.ServerActionResponse "OAuth logout completed successfully"
// @Failure 400 {object} contracts.ErrorResponse "Bad request (missing server ID)"
// @Failure 403 {object} contracts.ErrorResponse "Forbidden (management disabled or read-only mode)"
// @Failure 404 {object} contracts.ErrorResponse "Server not found"
// @Failure 500 {object} contracts.ErrorResponse "Internal server error"
// @Router /api/v1/servers/{id}/logout [post]
func (s *Server) handleServerLogout(w http.ResponseWriter, r *http.Request) {
	serverID := chi.URLParam(r, "id")
	if serverID == "" {
		s.writeError(w, r, http.StatusBadRequest, "Server ID required")
		return
	}

	// Call management service TriggerOAuthLogout
	mgmtSvc := s.controller.GetManagementService()
	if mgmtSvc == nil {
		s.logger.Error("Management service not available")
		s.writeError(w, r, http.StatusInternalServerError, "Management service not available")
		return
	}

	revocation, err := mgmtSvc.TriggerOAuthLogout(r.Context(), serverID)
	if err != nil {
		s.logger.Errorw("Failed to trigger OAuth logout", "server", serverID, "error", err)

		// Map errors to HTTP status codes
		if strings.Contains(err.Error(), "management disabled") || strings.Contains(err.Error(), "read-only") {
			s.writeError(w, r, http.StatusForbidden, err.Error())
			return
		}
		if strings.Contains(err.Error(), "not found") {
			s.writeError(w, r, http.StatusNotFound, fmt.Sprintf("Server not found: %s", serverID))
			return
		}
		s.writeError(w, r, http.StatusInternalServerError, fmt.Sprintf("Failed to trigger logout: %v", err))
		return
	}

	response := contracts.ServerActionResponse{
		Server:     serverID,
		Action:     "logout",
		Success:    true,
		Revocation: revocation,
	}

	s.writeSuccess(w, response)
}

// handleQuarantineServer godoc
// @Summary Quarantine a server
// @Description Place a specific upstream MCP server in quarantine to prevent tool execution
// @Tags servers
// @Produce json
// @Security ApiKeyAuth
// @Security ApiKeyQuery
// @Param id path string true "Server ID or name"
// @Success 200 {object} contracts.ServerActionResponse "Server quarantined successfully"
// @Failure 400 {object} contracts.ErrorResponse "Bad request (missing server ID)"
// @Failure 404 {object} contracts.ErrorResponse "Server not found"
// @Failure 500 {object} contracts.ErrorResponse "Internal server error"
// @Failure 403 {object} contracts.ErrorResponse "Forbidden (agent tokens cannot mutate servers)"
// @Router /api/v1/servers/{id}/quarantine [post]
func (s *Server) handleQuarantineServer(w http.ResponseWriter, r *http.Request) {
	serverID := chi.URLParam(r, "id")
	if serverID == "" {
		s.writeError(w, r, http.StatusBadRequest, "Server ID required")
		return
	}

	if err := s.quarantineServer(r.Context(), serverID, true); err != nil {
		s.logger.Errorw("Failed to quarantine server", "server", serverID, "error", err)
		s.writeError(w, r, http.StatusInternalServerError, fmt.Sprintf("Failed to quarantine server: %v", err))
		return
	}

	response := contracts.ServerActionResponse{
		Server:  serverID,
		Action:  "quarantine",
		Success: true,
	}

	s.writeSuccess(w, response)
}

// handleUnquarantineServer godoc
// @Summary Unquarantine a server
// @Description Remove a specific upstream MCP server from quarantine to allow tool execution
// @Tags servers
// @Produce json
// @Security ApiKeyAuth
// @Security ApiKeyQuery
// @Param id path string true "Server ID or name"
// @Param body body expectedIncarnationBody false "Optional incarnation of the reviewed server (Spec 116)"
// @Success 200 {object} contracts.ServerActionResponse "Server unquarantined successfully"
// @Failure 400 {object} contracts.ErrorResponse "Bad request (missing server ID)"
// @Failure 404 {object} contracts.ErrorResponse "Server not found"
// @Failure 409 {object} contracts.ErrorResponse "server_replaced: the server was removed or re-added since expected_incarnation"
// @Failure 500 {object} contracts.ErrorResponse "Internal server error"
// @Failure 403 {object} contracts.ErrorResponse "Forbidden (agent tokens cannot mutate servers)"
// @Router /api/v1/servers/{id}/unquarantine [post]
func (s *Server) handleUnquarantineServer(w http.ResponseWriter, r *http.Request) {
	serverID := chi.URLParam(r, "id")
	if serverID == "" {
		s.writeError(w, r, http.StatusBadRequest, "Server ID required")
		return
	}

	// Spec 116 FR-017: an optional {"expected_incarnation": n} binds the
	// unquarantine to the server the client reviewed (409 server_replaced).
	expected, err := readOptionalExpectedIncarnation(r)
	if err != nil {
		s.writeError(w, r, http.StatusBadRequest, fmt.Sprintf("Invalid request body: %v", err))
		return
	}
	if expected > 0 && s.incarnationController() != nil {
		err = s.quarantineServerAt(r.Context(), serverID, false, expected)
	} else {
		err = s.quarantineServer(r.Context(), serverID, false)
	}
	if err != nil {
		s.logger.Errorw("Failed to unquarantine server", "server", serverID, "error", err)
		// 409 server_replaced, 404 for a server that is not configured
		// (documented, review round 4), 500 otherwise.
		s.writeApprovalWriteError(w, r, err, "Failed to unquarantine server")
		return
	}

	response := contracts.ServerActionResponse{
		Server:  serverID,
		Action:  "unquarantine",
		Success: true,
	}

	s.writeSuccess(w, response)
}

// handleGetServerTools godoc
// @Summary Get tools for a server
// @Description Retrieve all available tools for a specific upstream MCP server
// @Tags servers
// @Produce json
// @Security ApiKeyAuth
// @Security ApiKeyQuery
// @Param id path string true "Server ID or name"
// @Success 200 {object} contracts.GetServerToolsResponse "Server tools retrieved successfully"
// @Failure 400 {object} contracts.ErrorResponse "Bad request (missing server ID)"
// @Failure 404 {object} contracts.ErrorResponse "Server not found"
// @Failure 409 {object} contracts.ErrorResponse "server_replaced: the server kept being removed or replaced while its tools were read"
// @Failure 500 {object} contracts.ErrorResponse "Internal server error"
// @Router /api/v1/servers/{id}/tools [get]
func (s *Server) handleGetServerTools(w http.ResponseWriter, r *http.Request) {
	serverID := chi.URLParam(r, "id")
	if serverID == "" {
		s.writeError(w, r, http.StatusBadRequest, "Server ID required")
		return
	}

	// NEW: Call management service instead of controller (T016)
	mgmtSvc := s.controller.GetManagementService()
	if mgmtSvc == nil {
		s.logger.Error("Management service not available")
		s.writeError(w, r, http.StatusInternalServerError, "Management service not available")
		return
	}

	// Spec 116 FR-017 (review round 1): the incarnation is read BEFORE the
	// tools, so a same-name replacement landing in between yields an older
	// incarnation (a decision is refused, 409) and never a newer one paired
	// with the old server's tools.
	// Review round 7: and re-read after them; rows whose server was removed
	// or replaced during the read are read again (readAtSettledIncarnation).
	var tools []map[string]interface{}
	incarnation, err := s.readAtSettledIncarnation(serverID, func() error {
		var rerr error
		tools, rerr = mgmtSvc.GetServerTools(r.Context(), serverID)
		return rerr
	})
	if errors.Is(err, errIncarnationUnsettled) {
		s.writeError(w, r, http.StatusConflict, err.Error())
		return
	}
	if err != nil {
		s.logger.Errorw("Failed to get server tools", "server", serverID, "error", err)

		// Map errors to HTTP status codes (T018)
		if strings.Contains(err.Error(), "not found") {
			s.writeError(w, r, http.StatusNotFound, fmt.Sprintf("Server not found: %s", serverID))
			return
		}
		s.writeError(w, r, http.StatusInternalServerError, fmt.Sprintf("Failed to get tools: %v", err))
		return
	}
	tools = filterProfileToolRows(s.controller, r.Context(), serverID, tools)

	// Convert + enrich (shared with the global tools endpoint, spec 050).
	// Hash pins are operator-tier only (Spec 098 T020).
	tier, _ := disclosureTier(r)
	typedTools := s.enrichServerTools(serverID, tools, tier == preflight.TierOperator, incarnation)

	// Sort: pending/changed tools first, then approved
	sort.SliceStable(typedTools, func(i, j int) bool {
		return toolApprovalPriority(typedTools[i].ApprovalStatus) < toolApprovalPriority(typedTools[j].ApprovalStatus)
	})

	for i := range typedTools {
		typedTools[i].ServerIncarnation = incarnation
	}

	response := contracts.GetServerToolsResponse{
		ServerName:  serverID,
		Tools:       typedTools,
		Count:       len(typedTools),
		Incarnation: incarnation,
	}

	s.writeSuccess(w, response)
}

// enrichServerTools converts generic upstream tools to typed tools and enriches
// each with approval status, per-tool disabled state, and config-denied state.
// Shared by the per-server tools endpoint and the global tools endpoint
// (spec 050). ServerName is forced to serverID so the global merge can attribute
// every tool to its server even if the upstream payload omits server_name.
//
// admin is true only for a request positively authenticated as an
// administrator (disclosureTier == TierOperator). It (Spec 098 T020)
// publishes the approval record's current hash as a preflight pin and (Spec
// 137 FR-020) the captured listing fields: icons, _meta, flags, the pending
// title and drop/invalid diagnostics. Callers derive it from the request's
// disclosure tier — never pass true unconditionally: the agent-token tier must
// not receive hashes (Spec 098 FR-013) or upstream text no review has
// approved (Spec 137 FR-013a).
//
// incarnation is the server incarnation the rows were read at (0 when the
// controller reports none); titles are read bound to it.
func (s *Server) enrichServerTools(serverID string, tools []map[string]interface{}, admin bool, incarnation int64) []contracts.Tool {
	discloseHash := admin
	typedTools := contracts.ConvertGenericToolsToTyped(tools)
	if admin {
		// ConvertGenericToolsToTyped emits exactly one typed tool per generic
		// row, in order.
		for i := range typedTools {
			if i >= len(tools) {
				break
			}
			if extras, ok := tools[i]["listing"].(*config.ToolListingExtras); ok {
				contracts.ApplyToolListingAdminFields(&typedTools[i], extras)
			}
		}
	}

	type configDeniedChecker interface {
		IsToolConfigDenied(serverName, toolName string) bool
	}
	configChecker, hasConfigChecker := s.controller.(configDeniedChecker)
	// Spec 137 FR-008: titles are taken from the approval record through the
	// runtime's servable gate when the response is built. A controller
	// without the projection serves no title (fail closed).
	titles, hasTitles := s.controller.(toolTitleProjector)

	enrichedCount := 0
	var firstErr error
	for i := range typedTools {
		typedTools[i].ServerName = serverID
		record, err := s.controller.GetToolApproval(serverID, typedTools[i].Name)
		if err == nil && record != nil {
			typedTools[i].ApprovalStatus = record.Status
			typedTools[i].Disabled = record.Disabled
			// Scan-gate hold evidence (spec 086 FR-018) — empty for tools that
			// are not held by trust_mode: scan and for pre-existing records.
			typedTools[i].HeldReason = record.HeldReason
			typedTools[i].HeldVerdict = record.HeldVerdict
			typedTools[i].HeldSignals = record.HeldSignals
			// Hash-pin authoring surface (Spec 098 FR-011). Same guard as the
			// preflight evaluator: operator tier only, and only when a hash is
			// actually stored — otherwise the field stays absent instead of
			// rendering a "sha256/v0:" placeholder.
			if discloseHash && record.CurrentHash != "" {
				typedTools[i].Hash = preflight.FormatPin(record.HashSchemaVersion, record.CurrentHash)
			}
			var tf contracts.ToolTitleFields
			// A row from the index fallback has no incarnation of its own;
			// its titles cannot be bound to it, so it gets none (fail closed).
			unverified, _ := tools[i]["titles_unverified"].(bool)
			if hasTitles && !unverified {
				tf = titleFieldsOf(titles.ToolTitlesAt(serverID, typedTools[i].Name, incarnation))
			}
			contracts.ApplyToolTitleFields(&typedTools[i], tf, admin)
			enrichedCount++
		} else if i == 0 {
			firstErr = err
		}
		if hasConfigChecker {
			typedTools[i].ConfigDenied = configChecker.IsToolConfigDenied(serverID, typedTools[i].Name)
		}
	}
	if firstErr != nil {
		s.logger.Debugw("Tool approval enrichment partial", "server", serverID, "enriched", enrichedCount, "total", len(typedTools), "error", firstErr)
	}
	return typedTools
}

// toolTitleProjector is the runtime's title projection (Spec 137 FR-008,
// FR-020): one tool's emitted and administrator title fields from ONE
// approval-record read through the servable gate, bound to the incarnation
// the rows were read at.
type toolTitleProjector interface {
	ToolTitlesAt(serverName, toolName string, incarnation int64) internalRuntime.ToolTitleReview
}

// titleFieldsOf converts the runtime projection (ApplyToolTitleFields decides
// who sees which field).
func titleFieldsOf(v internalRuntime.ToolTitleReview) contracts.ToolTitleFields {
	tf := contracts.ToolTitleFields{
		Title: v.Title, AnnotationsTitle: v.AnnotationsTitle,
		ApprovedTitle: v.ApprovedTitle, ApprovedAnnotationsTitle: v.ApprovedAnnotationsTitle,
		PendingTitle: v.PendingTitle, PendingAnnotationsTitle: v.PendingAnnotationsTitle,
	}
	if inv := v.TitleInvalid; inv != nil {
		tf.TitleInvalid = &contracts.ToolTitleInvalid{Reason: inv.Reason, Preview: inv.Preview}
	}
	if inv := v.AnnotationsTitleInvalid; inv != nil {
		tf.AnnotationsTitleInvalid = &contracts.ToolTitleInvalid{Reason: inv.Reason, Preview: inv.Preview}
	}
	return tf
}

// globalToolsUsageWindow is the fixed look-back window for the usage columns on
// the global tools page (spec 050). Not user-configurable in v1.
const globalToolsUsageWindow = 30 * 24 * time.Hour

// handleGetGlobalTools godoc
// @Summary List every tool across all servers
// @Description Consolidated, read-only listing of all tools from every configured server (including disabled servers and disabled/config-denied tools), enriched with approval state and 30-day usage. Backs the global Tools page and the CLI global `tools list` (spec 050, issue #437).
// @Tags tools
// @Produce json
// @Security ApiKeyAuth
// @Security ApiKeyQuery
// @Param client query string false "View-as (administrator only): the tools this client would see, each with its access verdict {visible, callable, reason} and profile_tier (Spec 108 FR-032)"
// @Param profile query string false "View-as: the tools this profile would expose. An administrator gets every row with a verdict; any other caller gets only the visible rows plus counts {visible, hidden} (Spec 108 FR-032)"
// @Success 200 {object} contracts.GlobalToolsResponse "All tools across all servers"
// @Failure 400 {object} contracts.ErrorResponse "Unsupported scope filter (token), both client and profile, or '-' on a tools filter"
// @Failure 403 {object} contracts.ErrorResponse "client= requires administrator credentials"
// @Failure 404 {object} contracts.ErrorResponse "Unknown or unreachable client / profile"
// @Failure 500 {object} contracts.ErrorResponse "Could not enumerate servers"
// @Router /api/v1/tools [get]
func (s *Server) handleGetGlobalTools(w http.ResponseWriter, r *http.Request) {
	// Spec 108 FR-032: GET /tools honours profile and client (view-as); the
	// other filters (`server`, `tool`, `status` ...) stay client-side per
	// url-filter-contract.md, and token is not a tools filter.
	if !rejectUnsupportedScopeFilters(w, r, "profile", "client") {
		return
	}
	viewAs, ok := s.parseViewAs(w, r)
	if !ok {
		return
	}
	var viewAsEval ViewAsEvaluator
	if viewAs != nil {
		if viewAsEval, ok = s.resolveViewAs(w, r, viewAs); !ok {
			return
		}
	}
	allServers, err := s.controller.GetAllServers()
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "Failed to enumerate servers")
		return
	}

	// Usage rollup is a single bounded pass over the activity log; a failure
	// here must not fail the whole page — usage columns just stay zero.
	usage, usageErr := s.controller.AggregateToolUsage(time.Now().Add(-globalToolsUsageWindow))
	if usageErr != nil {
		s.logger.Warnw("Global tools: usage aggregation failed, continuing without usage", "error", usageErr)
		usage = map[string]storage.ToolUsageStat{}
	}

	// Use the same management-service path as the per-server tools endpoint so
	// behaviour is consistent. A disabled / not-connected server reaches us as
	// an empty tool set (NOT an error) because disabling disconnects it, so it
	// contributes zero tools without being mislabelled as a failed server.
	// Quarantine is neither of those things -- a quarantined server stays
	// dialed for security inspection and status stays ready -- so it needs the
	// explicit guard in the loop below (#1064). Fall back to the controller
	// path when the management service is unavailable (keeps unit tests +
	// minimal deployments working).
	mgmtSvc := s.controller.GetManagementService()
	hasMgmt := mgmtSvc != nil
	getTools := func(name string) ([]map[string]interface{}, error) {
		if hasMgmt {
			return mgmtSvc.GetServerTools(r.Context(), name)
		}
		return s.controller.GetServerTools(name)
	}

	resp := contracts.GlobalToolsResponse{
		Tools: make([]contracts.Tool, 0, 256),
	}

	// Hash pins are operator-tier only (Spec 098 T020).
	tier, _ := disclosureTier(r)
	discloseHash := tier == preflight.TierOperator

	for _, srv := range allServers {
		name, _ := srv["name"].(string)
		if name == "" {
			continue
		}
		// #1166: without this, a token scoped to one server was denied the
		// inventory on GET /api/v1/servers and then handed a STRICTLY LARGER
		// one here — every server_name plus every tool name, description and
		// schema. Skipping is not a fetch failure, so it must not set
		// Partial / FailedServers.
		if !canSeeServer(r.Context(), name) {
			continue
		}
		// #1064: a quarantined server contributes nothing here -- its tools are
		// unreachable (SECURITY BLOCK at dispatch) and its descriptions are the
		// TPA payload #1061 removed from the index. Skipping is not a failure,
		// so it must not set Partial / FailedServers. Disabled servers still
		// appear, per the GlobalToolsResponse contract; the review surface
		// GET /api/v1/servers/{id}/tools is likewise untouched.
		if quarantined, _ := srv["quarantined"].(bool); quarantined {
			continue
		}

		// Spec 116 FR-017: the server's incarnation, read BEFORE its tools
		// (see handleGetServerTools). The controller's server projection
		// may not carry it, so ask the controller when the row has none.
		// Review round 7: when the controller reports incarnations, the rows
		// are returned only if the identity did not move across the read
		// (readAtSettledIncarnation); a server replaced throughout is
		// reported as a failed fetch rather than served under a stale stamp
		// or none.
		serverInc := incarnationField(srv)
		rowInc := serverInc
		var generic []map[string]interface{}
		var terr error
		if _, reads := s.controller.(serverIncarnationReader); reads {
			serverInc, terr = s.readAtSettledIncarnation(name, func() error {
				var rerr error
				generic, rerr = getTools(name)
				return rerr
			})
		} else {
			generic, terr = getTools(name)
		}
		// Review round 8 (#1064 + FR-017): the quarantine exclusion above
		// came from the enumeration row, read before the tools. When the
		// settled read moved to a replacement incarnation, that row
		// describes the removed server, not the one whose rows were read —
		// a quarantined replacement would contribute its inspection
		// definitions under its own valid stamp. Re-read the replacement's
		// row and apply the exclusion to it.
		if terr == nil && rowInc != 0 && serverInc != rowInc {
			current, found, lerr := s.serverRowAt(name, serverInc)
			switch {
			case lerr != nil || !found:
				terr = errIncarnationUnsettled
			default:
				if quarantined, _ := current["quarantined"].(bool); quarantined {
					continue
				}
			}
		}
		if terr != nil {
			// Spec edge case: a genuine fetch error — still return every tool
			// we could gather, flag the rest as partial.
			resp.Partial = true
			resp.FailedServers = append(resp.FailedServers, name)
			s.logger.Debugw("Global tools: server tools fetch failed", "server", name, "error", terr)
			continue
		}
		generic = filterProfileToolRows(s.controller, r.Context(), name, generic)

		typed := s.enrichServerTools(name, generic, discloseHash, serverInc)
		for i := range typed {
			typed[i].ServerIncarnation = serverInc
			if st, ok := usage[name+"\x00"+typed[i].Name]; ok {
				typed[i].Usage = st.Count
				if !st.LastUsed.IsZero() {
					lu := st.LastUsed
					typed[i].LastUsed = &lu
				}
			}
		}
		resp.Tools = append(resp.Tools, typed...)
	}

	// Spec 108 FR-032: view-as stamps each surviving row with the subject's
	// verdict AFTER the caller's own scope, its own profile and the
	// quarantine rule have removed rows (so a verdict never re-adds a row the
	// caller may not see). A non-administrator keeps only the visible rows and
	// gets counts; the stats below are recomputed over what is returned.
	if viewAsEval != nil {
		resp.Tools, resp.Counts = applyViewAs(viewAsEval, viewAs, resp.Tools)
	}

	for i := range resp.Tools {
		t := &resp.Tools[i]
		resp.Stats.Total++
		if t.Disabled || t.ConfigDenied {
			resp.Stats.Disabled++
		} else {
			resp.Stats.Enabled++
		}
		if t.ApprovalStatus == storage.ToolApprovalStatusPending || t.ApprovalStatus == storage.ToolApprovalStatusChanged {
			resp.Stats.PendingApproval++
		}
	}

	s.writeSuccess(w, resp)
}

// handleGetServerLogs godoc
// @Summary Get server logs
// @Description Retrieve log entries for a specific upstream MCP server
// @Tags servers
// @Produce json
// @Security ApiKeyAuth
// @Security ApiKeyQuery
// @Param id path string true "Server ID or name"
// @Param tail query int false "Number of log lines to retrieve" default(100)
// @Success 200 {object} contracts.GetServerLogsResponse "Server logs retrieved successfully"
// @Failure 400 {object} contracts.ErrorResponse "Bad request (missing server ID)"
// @Failure 404 {object} contracts.ErrorResponse "Server not found"
// @Failure 500 {object} contracts.ErrorResponse "Internal server error"
// @Router /api/v1/servers/{id}/logs [get]
func (s *Server) handleGetServerLogs(w http.ResponseWriter, r *http.Request) {
	// The {id} param is percent-decoded by decodeServerIDParam middleware on the
	// /servers/{id} subtree (MCP-1118), so a namespace/name server id such as
	// io.github.evidai/polymarket-guard reaches us already unescaped.
	serverID := chi.URLParam(r, "id")
	if serverID == "" {
		s.writeError(w, r, http.StatusBadRequest, "Server ID required")
		return
	}

	tailStr := r.URL.Query().Get("tail")
	tail := 100 // default
	if tailStr != "" {
		if parsed, err := strconv.Atoi(tailStr); err == nil && parsed > 0 {
			tail = parsed
		}
	}

	logEntries, err := s.controller.GetServerLogs(serverID, tail)
	if err != nil {
		if errors.Is(err, contracts.ErrServerNotFound) {
			s.writeError(w, r, http.StatusNotFound, fmt.Sprintf("Server not found: %s", serverID))
			return
		}
		s.logger.Errorw("Failed to get server logs", "server", serverID, "error", err)
		s.writeError(w, r, http.StatusInternalServerError, fmt.Sprintf("Failed to get logs: %v", err))
		return
	}

	response := contracts.GetServerLogsResponse{
		ServerName: serverID,
		Logs:       logEntries,
		Count:      len(logEntries),
	}

	s.writeSuccess(w, response)
}

// handleSearchTools godoc
// @Summary Search for tools
// @Description Search across all upstream MCP server tools using BM25 keyword search
// @Tags tools
// @Produce json
// @Security ApiKeyAuth
// @Security ApiKeyQuery
// @Param q query string true "Search query"
// @Param limit query int false "Maximum number of results" default(10) maximum(100)
// @Success 200 {object} contracts.SearchToolsResponse "Search results"
// @Failure 400 {object} contracts.ErrorResponse "Bad request (missing query parameter)"
// @Failure 500 {object} contracts.ErrorResponse "Internal server error"
// @Router /api/v1/index/search [get]
func (s *Server) handleSearchTools(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query().Get("q")
	if query == "" {
		s.writeError(w, r, http.StatusBadRequest, "Query parameter 'q' required")
		return
	}

	limitStr := r.URL.Query().Get("limit")
	limit := 10 // default
	if limitStr != "" {
		if parsed, err := strconv.Atoi(limitStr); err == nil && parsed > 0 && parsed <= 100 {
			limit = parsed
		}
	}

	var results []map[string]interface{}
	var err error
	profileSearchHandled := false
	if profileController, ok := s.controller.(profileToolVisibilityController); ok {
		inScope := func(serverName string) bool { return canSeeServer(r.Context(), serverName) }
		if auth.IsScopedCaller(r.Context()) {
			if ac := auth.AuthContextFromContext(r.Context()); ac != nil && len(ac.AllowedServers) == 0 {
				results, profileSearchHandled = []map[string]interface{}{}, true
			}
		}
		if !profileSearchHandled {
			results, profileSearchHandled, err = profileController.SearchToolsForProfile(r.Context(), query, limit, inScope)
		}
	}
	if !profileSearchHandled && auth.IsScopedCaller(r.Context()) {
		// #1166 / Spec 107 T075a: the MCP twin of this discovery surface
		// filters through serverInScope (internal/server/mcp_visibility.go);
		// this one used to post-filter a GLOBAL top-K, so a hidden server
		// that outranked an entitled one displaced it — and the caller's
		// response differed with whether the hidden server existed at all.
		// The scoped search filters BEFORE the ranked cut, exhaustively, so
		// the window is the top-`limit` of what the caller may see. An
		// entitlement that admits nothing fails closed without a search.
		ctx := r.Context()
		if ac := auth.AuthContextFromContext(ctx); ac != nil && len(ac.AllowedServers) == 0 {
			results = []map[string]interface{}{}
		} else {
			results, err = s.controller.SearchToolsScoped(query, limit, func(serverName string) bool {
				return canSeeServer(ctx, serverName)
			})
		}
	} else if !profileSearchHandled {
		results, err = s.controller.SearchTools(query, limit)
	}
	if err != nil {
		s.logger.Errorw("Failed to search tools", "query", query, "error", err)
		s.writeError(w, r, http.StatusInternalServerError, fmt.Sprintf("Search failed: %v", err))
		return
	}

	// Convert to typed search results
	typedResults := contracts.ConvertGenericSearchResultsToTyped(results)

	// Restore the bare-tool-name contract on this REST surface (#871). The index
	// read seams canonicalize the name to "server:tool" for the MCP discovery
	// path, but external consumers of /api/v1/index/search assemble the id
	// themselves from server_name + name — a prefixed name double-prefixes (e.g.
	// the D1 retrieval-regression scorer). Strip the server prefix here so the
	// REST envelope keeps its historical shape (bare name + separate server_name).
	for i := range typedResults {
		typedResults[i].Tool.Name = stripServerPrefix(typedResults[i].Tool.ServerName, typedResults[i].Tool.Name)
	}

	response := contracts.SearchToolsResponse{
		Query:   query,
		Results: typedResults,
		Total:   len(typedResults),
		Took:    "0ms", // TODO: Add timing measurement
	}

	s.writeSuccess(w, response)
}

// stripServerPrefix reverses index.CanonicalToolName for the REST index-search
// surface: given serverName "github" and name "github:create_issue" it returns
// "create_issue". Names without the "<serverName>:" prefix (already bare, or a
// missing server name) pass through unchanged.
func stripServerPrefix(serverName, name string) string {
	if serverName == "" {
		return name
	}
	return strings.TrimPrefix(name, serverName+":")
}

func (s *Server) handleSSEEvents(w http.ResponseWriter, r *http.Request) {
	refreshCallerContext := s.newSSECallerContextRefresher(r)
	// Set SSE headers first
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	// No Access-Control-Allow-Origin here: /events is a chi route on the same
	// router, so corsMiddleware already decided this response's CORS headers.
	// A second write would only be a place for the two policies to drift.
	w.Header().Set("X-Accel-Buffering", "no") // Disable nginx buffering

	// For HEAD requests, just return headers without body
	if r.Method == "HEAD" {
		w.WriteHeader(http.StatusOK)
		return
	}

	// Subscribe before the first flush. The client treats the initial comment as
	// proof that the stream is ready and may publish events immediately; if the
	// subscription is created after that flush, events in the gap are lost.
	statusCh := s.controller.StatusChannel()
	eventsCh := s.controller.SubscribeEvents()
	if eventsCh != nil {
		defer s.controller.UnsubscribeEvents(eventsCh)
	}

	// Write headers explicitly to establish response
	w.WriteHeader(http.StatusOK)

	// Check if flushing is supported (but don't store nil)
	flusher, canFlush := w.(http.Flusher)
	if !canFlush {
		s.logger.Warn("ResponseWriter does not support flushing, SSE may not work properly")
	}

	// Write initial SSE comment with retry hint to establish connection immediately
	fmt.Fprintf(w, ": SSE connection established\nretry: 5000\n\n")

	// Flush immediately after initial comment to ensure browser sees connection
	if canFlush {
		flusher.Flush()
	}

	// Add small delay to ensure browser processes the connection
	time.Sleep(100 * time.Millisecond)

	s.logger.Debugw("SSE connection established",
		"status_channel_nil", statusCh == nil,
		"events_channel_nil", eventsCh == nil)

	// FR-006: attention.changed is suppressed for THIS subscriber when its
	// narrowed id set did not move — a scoped caller's own view is what
	// matters, not the shared event's raw id set (two scoped subscribers with
	// different scopes must each get their own suppression decision).
	// lastAttentionItems is the whole list as of the last event (seeded at
	// connect, never sent); each event narrows it and the new list with the
	// caller as it is then.
	var lastAttentionItems []internalRuntime.AttentionEventItem

	// Create heartbeat ticker to keep connection alive
	heartbeat := time.NewTicker(sseHeartbeatInterval)
	defer heartbeat.Stop()

	// Send initial status
	// #1166: /events sits behind the same apiKeyAuthMiddleware as /servers, so
	// a scoped agent token can subscribe. Scoping /servers while leaving this
	// stream unfiltered closes the front door and leaves the window open.
	callerCtx, err := refreshCallerContext()
	if err != nil {
		s.logger.Warnw("Closing SSE stream after caller revalidation failed", "error", err)
		return
	}
	initialLiveStats := filterUpstreamStatsServers(callerCtx, s.controller.GetUpstreamStats())
	initialStatus := map[string]interface{}{
		"running":        s.controller.IsRunning(),
		"edition":        editionValue,
		"listen_addr":    s.controller.GetListenAddress(),
		"upstream_stats": initialLiveStats,
		"status":         withLiveUpstreamStats(callerCtx, s.controller.GetStatus(), initialLiveStats),
		"timestamp":      time.Now().Unix(),
		"started_at":     processStart.Unix(),
	}

	s.logger.Debugw("Sending initial SSE status event", "data", initialStatus)
	if err := s.writeSSEEvent(w, flusher, canFlush, "status", initialStatus); err != nil {
		s.logger.Errorw("Failed to write initial SSE event", "error", err)
		return
	}
	s.logger.Debug("Initial SSE status event sent successfully")

	callerCtx, err = refreshCallerContext()
	if err != nil {
		s.logger.Warnw("Closing SSE stream before initial attention snapshot", "error", err)
		return
	}
	// Send the same scoped snapshot used for duplicate suppression. An update
	// queued during setup may already be reflected in this snapshot.
	allAttention := s.controller.Attention()
	lastAttentionItems = internalRuntime.AttentionEventItems(allAttention)
	visibleAttention := filterAttentionItems(callerCtx, allAttention)
	initialIDs := make([]string, 0, len(visibleAttention))
	for _, item := range visibleAttention {
		initialIDs = append(initialIDs, item.ID)
	}
	// Administrators also follow content changes with stable ids (a count in
	// a summary; Spec 125 review round 2). For an administrator the visible
	// list is the whole list, so this equals the runtime's fingerprint of it.
	lastAttentionFingerprint := internalRuntime.AttentionFingerprint(visibleAttention)
	initialAttention := map[string]interface{}{
		"payload":   map[string]interface{}{"count": len(initialIDs), "ids": initialIDs},
		"timestamp": time.Now().Unix(),
	}
	if err := s.writeSSEEvent(w, flusher, canFlush, string(internalRuntime.EventTypeAttentionChanged), initialAttention); err != nil {
		s.logger.Errorw("Failed to write initial SSE attention event", "error", err)
		return
	}

	// Stream updates
	for {
		select {
		case <-r.Context().Done():
			return
		case <-heartbeat.C:
			// FR-005: the heartbeat is a frame like any other. On an
			// otherwise-idle connection (no status update, no runtime event)
			// it is the ONLY frame the server sends, so it must re-resolve
			// the caller context too — otherwise a disabled tenant's stream
			// never closes as long as nothing else happens to trigger a
			// refresh (cross-review round 2, chunk 3 P2). The ping payload
			// itself carries no identity data, so nothing here needs the
			// resolved context beyond the failure check.
			if _, err := refreshCallerContext(); err != nil {
				s.logger.Warnw("Closing SSE stream after caller revalidation failed", "error", err)
				return
			}
			// Send heartbeat ping to keep connection alive
			pingData := map[string]interface{}{
				"timestamp": time.Now().Unix(),
			}
			if err := s.writeSSEEvent(w, flusher, canFlush, "ping", pingData); err != nil {
				s.logger.Errorw("Failed to write SSE heartbeat", "error", err)
				return
			}
		case status, ok := <-statusCh:
			if !ok {
				return
			}
			callerCtx, err := refreshCallerContext()
			if err != nil {
				s.logger.Warnw("Closing SSE stream after caller revalidation failed", "error", err)
				return
			}

			// The channel snapshot is a point-in-time capture that never
			// passes through GetStatus(), so without this the stream's nested
			// stats stay stale for the life of the connection (#1084).
			eventLiveStats := filterUpstreamStatsServers(callerCtx, s.controller.GetUpstreamStats())
			response := map[string]interface{}{
				"running":        s.controller.IsRunning(),
				"edition":        editionValue,
				"listen_addr":    s.controller.GetListenAddress(),
				"upstream_stats": eventLiveStats,
				"status":         withLiveUpstreamStats(callerCtx, status, eventLiveStats),
				"timestamp":      time.Now().Unix(),
				"started_at":     processStart.Unix(),
			}

			if err := s.writeSSEEvent(w, flusher, canFlush, "status", response); err != nil {
				s.logger.Errorw("Failed to write SSE event", "error", err)
				return
			}
		case evt, ok := <-eventsCh:
			if !ok {
				eventsCh = nil
				continue
			}
			callerCtx, err := refreshCallerContext()
			if err != nil {
				s.logger.Warnw("Closing SSE stream after caller revalidation failed", "error", err)
				return
			}

			// #1166 — most event types name a server in a scalar field
			// rather than in the servers.changed embed, so a scoped caller
			// learned about servers it cannot see through activity, oauth and
			// security frames. Decided per subscriber, before rendering:
			// nothing is written back to the shared event.
			if !eventVisibleToCaller(callerCtx, evt) {
				continue
			}

			rendered := s.renderEventPayloadForCaller(callerCtx, evt)

			// FR-006: suppress attention.changed for this subscriber when its
			// narrowed id set has not changed since the last frame it
			// received (servers.changed carries no such suppression — every
			// coalesced change is meaningful to show).
			if evt.Type == internalRuntime.EventTypeAttentionChanged {
				ids, _ := rendered["ids"].([]string)
				current := attentionIDSet(ids)
				// Spec 125 review round 3: the previous list is narrowed with
				// the caller as it is NOW, not as it was at the last frame. A
				// reach change (re-pin, profile edit) publishes nothing, so a
				// set remembered under the old reach would differ from any
				// new narrowing and let the next unrelated event through.
				previous := attentionIDSet(attentionEventIDsFor(callerCtx, lastAttentionItems))
				items, _ := evt.Payload["items"].([]internalRuntime.AttentionEventItem)
				lastAttentionItems = items
				// An administrator also gets a frame when the content moved
				// with the same ids; a scoped caller only when its own
				// narrowed ids moved (FR-019a: the fingerprint covers items
				// it cannot see).
				admin := !auth.IsScopedCaller(callerCtx)
				fingerprint, _ := evt.Payload[internalRuntime.AttentionFingerprintKey].(string)
				contentMoved := admin && fingerprint != "" && fingerprint != lastAttentionFingerprint
				if admin && fingerprint != "" {
					lastAttentionFingerprint = fingerprint
				}
				if attentionIDSetsEqual(previous, current) && !contentMoved {
					continue
				}
			}

			eventPayload := map[string]interface{}{
				"payload":   s.maskEventPayload(rendered),
				"timestamp": evt.Timestamp.Unix(),
			}

			if err := s.writeSSEEvent(w, flusher, canFlush, string(evt.Type), eventPayload); err != nil {
				s.logger.Errorw("Failed to write runtime SSE event", "error", err)
				return
			}
		}
	}
}

// renderEventPayloadForCaller renders a runtime event for ONE SSE subscriber.
//
// The rule this function exists to obey: the payload map, and the
// []contracts.Server inside it, are built ONCE in
// runtime.buildServersChangedPayload and fanned out BY POINTER to every
// subscriber (internal/runtime/event_bus.go publishEvent). Other SSE
// goroutines - the admin Web UI, the Swift tray - are concurrently inside
// json.Marshal on that same map. So a per-connection view is RENDERED into a
// fresh map and a fresh slice; nothing here ever writes into evt.Payload.
// Editing it in place would (a) empty the admin's server list, because the Web
// UI's mergeServers treats each payload as authoritative and deletes absent
// fields, and (b) be an unsynchronised concurrent map write, which Go turns
// into a fatal error that takes the whole core down for every client.
//
// review.changed batches keep only the server names visible to a scoped
// subscriber. eventVisibleToCaller has already suppressed empty scoped batches.
// For servers.changed, there are three further narrowings:
//
//   - #1166 - the coalescer extras that NAME a server ("server": "beta") are
//     removed when the caller may not enumerate it. That extra survived the
//     original embed filter, and on the notify-only path it was the entire
//     payload.
//   - #1166 - a scoped caller gets only the servers it may enumerate, with
//     `stats` recomputed so total_servers is not a count oracle for the rest.
//   - #1167 - a caller who MAY see raw values gets the embed dropped entirely
//     (notify-only). The bus masks this payload unconditionally now, because a
//     payload produced once for a mixed-privilege audience has no caller to
//     gate against and must be masked for the least-privileged member of that
//     audience. Handing an admin the masked embed while GET /api/v1/servers
//     hands them the real one would make the UI's authoritative merge flicker
//     between the two, so the embed is degraded to the notify-only shape
//     buildServersChangedPayload already documents as its fallback, and the
//     client re-fetches through the gated REST door. Costs one extra GET per
//     coalescing window, and only when reveal_secret_headers is on.
func (s *Server) renderEventPayloadForCaller(ctx context.Context, evt internalRuntime.Event) map[string]interface{} {
	payload := renderActivityAttributionForCaller(ctx, evt.Type, renderPolicyRuleForCaller(ctx, evt.Type, evt.Payload))
	// activity.config_change carries a depends_on edit's service names.
	payload = withoutServiceNames(ctx, payload)
	if evt.Type == internalRuntime.EventTypeAttentionChanged {
		return renderAttentionChangedForCaller(ctx, payload)
	}
	if evt.Type == internalRuntime.EventTypeActiveProfileChanged {
		return s.renderActiveProfileChangedForCaller(ctx, payload)
	}
	if evt.Type == internalRuntime.EventTypeReviewChanged && auth.IsScopedCaller(ctx) {
		if names, ok := payload["servers"].([]string); ok {
			var visible []string
			for _, name := range names {
				if canSeeReviewServer(ctx, name) {
					visible = append(visible, name)
				}
			}
			return map[string]any{"servers": visible}
		}
	}
	if evt.Type != internalRuntime.EventTypeServersChanged || len(payload) == 0 {
		return payload
	}

	if s.revealSecrets(ctx) {
		out := make(map[string]interface{}, len(payload))
		for k, v := range payload {
			if k == "servers" || k == "stats" {
				continue
			}
			out[k] = v
		}
		return out
	}

	if !auth.IsScopedCaller(ctx) {
		return payload
	}

	// The coalescer's extras name the server whose change won the window
	// ("server": "beta"), so narrowing the embed alone left the name on the
	// wire beside it — and on the notify-only path (ListServers failed
	// upstream, so there is no embed) that extra was the WHOLE payload. The
	// copy is unconditional now for that reason: there is always something to
	// scope, embed or not.
	//
	// Spec 118 review: the extras that travel WITH a hidden identity describe
	// that hidden server's change — `added` / `modified` / `removed`
	// (tools_changed), `approved_count`, `changed`, `blocked_count`,
	// `approved_by` and the like — so withholding the name alone left "a
	// server you cannot see just gained 3 tools" on the wire, the same count
	// oracle the embed narrowing exists to close. When an identity is
	// withheld, every extra goes with it; only the renderable state (`servers`,
	// `stats`) and the coalescer's `reason` survive.
	hiddenIdentity := false
	for k, v := range payload {
		if isOutOfScopeIdentityField(ctx, k, v) {
			hiddenIdentity = true
			break
		}
	}
	out := make(map[string]interface{}, len(payload))
	for k, v := range payload {
		if hiddenIdentity && k != "servers" && k != "stats" && k != "reason" {
			continue
		}
		out[k] = v
	}

	servers, ok := payload["servers"].([]contracts.Server)
	if !ok {
		// Notify-only payload (ListServers failed upstream) - no embed to
		// narrow, but the extras above still were.
		return out
	}
	scoped := visibleServers(ctx, servers)
	out["servers"] = scoped
	if stats, ok := payload["stats"].(*contracts.ServerStats); ok && stats != nil {
		recomputed := recomputeServerStats(ctx, scoped, *stats)
		out["stats"] = &recomputed
	}
	return out
}

// renderActiveProfileChangedForCaller is the SSE twin of GET /profiles/active
// (Spec 118 FR-009, cross-review round 1): the event carries the server-level
// slug that door withholds from a scoped caller unless the profile is one the
// caller may select (its own pin with visible reach; for an unpinned scoped
// caller, a profile its grant reaches). The push form must not hand over what
// the pull form refuses, so a scoped subscriber gets `""` for a slug it may
// not learn — the same "refetch /profiles/active" invalidation, carrying
// nothing. Administrators receive the payload untouched. Fails closed on a
// config-read failure, as the door does.
func (s *Server) renderActiveProfileChangedForCaller(ctx context.Context, payload map[string]interface{}) map[string]interface{} {
	if !auth.IsScopedCaller(ctx) {
		return payload
	}
	slug, _ := payload["active_profile"].(string)
	if slug != "" {
		cfg, err := s.controller.GetConfig()
		if err == nil && cfg != nil && profileReachable(ctx, cfg, slug) {
			return payload
		}
	}
	out := make(map[string]interface{}, len(payload))
	for k, v := range payload {
		out[k] = v
	}
	out["active_profile"] = ""
	return out
}

// eventPayloadTextFields are the runtime-event payload keys whose PRESENCE
// marks an event as carrying a tool call's own text. They are the trigger for
// masking, not its scope: once an event qualifies, every string in it is
// masked, because the payload shape keeps growing (`detection_text` is the raw
// pre-encoding response, `intent` is agent-authored prose, `response` is
// `any` on the internal-call and prompt paths) and a key-name allowlist would
// leak each new field until someone remembered to add it.
var eventPayloadTextFields = []string{"arguments", "response", "error", "error_message", "detection_text", "intent", "result"}

// maskEventPayload sanitises a runtime event before it is streamed to an SSE
// subscriber.
//
// Activity events carry the call's arguments and response verbatim, and they
// are emitted at completion time — BEFORE the asynchronous detector has a
// verdict — so the flag-gated masking the activity API uses has nothing to key
// on here. Masking runs unconditionally instead: the alternative is that every
// SSE consumer (Web UI, tray, `mcpproxy activity watch`) receives the same
// credential the activity drawer was fixed for (audit F13).
//
// Nothing is dropped: an identifier the UI renders (server, tool, status,
// duration) is not a secret and survives the sweep unchanged, and an event with
// none of the trigger fields is returned exactly as it came in — so a status or
// config event costs one map lookup.
//
// The input map belongs to the event bus and is shared with every other
// subscriber, so it is never edited in place.
func (s *Server) maskEventPayload(payload map[string]interface{}) map[string]interface{} {
	if s.sensitiveMasker == nil || len(payload) == 0 {
		return payload
	}

	relevant := false
	for _, field := range eventPayloadTextFields {
		if _, ok := payload[field]; ok {
			relevant = true
			break
		}
	}
	if !relevant {
		return payload
	}

	// Strip MCPProxy's own injected identity before the sweep; masking would
	// leave `_auth_user_email` readable (it is not secret-shaped) and it does
	// not belong in a payload view either.
	stripped := make(map[string]interface{}, len(payload))
	for key, value := range payload {
		stripped[key] = value
	}
	if args, ok := stripped["arguments"].(map[string]interface{}); ok {
		stripped["arguments"] = security.StripInternalArgs(args)
	}

	return s.sensitiveMasker.MaskArguments(stripped)
}

func (s *Server) writeSSEEvent(w http.ResponseWriter, flusher http.Flusher, canFlush bool, event string, data interface{}) error {
	jsonData, err := json.Marshal(data)
	if err != nil {
		return err
	}

	// Write SSE formatted event
	_, err = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, string(jsonData))
	if err != nil {
		return err
	}

	// Force flush using pre-validated flusher
	if canFlush {
		flusher.Flush()
	}

	return nil
}

// Secrets management handlers

func (s *Server) handleGetSecretRefs(w http.ResponseWriter, r *http.Request) {
	// #1166 round 10 (P5): DENIED to a non-admin caller. Values are masked, so
	// this enumerates rather than discloses — but it enumerates every keyring
	// and env secret reference in the whole configuration, including the ones
	// belonging to servers the caller may not know exist, and the reference
	// text names them. It is a strictly narrower view of the document
	// GET /api/v1/config already answers 403 for.
	if !s.requireAdminRead(w, r, secretsInventoryDenialMessage) {
		return
	}

	resolver := s.controller.GetSecretResolver()
	if resolver == nil {
		s.writeError(w, r, http.StatusInternalServerError, "Secret resolver not available")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	// Get all secret references from available providers
	refs, err := resolver.ListAll(ctx)
	if err != nil {
		s.logger.Errorw("Failed to list secret references", "error", err)
		s.writeError(w, r, http.StatusInternalServerError, "Failed to list secret references")
		return
	}

	// Mask the response for security - never return actual secret values
	maskedRefs := make([]map[string]interface{}, len(refs))
	for i, ref := range refs {
		maskedRefs[i] = map[string]interface{}{
			"type":     ref.Type,
			"name":     ref.Name,
			"original": ref.Original,
		}
	}

	response := map[string]interface{}{
		"refs":  maskedRefs,
		"count": len(refs),
	}

	s.writeSuccess(w, response)
}

func (s *Server) handleMigrateSecrets(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		s.writeError(w, r, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}

	resolver := s.controller.GetSecretResolver()
	if resolver == nil {
		s.writeError(w, r, http.StatusInternalServerError, "Secret resolver not available")
		return
	}

	// Get current configuration
	cfg := s.controller.GetCurrentConfig()
	if cfg == nil {
		s.writeError(w, r, http.StatusInternalServerError, "Configuration not available")
		return
	}

	// Analyze configuration for potential secrets
	analysis := resolver.AnalyzeForMigration(cfg)

	// Mask actual values in the response for security
	for i := range analysis.Candidates {
		analysis.Candidates[i].Value = secret.MaskSecretValue(analysis.Candidates[i].Value)
	}

	response := map[string]interface{}{
		"analysis":  analysis,
		"dry_run":   true, // Always dry run via API for security
		"timestamp": time.Now().Unix(),
	}

	s.writeSuccess(w, response)
}

func (s *Server) handleGetConfigSecrets(w http.ResponseWriter, r *http.Request) {
	// Same document as /secrets/refs, projected through the config instead of
	// the providers, and denied for the same reason (P5).
	if !s.requireAdminRead(w, r, secretsInventoryDenialMessage) {
		return
	}

	resolver := s.controller.GetSecretResolver()
	if resolver == nil {
		s.writeError(w, r, http.StatusInternalServerError, "Secret resolver not available")
		return
	}

	// Get current configuration
	cfg := s.controller.GetCurrentConfig()
	if cfg == nil {
		s.writeError(w, r, http.StatusInternalServerError, "Configuration not available")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	// Extract config-referenced secrets and environment variables
	configSecrets, err := resolver.ExtractConfigSecrets(ctx, cfg)
	if err != nil {
		s.logger.Errorw("Failed to extract config secrets", "error", err)
		s.writeError(w, r, http.StatusInternalServerError, "Failed to extract config secrets")
		return
	}

	// FR-065: report whether the OS keyring is usable so the Paste/Manual/
	// Catalog secret toggle can disable itself with the reason instead of
	// failing silently on Add.
	configSecrets.KeyringAvailable, configSecrets.KeyringReason = resolver.KeyringAvailability()

	s.writeSuccess(w, configSecrets)
}

// handleSetSecret godoc
// @Summary      Store a secret in OS keyring
// @Description  Stores a secret value in the operating system's secure keyring. The secret can then be referenced in configuration using ${keyring:secret-name} syntax. Automatically notifies runtime to restart affected servers.
// @Tags         secrets
// @Accept       json
// @Produce      json
// @Success      200     {object}  map[string]interface{}      "Secret stored successfully with reference syntax"
// @Failure      400     {object}  contracts.ErrorResponse     "Invalid JSON payload, missing name/value, or unsupported type"
// @Failure      401     {object}  contracts.ErrorResponse     "Unauthorized - missing or invalid API key"
// @Failure      405     {object}  contracts.ErrorResponse     "Method not allowed"
// @Failure      500     {object}  contracts.ErrorResponse     "Secret resolver not available or failed to store secret"
// @Security     ApiKeyAuth
// @Security     ApiKeyQuery
// @Router       /api/v1/secrets [post]
func (s *Server) handleSetSecret(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		s.writeError(w, r, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}

	resolver := s.controller.GetSecretResolver()
	if resolver == nil {
		s.writeError(w, r, http.StatusInternalServerError, "Secret resolver not available")
		return
	}

	var request struct {
		Name  string `json:"name"`
		Value string `json:"value"`
		Type  string `json:"type"`
	}

	if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
		s.writeError(w, r, http.StatusBadRequest, "Invalid JSON payload")
		return
	}

	if request.Name == "" {
		s.writeError(w, r, http.StatusBadRequest, "Secret name is required")
		return
	}

	if request.Value == "" {
		s.writeError(w, r, http.StatusBadRequest, "Secret value is required")
		return
	}

	// Default to keyring if type not specified
	if request.Type == "" {
		request.Type = secretTypeKeyring
	}

	// Only allow keyring type for security
	if request.Type != secretTypeKeyring {
		s.writeError(w, r, http.StatusBadRequest, "Only keyring type is supported")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	ref := secret.Ref{
		Type: request.Type,
		Name: request.Name,
	}

	err := resolver.Store(ctx, ref, request.Value)
	if err != nil {
		s.logger.Errorw("Failed to store secret", "name", request.Name, "error", err)
		s.writeError(w, r, http.StatusInternalServerError, fmt.Sprintf("Failed to store secret: %v", err))
		return
	}

	// Notify runtime that secrets changed (this will restart affected servers)
	if runtime := s.controller; runtime != nil {
		if err := runtime.NotifySecretsChanged(ctx, "store", request.Name); err != nil {
			s.logger.Warnw("Failed to notify runtime of secret change",
				"name", request.Name,
				"error", err)
		}
	}

	s.writeSuccess(w, map[string]interface{}{
		"message":   fmt.Sprintf("Secret '%s' stored successfully in %s", request.Name, request.Type),
		"name":      request.Name,
		"type":      request.Type,
		"reference": fmt.Sprintf("${%s:%s}", request.Type, request.Name),
	})
}

// handleDeleteSecret godoc
// @Summary      Delete a secret from OS keyring
// @Description  Deletes a secret from the operating system's secure keyring. Automatically notifies runtime to restart affected servers. Only keyring type is supported for security.
// @Tags         secrets
// @Produce      json
// @Param        name   path      string                  true   "Name of the secret to delete"
// @Param        type   query     string                  false  "Secret type (only 'keyring' supported, defaults to 'keyring')"
// @Success      200    {object}  map[string]interface{}  "Secret deleted successfully"
// @Failure      400    {object}  contracts.ErrorResponse "Missing secret name or unsupported type"
// @Failure      401    {object}  contracts.ErrorResponse "Unauthorized - missing or invalid API key"
// @Failure      405    {object}  contracts.ErrorResponse "Method not allowed"
// @Failure      500    {object}  contracts.ErrorResponse "Secret resolver not available or failed to delete secret"
// @Security     ApiKeyAuth
// @Security     ApiKeyQuery
// @Router       /api/v1/secrets/{name} [delete]
func (s *Server) handleDeleteSecret(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodDelete {
		s.writeError(w, r, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}

	resolver := s.controller.GetSecretResolver()
	if resolver == nil {
		s.writeError(w, r, http.StatusInternalServerError, "Secret resolver not available")
		return
	}

	// chi routes on RawPath only when Go set it (the client's encoding differs
	// from the default one); then {name} is still encoded and must be decoded
	// once. Otherwise chi already matched the decoded Path, and decoding again
	// would turn a literal "a%41" into "aA" and delete the wrong entry.
	name := chi.URLParam(r, "name")
	if r.URL.RawPath != "" {
		name = decodePathParam(name)
	}
	if name == "" {
		s.writeError(w, r, http.StatusBadRequest, "Secret name is required")
		return
	}

	// Get optional type from query parameter, default to keyring
	secretType := r.URL.Query().Get("type")
	if secretType == "" {
		secretType = secretTypeKeyring
	}

	// Only allow keyring type for security
	if secretType != secretTypeKeyring {
		s.writeError(w, r, http.StatusBadRequest, "Only keyring type is supported")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	ref := secret.Ref{
		Type: secretType,
		Name: name,
	}

	err := resolver.Delete(ctx, ref)
	if err != nil {
		s.logger.Errorw("Failed to delete secret", "name", name, "error", err)
		s.writeError(w, r, http.StatusInternalServerError, fmt.Sprintf("Failed to delete secret: %v", err))
		return
	}

	// Notify runtime that secrets changed (this will restart affected servers)
	if runtime := s.controller; runtime != nil {
		if err := runtime.NotifySecretsChanged(ctx, "delete", name); err != nil {
			s.logger.Warnw("Failed to notify runtime of secret deletion",
				"name", name,
				"error", err)
		}
	}

	s.writeSuccess(w, map[string]interface{}{
		"message": fmt.Sprintf("Secret '%s' deleted successfully from %s", name, secretType),
		"name":    name,
		"type":    secretType,
	})
}

// Diagnostics handler

// handleGetDiagnostics godoc
// @Summary Get health diagnostics
// @Description Get comprehensive health diagnostics including upstream errors, OAuth requirements, missing secrets, and Docker status
// @Tags diagnostics
// @Produce json
// @Security ApiKeyAuth
// @Security ApiKeyQuery
// @Success 200 {object} contracts.Diagnostics "Health diagnostics"
// @Failure 500 {object} contracts.ErrorResponse "Internal server error"
// @Router /api/v1/diagnostics [get]
// @Router /api/v1/doctor [get]
func (s *Server) handleGetDiagnostics(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		s.writeError(w, r, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}

	// Try to use management service if available
	if mgmtSvc := s.controller.GetManagementService(); mgmtSvc != nil {
		diag, err := mgmtSvc.Doctor(r.Context())

		if err != nil {
			s.logger.Errorw("Failed to get diagnostics via management service", "error", err)
			s.writeError(w, r, http.StatusInternalServerError, "Failed to get diagnostics")
			return
		}

		// Spec 042: aggregate doctor results into the telemetry registry.
		recordDoctorTelemetry(s.telemetryRegistry, diag)

		s.writeSuccess(w, diag)
		return
	}

	// Fallback to legacy path if management service not available
	genericServers, err := s.controller.GetAllServers()
	if err != nil {
		s.logger.Errorw("Failed to get servers for diagnostics", "error", err)
		s.writeError(w, r, http.StatusInternalServerError, "Failed to get servers")
		return
	}

	// Convert to typed servers
	servers := contracts.ConvertGenericServersToTyped(genericServers)

	// #1166: scope the inventory before anything is derived from it, so the
	// per-server error/oauth/secret detail below cannot describe a server the
	// caller may not know exists.
	servers = visibleServers(r.Context(), servers)

	// Issue #872: last_error can echo the full upstream URL, including query
	// credentials. Scrub it before surfacing on the doctor route unless the
	// operator opted out via reveal_secret_headers AND the caller is an
	// authenticated admin (#1167 — this read the flag alone with `r` in scope).
	reveal := s.revealSecrets(r.Context())

	// Collect diagnostics (legacy format)
	var upstreamErrors []contracts.DiagnosticIssue
	var oauthRequired []string
	var missingSecrets []contracts.MissingSecret
	var runtimeWarnings []contracts.DiagnosticIssue

	now := time.Now()

	// Check for upstream errors
	for _, server := range servers {
		if server.LastError != "" {
			errMsg := server.LastError
			if !reveal {
				// Round 8 finding 2: the ONE shared free-text rule.
				errMsg = oauth.ScrubUpstreamText(errMsg)
			}
			upstreamErrors = append(upstreamErrors, contracts.DiagnosticIssue{
				Type:      "error",
				Category:  "connection",
				Server:    server.Name,
				Title:     "Server Connection Error",
				Message:   errMsg,
				Timestamp: now,
				Severity:  "high",
				Metadata: map[string]interface{}{
					"protocol": server.Protocol,
					"enabled":  server.Enabled,
				},
			})
		}

		// Check for OAuth requirements
		if server.OAuth != nil && !server.Authenticated {
			oauthRequired = append(oauthRequired, server.Name)
		}

		// Check for missing secrets
		missingSecrets = append(missingSecrets, s.checkMissingSecrets(server)...)
	}

	totalIssues := len(upstreamErrors) + len(oauthRequired) + len(missingSecrets) + len(runtimeWarnings)

	response := contracts.DiagnosticsResponse{
		UpstreamErrors:  upstreamErrors,
		OAuthRequired:   oauthRequired,
		MissingSecrets:  missingSecrets,
		RuntimeWarnings: runtimeWarnings,
		TotalIssues:     totalIssues,
		LastUpdated:     now,
	}

	s.writeSuccess(w, response)
}

// handleGetTelemetryPayload godoc
// @Summary Preview next telemetry heartbeat payload
// @Description Render the exact JSON heartbeat payload that mcpproxy would next send to the telemetry endpoint, without making a network call. Counters in the payload reflect the current in-memory state. Spec 042.
// @Tags telemetry
// @Produce json
// @Security ApiKeyAuth
// @Security ApiKeyQuery
// @Success 200 {object} contracts.SuccessResponse "Telemetry heartbeat payload"
// @Failure 403 {object} contracts.ErrorResponse "Agent tokens cannot read the deployment telemetry payload"
// @Failure 503 {object} contracts.ErrorResponse "Telemetry service unavailable"
// @Router /api/v1/telemetry/payload [get]
func (s *Server) handleGetTelemetryPayload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		s.writeError(w, r, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}

	// #1166 round 10 (P4): DENIED to a non-admin caller. The heartbeat is a
	// fleet-wide census — server_count, connected_server_count, tool_count,
	// server_docker_isolated_count — computed over the whole inventory with no
	// per-server breakdown to project. It is the exact count oracle this branch
	// removed from GET /api/v1/status, reachable through a preview route.
	if !s.requireAdminRead(w, r, telemetryPayloadDenialMessage) {
		return
	}

	if s.telemetryPayloadProvider == nil {
		s.writeError(w, r, http.StatusServiceUnavailable, "telemetry service unavailable")
		return
	}

	svc := s.telemetryPayloadProvider()
	if svc == nil {
		s.writeError(w, r, http.StatusServiceUnavailable, "telemetry service unavailable")
		return
	}

	payload := svc.BuildPayload()
	s.writeSuccess(w, payload)
}

// handleGetTokenStats godoc
// @Summary Get token savings statistics
// @Description Retrieve token savings statistics across all servers and sessions
// @Tags stats
// @Produce json
// @Security ApiKeyAuth
// @Security ApiKeyQuery
// @Success 200 {object} contracts.SuccessResponse "Token statistics"
// @Failure 403 {object} contracts.ErrorResponse "Agent tokens cannot read deployment-wide token statistics"
// @Failure 500 {object} contracts.ErrorResponse "Internal server error"
// @Router /api/v1/stats/tokens [get]
func (s *Server) handleGetTokenStats(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		s.writeError(w, r, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}

	// #1166 follow-up (G3): DENIED to a non-admin caller, not filtered.
	//
	// contracts.ServerTokenMetrics.PerServerToolListSizes is a map keyed by
	// EVERY configured server name — a complete inventory enumeration, which is
	// the exact thing GET /api/v1/servers now withholds. Projecting the map
	// through canSeeServer would not be enough: the scalars beside it
	// (SavedTokens, SavedTokensPercentage, the baseline sizes) are computed over
	// the whole fleet and cannot be re-derived per server, so a scoped caller
	// would still hold a cross-tenant oracle in numbers that merely LOOKED
	// filtered. recomputeServerStats already takes the same position on the same
	// struct — it DROPS TokenMetrics from GET /api/v1/servers rather than report
	// it wrongly — and this route is nothing but that struct, so the consistent
	// answer for the whole document is the one /api/v1/config gets: 403.
	if !s.requireAdminRead(w, r, "Agent tokens cannot read deployment-wide token statistics") {
		return
	}

	tokenStats, err := s.controller.GetTokenSavings()
	if err != nil {
		s.logger.Errorw("Failed to calculate token savings", "error", err)
		s.writeError(w, r, http.StatusInternalServerError, fmt.Sprintf("Failed to calculate token savings: %v", err))
		return
	}

	s.writeSuccess(w, tokenStats)
}

// checkMissingSecrets analyzes a server configuration for unresolved secret references
func (s *Server) checkMissingSecrets(server contracts.Server) []contracts.MissingSecret {
	var missingSecrets []contracts.MissingSecret

	// Check environment variables for secret references
	for key, value := range server.Env {
		if secretRef := extractSecretReference(value); secretRef != nil {
			// Check if secret can be resolved
			if !s.canResolveSecret(secretRef) {
				missingSecrets = append(missingSecrets, contracts.MissingSecret{
					Name:      secretRef.Name,
					Reference: secretRef.Original,
					Server:    server.Name,
					Type:      secretRef.Type,
				})
			}
		}
		_ = key // Avoid unused variable warning
	}

	// Check OAuth configuration for secret references
	if server.OAuth != nil {
		if secretRef := extractSecretReference(server.OAuth.ClientID); secretRef != nil {
			if !s.canResolveSecret(secretRef) {
				missingSecrets = append(missingSecrets, contracts.MissingSecret{
					Name:      secretRef.Name,
					Reference: secretRef.Original,
					Server:    server.Name,
					Type:      secretRef.Type,
				})
			}
		}
	}

	return missingSecrets
}

// extractSecretReference extracts secret reference from a value string
func extractSecretReference(value string) *contracts.Ref {
	// Match patterns like ${env:VAR_NAME} or ${keyring:secret_name}
	if len(value) < 7 || !strings.HasPrefix(value, "${") || !strings.HasSuffix(value, "}") {
		return nil
	}

	inner := value[2 : len(value)-1] // Remove ${ and }
	parts := strings.SplitN(inner, ":", 2)
	if len(parts) != 2 {
		return nil
	}

	return &contracts.Ref{
		Type:     parts[0],
		Name:     parts[1],
		Original: value,
	}
}

// canResolveSecret checks if a secret reference can be resolved
func (s *Server) canResolveSecret(ref *contracts.Ref) bool {
	resolver := s.controller.GetSecretResolver()
	if resolver == nil {
		return false
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Try to resolve the secret
	_, err := resolver.Resolve(ctx, secret.Ref{
		Type: ref.Type,
		Name: ref.Name,
	})

	return err == nil
}

// Tool call history handlers

// handleGetToolCalls godoc
// @Summary      Get tool call history
// @Description  Retrieves paginated tool call history across all upstream servers or filtered by session ID. Includes execution timestamps, arguments, results, and error information for debugging and auditing.
// @Tags         tool-calls
// @Produce      json
// @Param        limit       query     int                                 false  "Maximum number of records to return (1-100, default 50)"
// @Param        offset      query     int                                 false  "Number of records to skip for pagination (default 0)"
// @Param        session_id  query     string                              false  "Filter tool calls by MCP session ID"
// @Success      200         {object}  contracts.GetToolCallsResponse      "Tool calls retrieved successfully"
// @Failure      401         {object}  contracts.ErrorResponse             "Unauthorized - missing or invalid API key"
// @Failure      405         {object}  contracts.ErrorResponse             "Method not allowed"
// @Failure      500         {object}  contracts.ErrorResponse             "Failed to get tool calls"
// @Security     ApiKeyAuth
// @Security     ApiKeyQuery
// @Router       /api/v1/tool-calls [get]
func (s *Server) handleGetToolCalls(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		s.writeError(w, r, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}

	// Parse query parameters
	limitStr := r.URL.Query().Get("limit")
	offsetStr := r.URL.Query().Get("offset")
	sessionID := r.URL.Query().Get("session_id")

	limit := 50 // default
	if limitStr != "" {
		if parsed, err := strconv.Atoi(limitStr); err == nil && parsed > 0 && parsed <= 100 {
			limit = parsed
		}
	}

	offset := 0
	if offsetStr != "" {
		if parsed, err := strconv.Atoi(offsetStr); err == nil && parsed >= 0 {
			offset = parsed
		}
	}

	var toolCalls []*contracts.ToolCallRecord
	var total int
	var err error

	// #1166 follow-up (G2): the caller's entitlement goes DOWN into the read,
	// not over its result. These records carry the arguments and responses of
	// every tool call on every server; a scoped token had no gate here at all.
	// Filtering the returned page instead would leave `total` counting the
	// records the page no longer contains — a broken pager, and a count oracle
	// for exactly what was hidden.
	var scope storage.ToolCallScope
	if allowed, scoped := scopeAllowedServers(r.Context()); scoped {
		scope = allowed
	}

	// Get tool calls - either filtered by session or all
	if sessionID != "" {
		toolCalls, total, err = s.controller.GetToolCallsBySession(sessionID, limit, offset, scope)
	} else {
		toolCalls, total, err = s.controller.GetToolCalls(limit, offset, scope)
	}

	if err != nil {
		s.logger.Errorw("Failed to get tool calls", "error", err, "session_id", sessionID)
		s.writeError(w, r, http.StatusInternalServerError, "Failed to get tool calls")
		return
	}

	response := contracts.GetToolCallsResponse{
		ToolCalls: s.convertToolCallPointers(r.Context(), toolCalls),
		Total:     total,
		Limit:     limit,
		Offset:    offset,
	}

	s.writeSuccess(w, response)
}

// handleGetToolCallDetail godoc
// @Summary      Get tool call details by ID
// @Description  Retrieves detailed information about a specific tool call execution including full request arguments, response data, execution time, and any errors encountered.
// @Tags         tool-calls
// @Produce      json
// @Param        id   path      string                                  true  "Tool call ID"
// @Success      200  {object}  contracts.GetToolCallDetailResponse     "Tool call details retrieved successfully"
// @Failure      400  {object}  contracts.ErrorResponse                 "Tool call ID required"
// @Failure      401  {object}  contracts.ErrorResponse                 "Unauthorized - missing or invalid API key"
// @Failure      404  {object}  contracts.ErrorResponse                 "Tool call not found"
// @Failure      405  {object}  contracts.ErrorResponse                 "Method not allowed"
// @Security     ApiKeyAuth
// @Security     ApiKeyQuery
// @Router       /api/v1/tool-calls/{id} [get]
func (s *Server) handleGetToolCallDetail(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		s.writeError(w, r, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}

	id := chi.URLParam(r, "id")
	if id == "" {
		s.writeError(w, r, http.StatusBadRequest, "Tool call ID required")
		return
	}

	// Get tool call by ID
	toolCall, err := s.controller.GetToolCallByID(id)
	if err != nil {
		s.logger.Errorw("Failed to get tool call detail", "id", id, "error", err)
		s.writeError(w, r, http.StatusNotFound, "Tool call not found")
		return
	}

	// #1166 follow-up (G2): a record on a server the caller may not see takes
	// the SAME exit as an id that does not exist — same status, same message.
	// The oracle for this is status parity with an unknown id, not "the body
	// omits the server name": this 404 body echoes nothing of the request.
	if toolCall == nil || !canSeeServer(r.Context(), toolCall.ServerName) {
		s.writeError(w, r, http.StatusNotFound, "Tool call not found")
		return
	}

	detail := *toolCall
	s.maskToolCallRecord(&detail)
	withToolCallPolicyView(r.Context(), &detail)

	response := contracts.GetToolCallDetailResponse{
		ToolCall: detail,
	}

	s.writeSuccess(w, response)
}

// handleGetServerToolCalls godoc
// @Summary      Get tool call history for specific server
// @Description  Retrieves tool call history filtered by upstream server ID. Returns recent tool executions for the specified server including timestamps, arguments, results, and errors. Useful for server-specific debugging and monitoring.
// @Tags         tool-calls
// @Produce      json
// @Param        id     path      string                                      true   "Upstream server ID or name"
// @Param        limit  query     int                                         false  "Maximum number of records to return (1-100, default 50)"
// @Success      200    {object}  contracts.GetServerToolCallsResponse        "Server tool calls retrieved successfully"
// @Failure      400    {object}  contracts.ErrorResponse                     "Server ID required"
// @Failure      401    {object}  contracts.ErrorResponse                     "Unauthorized - missing or invalid API key"
// @Failure      405    {object}  contracts.ErrorResponse                     "Method not allowed"
// @Failure      500    {object}  contracts.ErrorResponse                     "Failed to get server tool calls"
// @Security     ApiKeyAuth
// @Security     ApiKeyQuery
// @Router       /api/v1/servers/{id}/tool-calls [get]
func (s *Server) handleGetServerToolCalls(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		s.writeError(w, r, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}

	serverID := chi.URLParam(r, "id")
	if serverID == "" {
		s.writeError(w, r, http.StatusBadRequest, "Server ID required")
		return
	}

	// Parse limit parameter
	limitStr := r.URL.Query().Get("limit")
	limit := 50 // default
	if limitStr != "" {
		if parsed, err := strconv.Atoi(limitStr); err == nil && parsed > 0 && parsed <= 100 {
			limit = parsed
		}
	}

	// Get server tool calls
	toolCalls, err := s.controller.GetServerToolCalls(serverID, limit)
	if err != nil {
		s.logger.Errorw("Failed to get server tool calls", "server", serverID, "error", err)
		s.writeError(w, r, http.StatusInternalServerError, "Failed to get server tool calls")
		return
	}

	response := contracts.GetServerToolCallsResponse{
		ServerName: serverID,
		ToolCalls:  s.convertToolCallPointers(r.Context(), toolCalls),
		Total:      len(toolCalls),
	}

	s.writeSuccess(w, response)
}

// Helper to convert []*contracts.ToolCallRecord to []contracts.ToolCallRecord
func (s *Server) convertToolCallPointers(ctx context.Context, pointers []*contracts.ToolCallRecord) []contracts.ToolCallRecord {
	records := make([]contracts.ToolCallRecord, 0, len(pointers))
	for _, ptr := range pointers {
		if ptr != nil {
			record := *ptr
			s.maskToolCallRecord(&record)
			withToolCallPolicyView(ctx, &record)
			records = append(records, record)
		}
	}
	return records
}

// maskToolCallRecord masks a tool-call record's payloads before serialisation.
//
// These records live in their own store, separate from the activity log, and
// carry no detection verdict — so unlike the activity API this cannot be gated
// on `has_sensitive_data` and masks unconditionally. Without it,
// /api/v1/tool-calls serves in cleartext exactly what the activity drawer was
// fixed for (audit F13).
func (s *Server) maskToolCallRecord(record *contracts.ToolCallRecord) {
	if record == nil {
		return
	}

	record.Arguments = security.StripInternalArgs(record.Arguments)
	if s.sensitiveMasker == nil {
		return
	}

	record.Arguments = s.sensitiveMasker.MaskArguments(record.Arguments)
	if record.Response != nil {
		record.Response = s.sensitiveMasker.MaskJSON(record.Response)
	}
	if record.Error != "" {
		masked, _ := s.sensitiveMasker.MaskText(record.Error)
		record.Error = masked
	}
}

// handleReplayToolCall godoc
// @Summary      Replay a tool call
// @Description  Re-executes a previous tool call with optional modified arguments. Useful for debugging and testing tool behavior with different inputs. Creates a new tool call record linked to the original.
// @Tags         tool-calls
// @Accept       json
// @Produce      json
// @Param        id       path      string                              true  "Original tool call ID to replay"
// @Param        request  body      contracts.ReplayToolCallRequest     false "Optional modified arguments for replay"
// @Success      200      {object}  contracts.ReplayToolCallResponse    "Tool call replayed successfully"
// @Failure      400      {object}  contracts.ErrorResponse             "Tool call ID required or invalid JSON payload"
// @Failure      401      {object}  contracts.ErrorResponse             "Unauthorized - missing or invalid API key"
// @Failure      403      {object}  contracts.ErrorResponse             "Replay refused: tool quarantined or not callable, server quarantined, outside the profile policy, or the token lacks the tool's permission tier"
// @Failure      405      {object}  contracts.ErrorResponse             "Method not allowed"
// @Failure      429      {object}  contracts.ErrorResponse             "Shed by a concurrency limit or an agent token call rate limit (Retry-After header carries the wait hint)"
// @Failure      500      {object}  contracts.ErrorResponse             "Failed to replay tool call"
// @Security     ApiKeyAuth
// @Security     ApiKeyQuery
// @Router       /api/v1/tool-calls/{id}/replay [post]
func (s *Server) handleReplayToolCall(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		s.writeError(w, r, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}

	id := chi.URLParam(r, "id")
	if id == "" {
		s.writeError(w, r, http.StatusBadRequest, "Tool call ID required")
		return
	}

	// Parse request body for modified arguments
	// Exact numbers (Spec 149 FR-014): the policy decides on, and the
	// upstream receives, the literal the caller sent.
	var request contracts.ReplayToolCallRequest
	dec := json.NewDecoder(r.Body)
	dec.UseNumber()
	if err := dec.Decode(&request); err != nil || contracts.CheckJSONNumbersInRange(request.Arguments) != nil {
		s.writeError(w, r, http.StatusBadRequest, "Invalid JSON payload")
		return
	}

	// #1166 follow-up (G2): replay dispatches a real call to the recorded
	// server, so it must answer the same entitlement question the read door
	// does — and with the same 404, so it cannot be used to probe for ids the
	// caller may not read. Same shape as the /servers/{id} subtree gate: an
	// out-of-scope record and an unknown id are one response.
	if auth.IsScopedCaller(r.Context()) {
		recorded, lookupErr := s.controller.GetToolCallByID(id)
		if lookupErr != nil || recorded == nil || !canSeeServer(r.Context(), recorded.ServerName) {
			s.writeError(w, r, http.StatusNotFound, "Tool call not found")
			return
		}
	}

	// Replay the tool call with modified arguments. The request context travels
	// with it so a client that disconnects while the replay waits for a
	// concurrency slot releases that slot immediately (spec 093 FR-005).
	newToolCall, err := s.controller.ReplayToolCall(r.Context(), id, request.Arguments)
	if err != nil {
		if errors.Is(err, profile.ErrToolOutsideProfile) {
			s.writeError(w, r, http.StatusNotFound, "Tool call not found")
			return
		}
		var profileRefusal *profile.ToolBlockedError
		if errors.As(err, &profileRefusal) {
			s.writeToolBlocked(w, r, profileRefusal)
			return
		}
		// Spec 093 FR-011: a replay shed by a concurrency limit is backpressure,
		// answered like any other shed tool call — 429 + Retry-After, not a 500
		// and certainly not the 200 success:true it used to produce when the
		// rejection was flattened into the record's error field.
		var limitErr *limiter.LimitError
		if errors.As(err, &limitErr) && limitErr.Shed() {
			w.Header().Set("Retry-After", strconv.Itoa(retryAfterSeconds(limitErr.RetryAfter)))
			s.logger.Warnw("Tool call replay shed by concurrency limiter",
				"id", id,
				"scope", string(limitErr.Scope),
				"reason", string(limitErr.Reason))
			s.writeError(w, r, http.StatusTooManyRequests, limitErr.UserMessage())
			return
		}
		s.logger.Errorw("Failed to replay tool call", "id", id, "error", err)
		s.writeError(w, r, http.StatusInternalServerError, fmt.Sprintf("Failed to replay tool call: %v", err))
		return
	}

	// A replay's record is a tool call like any other — same masking as the
	// endpoints that list it.
	replayed := *newToolCall
	s.maskToolCallRecord(&replayed)
	withToolCallPolicyView(r.Context(), &replayed)

	response := contracts.ReplayToolCallResponse{
		Success:      true,
		NewCallID:    newToolCall.ID,
		NewToolCall:  replayed,
		ReplayedFrom: id,
	}

	s.writeSuccess(w, response)
}

// Configuration management handlers

// handleGetConfig godoc
// @Summary      Get current configuration
// @Description  Retrieves the current MCPProxy configuration including all server definitions, global settings, and runtime parameters
// @Tags         config
// @Produce      json
// @Success      200  {object}  contracts.GetConfigResponse  "Configuration retrieved successfully"
// @Failure      401  {object}  contracts.ErrorResponse      "Unauthorized - missing or invalid API key"
// @Failure      403  {object}  contracts.ErrorResponse      "Agent tokens cannot read the configuration document"
// @Failure      500  {object}  contracts.ErrorResponse      "Failed to get configuration"
// @Security     ApiKeyAuth
// @Security     ApiKeyQuery
// @Router       /api/v1/config [get]
func (s *Server) handleGetConfig(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		s.writeError(w, r, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}

	// Issues #1166 and #1167. This route was registered as a bare
	// r.Get("/config", …) beside POST/PATCH twins that DO carry
	// auth.ServerOpConfigWrite, so a scoped read-only agent token GET the
	// whole document: every server name (the #1166 enumeration), and — with
	// reveal_secret_headers on — every env value, header, oauth.client_secret,
	// URL credential AND the global admin api_key. That last one is a
	// privilege-escalation primitive: the scoped token reads the key that
	// grants full admin on every route it is denied.
	//
	// This is an admin document, not a server list, so it is DENIED rather
	// than filtered. Filtering it leaf by leaf is an open-ended allowlist
	// problem (profiles[].servers enumerates names a second time, api_key,
	// listen, docker_isolation.extra_args, registries, telemetry endpoints…)
	// and it is a GET-then-POST-back document whose write twin binds
	// mcpServers BY NAME — serving a truncated document that looks complete is
	// the #1142 corruption shape. A denial has no allowlist to keep in sync.
	// Agents that need server metadata have GET /api/v1/servers, which returns
	// their scoped subset with richer runtime state than this document holds.
	if !s.requireAdminRead(w, r, "Agent tokens cannot read the configuration document") {
		return
	}

	// The DESIRED config — what the file holds and what the next start will
	// use. This endpoint backs the raw-JSON editor and every client that
	// round-trips the config through PUT/POST, so serving the running one would
	// hand back a document missing whatever is waiting for a restart, which the
	// client then saves. A restart-gated field that differs from the running
	// value is reported by /api/v1/routing (pending_routing_mode) and badged in
	// Settings, not hidden here.
	cfg, err := s.desiredConfigForPatch()
	if err != nil {
		s.logger.Errorw("Failed to get configuration", "error", err)
		s.writeError(w, r, http.StatusInternalServerError, "Failed to get configuration")
		return
	}

	if cfg == nil {
		s.writeError(w, r, http.StatusInternalServerError, "Configuration not available")
		return
	}

	// Issue #1148, round 9: this endpoint used to serve the RAW config.Config —
	// every server's env, headers, oauth.client_secret and url credentials, the
	// global docker_isolation.extra_args and the api_key — while every sibling
	// door masked the same leaves. It was the widest door on the tree and it
	// had no row in the decision table at all.
	//
	// The shared LIVE walk answers here too. Its write twin is
	// oauth.UnmaskLiveConfigTree, called by handleApplyConfig and
	// handlePatchConfig below: the raw-JSON editor and the onboarding wizard
	// GET this document and POST it straight back, so masking the read without
	// the matching bind-or-refuse would persist the mask over the credential —
	// the #1142 corruption. The two are one change.
	//
	// `reveal_secret_headers` opts out exactly as it does on GET
	// /api/v1/servers; the flag is read off the RUNNING config, not the desired
	// one, so a client cannot widen its own read by staging the flag and
	// re-reading before the restart, and (#1167) it is ANDed with the caller's
	// identity so only an authenticated admin can exercise the opt-out.
	var published *config.Config
	if !s.revealSecrets(r.Context()) {
		published = oauth.RedactedConfig(cfg)
		if published == nil {
			// Fail CLOSED. Serving the unmasked config because the walk could
			// not round-trip is the fail-open shape this issue is made of.
			s.logger.Errorw("Failed to redact configuration for publication")
			s.writeError(w, r, http.StatusInternalServerError, "Failed to get configuration")
			return
		}
	} else if published = oauth.WithMaskedOAuthTokenKey(cfg); published == nil {
		// reveal_secret_headers never reveals the OAuth token encryption key.
		s.logger.Errorw("Failed to redact configuration for publication")
		s.writeError(w, r, http.StatusInternalServerError, "Failed to get configuration")
		return
	}

	// Convert config to contracts type for consistent API response
	response := contracts.GetConfigResponse{
		Config:     contracts.ConvertConfigToContract(published),
		ConfigPath: s.controller.GetConfigPath(),
		FileKeys:   config.FileSettingPaths(s.controller.GetConfigPath()),
	}
	// Spec 144 FR-036: report the RESOLVED global timeout and its layer next
	// to the raw document, which keeps the key only when the user set it.
	globalEffective := config.Duration(cfg.ResolveIdleSleepTimeout(nil))
	response.IdleSleepTimeoutEffective = &globalEffective
	response.IdleSleepTimeoutSource = idleSleepSource((*config.Duration)(cfg.IdleSleepTimeout), nil)

	s.writeSuccess(w, response)
}

// handleValidateConfig godoc
// @Summary      Validate configuration
// @Description  Validates a provided MCPProxy configuration without applying it. Checks for syntax errors, invalid server definitions, conflicting settings, and other configuration issues.
// @Tags         config
// @Accept       json
// @Produce      json
// @Param        config  body      config.Config                       true  "Configuration to validate"
// @Success      200     {object}  contracts.ValidateConfigResponse    "Configuration validation result"
// @Failure      400     {object}  contracts.ErrorResponse             "Invalid JSON payload"
// @Failure      401     {object}  contracts.ErrorResponse             "Unauthorized - missing or invalid API key"
// @Failure      500     {object}  contracts.ErrorResponse             "Validation failed"
// @Security     ApiKeyAuth
// @Security     ApiKeyQuery
// @Router       /api/v1/config/validate [post]
func (s *Server) handleValidateConfig(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		s.writeError(w, r, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}

	var cfg config.Config
	if err := json.NewDecoder(r.Body).Decode(&cfg); err != nil {
		s.writeError(w, r, http.StatusBadRequest, "Invalid JSON payload")
		return
	}

	// Perform validation
	validationErrors, err := s.controller.ValidateConfig(&cfg)
	if err != nil {
		s.logger.Errorw("Failed to validate configuration", "error", err)
		s.writeError(w, r, http.StatusInternalServerError, fmt.Sprintf("Validation failed: %v", err))
		return
	}

	response := contracts.ValidateConfigResponse{
		Valid:  len(validationErrors) == 0,
		Errors: contracts.ConvertValidationErrors(validationErrors),
	}

	s.writeSuccess(w, response)
}

// handleApplyConfig godoc
// @Summary      Apply configuration
// @Description  Applies a new MCPProxy configuration. Validates and persists the configuration to disk. Some changes apply immediately, while others may require a restart. Returns detailed information about applied changes and restart requirements.
// @Tags         config
// @Accept       json
// @Produce      json
// @Param        config  body      config.Config                   true  "Configuration to apply"
// @Success      200     {object}  contracts.ConfigApplyResult     "Configuration applied successfully with change details"
// @Failure      400     {object}  contracts.ErrorResponse         "Invalid JSON payload"
// @Failure      401     {object}  contracts.ErrorResponse         "Unauthorized - missing or invalid API key"
// @Failure      500     {object}  contracts.ErrorResponse         "Failed to apply configuration"
// @Security     ApiKeyAuth
// @Security     ApiKeyQuery
// @Failure      403 {object} contracts.ErrorResponse "Forbidden (agent tokens cannot mutate configuration)"
// @Failure      422 {object} contracts.ErrorResponse "telemetry.enabled is locked while an environment variable (DO_NOT_TRACK, CI, MCPPROXY_TELEMETRY=false) disables telemetry; nothing was written (FR-044a)"
// @Failure      409 {object} BindingGuardResponse "binding_bypassable_without_auth: the write would let a client bound to a named profile escape it while require_mcp_auth is off (FR-008a); nothing was written"
// @Router       /api/v1/config/apply [post]
func (s *Server) handleApplyConfig(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		s.writeError(w, r, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}

	// Decoded as a generic document first, so the masks a client echoed back
	// from GET /api/v1/config can be resolved BEFORE anything is typed or
	// persisted (issue #1148, round 9). UseNumber keeps integers exact through
	// the round trip instead of degrading them to float64.
	body, err := io.ReadAll(r.Body)
	if err != nil {
		s.writeError(w, r, http.StatusBadRequest, "Invalid JSON payload")
		return
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	var document map[string]interface{}
	if err := decoder.Decode(&document); err != nil {
		s.writeError(w, r, http.StatusBadRequest, "Invalid JSON payload")
		return
	}

	// Spec 107 FR-039: the removed server-edition keys / auth_broker modes
	// are refused on the raw document, before it is typed (see
	// handlePatchConfig). No-op in the personal build.
	if s.refuseRemovedConfigKeys(w, r, document, "Invalid configuration") {
		return
	}

	// Revert what binds to a key, refuse what does not. Without this the
	// raw-JSON editor's own GET -> edit -> POST round trip would write the read
	// door's masks over the operator's credentials. The unmask runs INSIDE the
	// config funnel, against the desired config it read under the lock.
	result, ok := s.mutateConfig(w, r, "Failed to apply configuration", func(stored *config.Config) error {
		if err := refuseAmbiguousLockedTelemetryKeys(document); err != nil {
			return err
		}
		resolved, err := oauth.UnmaskLiveConfigDocument(document, stored)
		if err != nil {
			s.logger.Warnw("Refused a configuration write carrying an unbindable mask", "error", err)
			return &configMutationRefusal{status: http.StatusBadRequest, msg: err.Error()}
		}
		// enable_prompts / enable_skills read as a config file with these
		// bytes would: a missing or null key is on (the default).
		config.ApplyDocumentDefaultTrueBools(body, resolved)
		if err := refuseLockedTelemetryChange(stored, resolved); err != nil {
			return err
		}
		cfgPath := s.controller.GetConfigPath()
		if cfgPath != "" && config.SecretFileDirsManagementEditRefused(cfgPath, resolved) {
			return &configMutationRefusal{
				status: http.StatusBadRequest,
				msg:    config.ErrSecretFileDirsNotWritable.Error(),
			}
		}
		*stored = *resolved
		return nil
	})
	if !ok {
		return
	}

	// Convert result to contracts type directly here to avoid import cycles
	response := &contracts.ConfigApplyResult{
		Success:            result.Success,
		AppliedImmediately: result.AppliedImmediately,
		RequiresRestart:    result.RequiresRestart,
		RestartReason:      result.RestartReason,
		ChangedFields:      result.ChangedFields,
		ValidationErrors:   contracts.ConvertValidationErrors(result.ValidationErrors),
	}

	s.writeSuccess(w, response)
}

// handlePatchDockerIsolation godoc
// @Summary      Toggle global Docker isolation
// @Description  Convenience endpoint to flip `docker_isolation.enabled` without resending the full config. Persists to disk via the existing config writer — the file watcher then hot-reloads the change. Returns the new state and whether a restart is required for existing connections to pick it up.
// @Tags         config
// @Accept       json
// @Produce      json
// @Param        payload  body      object{enabled=bool}          true  "New isolation state"
// @Success      200      {object}  contracts.ConfigApplyResult   "Isolation toggle applied"
// @Failure      400      {object}  contracts.ErrorResponse       "Invalid JSON payload"
// @Failure      401      {object}  contracts.ErrorResponse       "Unauthorized - missing or invalid API key"
// @Failure      500      {object}  contracts.ErrorResponse       "Failed to apply configuration"
// @Security     ApiKeyAuth
// @Security     ApiKeyQuery
// @Failure      403 {object} contracts.ErrorResponse "Forbidden (agent tokens cannot mutate configuration)"
// @Failure      409 {object} BindingGuardResponse "binding_bypassable_without_auth (FR-008a); nothing was written"
// @Router       /api/v1/config/docker-isolation [patch]
func (s *Server) handlePatchDockerIsolation(w http.ResponseWriter, r *http.Request) {
	var payload struct {
		Enabled *bool `json:"enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		s.writeError(w, r, http.StatusBadRequest, "Invalid JSON payload")
		return
	}
	if payload.Enabled == nil {
		s.writeError(w, r, http.StatusBadRequest, "Field 'enabled' is required")
		return
	}

	// Mutate the single field on the desired config (what is on disk, not the
	// running one: a read-modify-write of the running config discards any
	// restart-pending field) and push it back through the config funnel, so
	// validation, change detection, disk persistence, hot-reload and the
	// FR-008a guard all run under one lock.
	result, ok := s.mutateConfig(w, r, "Failed to apply docker-isolation toggle", func(cfg *config.Config) error {
		isolation := config.DefaultDockerIsolationConfig()
		if cfg.DockerIsolation != nil {
			copied := *cfg.DockerIsolation // never edit a shared pointee in place
			isolation = &copied
		}
		isolation.Enabled = *payload.Enabled
		cfg.DockerIsolation = isolation
		return nil
	})
	if !ok {
		return
	}

	response := &contracts.ConfigApplyResult{
		Success:            result.Success,
		AppliedImmediately: result.AppliedImmediately,
		RequiresRestart:    result.RequiresRestart,
		RestartReason:      result.RestartReason,
		ChangedFields:      result.ChangedFields,
		ValidationErrors:   contracts.ConvertValidationErrors(result.ValidationErrors),
	}
	s.writeSuccess(w, response)
}

// handlePatchConfig godoc
// @Summary      Partially update configuration
// @Description  Deep-merges only the fields present in the request body onto the live in-memory configuration and routes the result through the existing apply pipeline (validation, change detection, disk persistence, hot-reload). Fields the client omits — including masked secrets such as `api_key` and secret request headers — are preserved verbatim. Nested objects are merged recursively; arrays and scalars replace wholesale.
// @Tags         config
// @Accept       json
// @Produce      json
// @Param        patch  body      object                        true  "Partial configuration with only the fields to change"
// @Success      200    {object}  contracts.ConfigApplyResult   "Configuration patch applied (inspect validation_errors for rejected values)"
// @Failure      400    {object}  contracts.ErrorResponse       "Invalid JSON payload or empty patch"
// @Failure      401    {object}  contracts.ErrorResponse       "Unauthorized - missing or invalid API key"
// @Failure      500    {object}  contracts.ErrorResponse       "Failed to read or apply configuration"
// @Security     ApiKeyAuth
// @Security     ApiKeyQuery
// @Failure      403 {object} contracts.ErrorResponse "Forbidden (agent tokens cannot mutate configuration)"
// @Failure      422 {object} contracts.ErrorResponse "telemetry.enabled is locked while an environment variable (DO_NOT_TRACK, CI, MCPPROXY_TELEMETRY=false) disables telemetry; nothing was written (FR-044a)"
// @Failure      409 {object} BindingGuardResponse "binding_bypassable_without_auth: the patch would let a client bound to a named profile escape it while require_mcp_auth is off (FR-008a); nothing was written"
// @Router       /api/v1/config [patch]
func (s *Server) handlePatchConfig(w http.ResponseWriter, r *http.Request) {
	// UseNumber: every number rides through the merge as its decimal text, so
	// the personal build's opaque server_edition / auth_broker carriers (Spec
	// 107 FR-040) and any large integer survive the round trip exactly.
	patchDecoder := json.NewDecoder(r.Body)
	patchDecoder.UseNumber()
	var patchMap map[string]interface{}
	if err := patchDecoder.Decode(&patchMap); err != nil {
		s.writeError(w, r, http.StatusBadRequest, "Invalid JSON payload")
		return
	}
	// One PATCH at a time: the read-merge-apply below is not atomic, and a
	// concurrent PATCH merging from the same snapshot would be silently
	// clobbered by whichever full-config apply lands second.
	s.patchConfigMu.Lock()
	defer s.patchConfigMu.Unlock()
	if len(patchMap) == 0 {
		s.writeError(w, r, http.StatusBadRequest, "Patch body must contain at least one field")
		return
	}

	// The merge runs INSIDE the config funnel, on the desired config it reads
	// under the write lock (secrets intact - redaction only happens on the GET
	// response path). We deep-merge only the client-sent keys so untouched
	// fields, including masked secrets, are preserved verbatim.
	//
	// The merge base is the DESIRED config - what is on disk - not the running
	// one. They differ only while a restart-gated field (routing_mode, listen,
	// api_key, ...) has been saved but not yet adopted, and merging onto the
	// running config there silently reverted it: an operator who switched to
	// Direct and then changed any other setting lost the routing switch with no
	// warning, on disk, with a success toast.
	result, ok := s.mutateConfig(w, r, "Failed to apply configuration patch", func(cfg *config.Config) error {
		if err := refuseAmbiguousLockedTelemetryKeys(patchMap); err != nil {
			return err
		}
		merged, refusal := s.mergeConfigPatch(cfg, patchMap)
		if refusal != nil {
			return refusal
		}
		if err := refuseLockedTelemetryChange(cfg, merged); err != nil {
			return err
		}
		*cfg = *merged
		return nil
	})
	if !ok {
		return
	}

	response := &contracts.ConfigApplyResult{
		Success:            result.Success,
		AppliedImmediately: result.AppliedImmediately,
		RequiresRestart:    result.RequiresRestart,
		RestartReason:      result.RestartReason,
		ChangedFields:      result.ChangedFields,
		ValidationErrors:   contracts.ConvertValidationErrors(result.ValidationErrors),
	}
	s.writeSuccess(w, response)
}

// mergeConfigPatch deep-merges patchMap onto a JSON round trip of base and
// returns the typed result: the merge PATCH /config performs. A refusal is the
// response the handler must answer (unbindable mask, removed keys, a patch
// that does not decode into a config).
func (s *Server) mergeConfigPatch(base *config.Config, patchMap map[string]interface{}) (*config.Config, *configMutationRefusal) {
	// Round-trip the live config through JSON to get a generic map we can
	// deep-merge the patch onto without enumerating every field.
	baseBytes, err := json.Marshal(base)
	if err != nil {
		s.logger.Errorw("Failed to marshal live configuration", "error", err)
		return nil, &configMutationRefusal{status: http.StatusInternalServerError, msg: "Failed to read configuration"}
	}
	baseDecoder := json.NewDecoder(bytes.NewReader(baseBytes))
	baseDecoder.UseNumber()
	var baseMap map[string]interface{}
	if err := baseDecoder.Decode(&baseMap); err != nil {
		s.logger.Errorw("Failed to unmarshal live configuration", "error", err)
		return nil, &configMutationRefusal{status: http.StatusInternalServerError, msg: "Failed to read configuration"}
	}

	// Issue #1148, round 9: resolve any mask the client echoed back BEFORE the
	// merge. A patch is exactly the shape that used to corrupt - the client
	// read `env: {GITHUB_TOKEN: "••••56 (40 chars)"}` off a read door and sent
	// it back - and the merge would have written the mask straight over the
	// stored credential. Bound by key it is reverted; unbound (an argv slot, a
	// renamed server) the write is refused.
	resolvedPatch, err := oauth.UnmaskLiveConfigTree(patchMap, base)
	if err != nil {
		s.logger.Warnw("Refused a configuration patch carrying an unbindable mask", "error", err)
		return nil, &configMutationRefusal{status: http.StatusBadRequest, msg: err.Error()}
	}
	if m, ok := resolvedPatch.(map[string]interface{}); ok {
		patchMap = m
	}

	deepMergeJSON(baseMap, patchMap)

	// Spec 107 FR-039: refuse the removed server-edition keys / auth_broker
	// modes on the MERGED generic map, before the typed decode drops them
	// without a trace (json.Unmarshal into config.Config ignores unknown
	// keys, so Config.Validate can never see them). No-op in the personal
	// build.
	if errs := config.ValidateRemovedKeys(baseMap); len(errs) > 0 {
		return nil, &configMutationRefusal{
			result:   &internalRuntime.ConfigApplyResult{Success: false, ValidationErrors: errs},
			applyMsg: "Invalid configuration patch",
			err:      fmt.Errorf("%s", errs[0].Error()),
		}
	}

	mergedBytes, err := json.Marshal(baseMap)
	if err != nil {
		s.logger.Errorw("Failed to marshal merged configuration", "error", err)
		return nil, &configMutationRefusal{status: http.StatusInternalServerError, msg: "Failed to build configuration"}
	}
	var merged config.Config
	if err := json.Unmarshal(mergedBytes, &merged); err != nil {
		return nil, &configMutationRefusal{status: http.StatusBadRequest, msg: fmt.Sprintf("Invalid configuration patch: %v", err)}
	}
	if config.SecretFileDirsChanged(base, &merged) {
		return nil, &configMutationRefusal{
			status: http.StatusBadRequest,
			msg:    config.ErrSecretFileDirsNotWritable.Error(),
		}
	}
	return &merged, nil
}

// writeApplyConfigError reports an ApplyConfig failure with the right status
// class (#1084).
//
// ApplyConfig fails for two very different reasons: the operator sent a value
// the config rejects, or the server could not persist/commit a valid one. Both
// used to come back as 500, so `{"direct_tool_response_mode":"bogus"}` — a
// plain enum typo — was reported as a server fault, which is also what tells a
// client whether retrying could ever help. The structured ValidationErrors on
// the result are what distinguish them; when they are present this is a 400 and
// the payload carries them so the caller can point at the offending field.
//
// Returns the status it wrote, for the callers that log.
func (s *Server) writeApplyConfigError(w http.ResponseWriter, r *http.Request, msg string, result *internalRuntime.ConfigApplyResult, err error) {
	// FR-008a: a write that would leave a named client binding bypassable
	// without auth is refused whole, before anything is persisted.
	if s.writeIfBindingGuardRefusal(w, r, err) {
		return
	}
	if result != nil && len(result.ValidationErrors) > 0 {
		// A rejected value is the operator's, not the server's: log it at warn
		// and answer 400. The structured errors ride in `data` so a client can
		// point at the offending field instead of scraping the message.
		s.logger.Warnw(msg, "error", err)
		requestID := reqcontext.GetRequestID(r.Context())
		s.writeJSON(w, http.StatusBadRequest, contracts.APIResponse{
			Success:   false,
			Error:     fmt.Sprintf("%s: %v", msg, err),
			RequestID: requestID,
			Data: map[string]interface{}{
				"validation_errors": contracts.ConvertValidationErrors(result.ValidationErrors),
			},
		})
		return
	}
	s.logger.Errorw(msg, "error", err)
	s.writeError(w, r, http.StatusInternalServerError, fmt.Sprintf("%s: %v", msg, err))
}

// withLiveUpstreamStats returns a copy of a status snapshot whose nested
// upstream_stats / tools_indexed carry the LIVE values passed in (#1084).
//
// The snapshot comes from the last PUBLISHED status event, and nothing
// refreshes its embedded stats once connection settles: they sat at
// "Connecting"/0 for the whole life of a process whose servers were long Ready,
// while the sibling top-level upstream_stats — computed live from the
// supervisor's StateView — was correct. Two fields describing one thing
// disagreed and only one ever converged.
//
// Applied here rather than inside Server.GetStatus() for two reasons: every
// emission site (the REST poll and both SSE paths) already computes the live
// stats once for its top-level field, so this reuses that value instead of
// repeating an O(servers) traversal per response; and the SSE stream forwards a
// snapshot straight off the channel, which never passes through GetStatus() at
// all.
//
// Copies rather than mutates: the SSE value is a map owned by the publisher,
// and refreshing it in place would edit something another goroutine may hold.
// Keys are preserved rather than dropped — clients read data.status.*.
//
// ctx carries the caller so `message` can be scoped. That string is written by
// runtime.UpdatePhaseMessage as "Connected to %d/%d servers, retrying..." — a
// verbatim count of the WHOLE inventory, sitting one key away from the
// total_servers that #1166 recomputed precisely so it would stop being a count
// oracle. A scoped caller gets it blanked; `phase` (Ready/Loading/…) survives,
// carries no counts, and is what clients switch on.
func withLiveUpstreamStats(ctx context.Context, status interface{}, live map[string]interface{}) interface{} {
	snapshot, ok := status.(map[string]interface{})
	if !ok || live == nil {
		return status
	}
	refreshed := make(map[string]interface{}, len(snapshot))
	for k, v := range snapshot {
		refreshed[k] = v
	}
	refreshed["upstream_stats"] = live
	if totalTools, ok := live["total_tools"].(int); ok {
		refreshed["tools_indexed"] = totalTools
	}
	if _, present := refreshed["message"]; present && auth.IsScopedCaller(ctx) {
		refreshed["message"] = ""
	}
	return refreshed
}

// refuseRemovedConfigKeys runs config.ValidateRemovedKeys on a generic
// configuration document and, when it reports anything, answers 400 with the
// structured validation_errors payload (the #1084 shape) and returns true.
// It is the Spec 107 FR-039 write-time gate for keys the typed decode would
// otherwise drop silently; the boot path normalises + records instead.
func (s *Server) refuseRemovedConfigKeys(w http.ResponseWriter, r *http.Request, document map[string]interface{}, msg string) bool {
	errs := config.ValidateRemovedKeys(document)
	if len(errs) == 0 {
		return false
	}
	s.writeApplyConfigError(w, r, msg, &internalRuntime.ConfigApplyResult{
		Success:          false,
		ValidationErrors: errs,
	}, fmt.Errorf("%s", errs[0].Error()))
	return true
}

// MergeConfigPatch deep-merges patch into a copy of base and returns the
// merged document — the exact merge handlePatchConfig performs. Exported so
// the personal-build round-trip test (Spec 107 FR-040, T010) can drive the
// PATCH path without an HTTP server.
func MergeConfigPatch(base, patch map[string]interface{}) map[string]interface{} {
	merged := make(map[string]interface{}, len(base))
	for k, v := range base {
		merged[k] = v
	}
	deepMergeJSON(merged, patch)
	return merged
}

// deepMergeJSON recursively merges patch into base. When both base[k] and
// patch[k] are JSON objects (map[string]interface{}), they are merged
// recursively; otherwise patch[k] overwrites base[k] (arrays and scalars
// replace wholesale). Keys present only in base are preserved.
func deepMergeJSON(base, patch map[string]interface{}) {
	for k, patchVal := range patch {
		patchSub, patchIsMap := patchVal.(map[string]interface{})
		baseSub, baseIsMap := base[k].(map[string]interface{})
		if patchIsMap && baseIsMap {
			deepMergeJSON(baseSub, patchSub)
			continue
		}
		base[k] = patchVal
	}
}

// handleCallTool godoc
// @Summary Call a tool
// @Description Execute a tool on an upstream MCP server (wrapper around MCP tool calls)
// @Tags tools
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Security ApiKeyQuery
// @Param request body object{tool_name=string,arguments=object} true "Tool call request with tool name and arguments"
// @Success 200 {object} contracts.SuccessResponse "Tool call result"
// @Failure 400 {object} contracts.ErrorResponse "Bad request (invalid payload or missing tool name)"
// @Failure 429 {object} contracts.ErrorResponse "Shed by a concurrency limit or an agent token call rate limit (Retry-After header carries the wait hint)"
// @Failure 500 {object} contracts.ErrorResponse "Internal server error or tool execution failure"
// @Router /api/v1/tools/call [post]
func (s *Server) handleCallTool(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		s.writeError(w, r, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}

	var request struct {
		ToolName  string                 `json:"tool_name"`
		Arguments map[string]interface{} `json:"arguments"`
	}

	// Numbers are decoded exactly: every argument of call_tool_* (nested
	// under `args` or flattened beside `name`; its own options are strings)
	// keeps json.Number, so a large integer reaches the policy and the
	// upstream unrounded; other tools get float64, as built-in tools read
	// their options (read_cache offset/limit). A number no float64 holds is
	// refused: it could not be stored or read back. The policy decides on
	// this same map, so the arguments checked are the arguments dispatched.
	dec := json.NewDecoder(r.Body)
	dec.UseNumber()
	if err := dec.Decode(&request); err != nil {
		s.writeError(w, r, http.StatusBadRequest, "Invalid JSON payload")
		return
	}
	if !numbersInRange(request.Arguments) {
		s.writeError(w, r, http.StatusBadRequest, "a number in arguments is out of range")
		return
	}
	if !strings.HasPrefix(request.ToolName, "call_tool_") {
		for k, v := range request.Arguments {
			request.Arguments[k] = numbersToFloat64(v)
		}
	}

	if request.ToolName == "" {
		s.writeError(w, r, http.StatusBadRequest, "Tool name is required")
		return
	}

	// Attribute the call to the surface that actually made it. This endpoint is
	// shared by the CLI, the Web UI and the tray, so hard-coding CLI here
	// overwrote the REST source the middleware had already established and
	// logged every Web-UI tool call — and every shed of one — as if it came from
	// the CLI. The surface header the clients already send is the discriminator.
	ctx := reqcontext.WithRequestSource(r.Context(), toolCallRequestSource(r))
	if r.Header.Get("X-MCPProxy-Result-Envelope") == "1" {
		ctx = reqcontext.WithToolResultEnvelope(ctx)
	}

	// Call tool via controller
	result, err := s.controller.CallTool(ctx, request.ToolName, request.Arguments)
	if err != nil {
		if request.ToolName == "code_execution" && errors.Is(err, profile.ErrCodeExecutionBlocked) {
			// /tools/call bypasses MCP tools/list filters. Preserve the same
			// unknown-tool response as the hidden builtin's wire behavior; the
			// dedicated /code/exec route still maps the typed refusal to 403.
			s.writeError(w, r, http.StatusInternalServerError, "Failed to call tool: tool call failed: unknown tool: code_execution")
			return
		}
		var profileRefusal *profile.ToolBlockedError
		if errors.As(err, &profileRefusal) {
			s.writeToolBlocked(w, r, profileRefusal)
			return
		}
		// Spec 093 FR-011: a concurrency-limiter shed is backpressure, not a
		// server fault — answer 429 with a Retry-After derived from the shedding
		// scope's effective queue_timeout so a client can back off correctly.
		var limitErr *limiter.LimitError
		if errors.As(err, &limitErr) && limitErr.Shed() {
			w.Header().Set("Retry-After", strconv.Itoa(retryAfterSeconds(limitErr.RetryAfter)))
			s.logger.Warnw("Tool call shed by concurrency limiter",
				"tool", request.ToolName,
				"scope", string(limitErr.Scope),
				"reason", string(limitErr.Reason))
			s.writeError(w, r, http.StatusTooManyRequests, limitErr.UserMessage())
			return
		}
		s.logger.Errorw("Failed to call tool", "tool", request.ToolName, "error", err)
		s.writeError(w, r, http.StatusInternalServerError, fmt.Sprintf("Failed to call tool: %v", err))
		return
	}

	s.writeSuccess(w, result)
}

// handleListRegistries handles GET /api/v1/registries
// handleListRegistries godoc
// @Summary      List available MCP server registries
// @Description  Retrieves list of all MCP server registries that can be browsed for discovering and installing new upstream servers. Includes registry metadata, server counts, and API endpoints.
// @Tags         registries
// @Produce      json
// @Success      200  {object}  contracts.GetRegistriesResponse  "Registries retrieved successfully"
// @Failure      401  {object}  contracts.ErrorResponse          "Unauthorized - missing or invalid API key"
// @Failure      500  {object}  contracts.ErrorResponse          "Failed to list registries"
// @Security     ApiKeyAuth
// @Security     ApiKeyQuery
// @Router       /api/v1/registries [get]
func (s *Server) handleListRegistries(w http.ResponseWriter, r *http.Request) {
	registries, err := s.controller.ListRegistries()
	if err != nil {
		s.logger.Errorw("Failed to list registries", "error", err)
		s.writeError(w, r, http.StatusInternalServerError, fmt.Sprintf("Failed to list registries: %v", err))
		return
	}

	// Convert to contracts.Registry
	contractRegistries := make([]contracts.Registry, len(registries))
	for i, reg := range registries {
		regMap, ok := reg.(map[string]interface{})
		if !ok {
			s.logger.Warnw("Invalid registry type", "registry", reg)
			continue
		}

		contractReg := contracts.Registry{
			ID:          getString(regMap, "id"),
			Name:        getString(regMap, "name"),
			Description: getString(regMap, "description"),
			URL:         getString(regMap, "url"),
			ServersURL:  getString(regMap, "servers_url"),
			Protocol:    getString(regMap, "protocol"),
			Count:       regMap["count"],
			// MCP-1072: normalize legacy provenance strings on read so the REST
			// surface always emits the two-value vocabulary and trusted is derived
			// from it.
			Provenance: config.NormalizeRegistryProvenance(getString(regMap, "provenance")),
			Trusted:    config.NormalizeRegistryProvenance(getString(regMap, "provenance")) == config.RegistryProvenanceOfficial,
		}

		if tags, ok := regMap["tags"].([]interface{}); ok {
			contractReg.Tags = make([]string, 0, len(tags))
			for _, tag := range tags {
				if tagStr, ok := tag.(string); ok {
					contractReg.Tags = append(contractReg.Tags, tagStr)
				}
			}
		}

		contractRegistries[i] = contractReg
	}

	response := contracts.GetRegistriesResponse{
		Registries: contractRegistries,
		Total:      len(contractRegistries),
	}

	s.writeSuccess(w, response)
}

// handleSearchRegistryServers godoc
// @Summary      Search MCP servers in a registry
// @Description  Searches for MCP servers within a specific registry by keyword or tag. Returns server metadata including installation commands, source code URLs, and npm package information for easy discovery and installation.
// @Tags         registries
// @Produce      json
// @Param        id     path      string                                       true   "Registry ID"
// @Param        q      query     string                                       false  "Search query keyword"
// @Param        tag    query     string                                       false  "Filter by tag"
// @Param        limit  query     int                                          false  "Maximum number of results (default 10)"
// @Success      200    {object}  contracts.SearchRegistryServersResponse      "Servers retrieved successfully"
// @Failure      400    {object}  contracts.ErrorResponse                      "Registry ID required"
// @Failure      401    {object}  contracts.ErrorResponse                      "Unauthorized - missing or invalid API key"
// @Failure      500    {object}  contracts.ErrorResponse                      "Failed to search servers"
// @Security     ApiKeyAuth
// @Security     ApiKeyQuery
// @Router       /api/v1/registries/{id}/servers [get]
func (s *Server) handleSearchRegistryServers(w http.ResponseWriter, r *http.Request) {
	registryID := decodePathParam(chi.URLParam(r, "id"))
	if registryID == "" {
		s.writeError(w, r, http.StatusBadRequest, "Registry ID is required")
		return
	}

	// Parse query parameters
	query := r.URL.Query().Get("q")
	tag := r.URL.Query().Get("tag")
	limitStr := r.URL.Query().Get("limit")

	limit := 10 // Default limit
	if limitStr != "" {
		if parsedLimit, err := strconv.Atoi(limitStr); err == nil && parsedLimit > 0 {
			limit = parsedLimit
		}
	}

	servers, cacheInfo, err := s.controller.SearchRegistryServers(registryID, tag, query, limit)
	if err != nil {
		// FR-008: a registry that needs an unconfigured key is not an error —
		// return an empty result marked unavailable so the overall search still
		// succeeds and the unavailability is visible.
		if errors.Is(err, registries.ErrRegistryKeyMissing) {
			s.writeSuccess(w, contracts.SearchRegistryServersResponse{
				RegistryID:  registryID,
				Servers:     []contracts.RepositoryServer{},
				Total:       0,
				Query:       query,
				Tag:         tag,
				Unavailable: &contracts.RegistryUnavailable{Reason: err.Error()},
			})
			return
		}
		s.logger.Errorw("Failed to search registry servers", "registry", registryID, "error", err)
		s.writeError(w, r, http.StatusInternalServerError, fmt.Sprintf("Failed to search servers: %v", err))
		return
	}

	// Convert to contracts.RepositoryServer
	contractServers := make([]contracts.RepositoryServer, len(servers))
	for i, srv := range servers {
		srvMap, ok := srv.(map[string]interface{})
		if !ok {
			s.logger.Warnw("Invalid server type", "server", srv)
			continue
		}

		contractSrv := contracts.RepositoryServer{
			ID:            getString(srvMap, "id"),
			Name:          getString(srvMap, "name"),
			Description:   getString(srvMap, "description"),
			URL:           getString(srvMap, "url"),
			SourceCodeURL: getString(srvMap, "source_code_url"),
			InstallCmd:    getString(srvMap, "installCmd"),
			ConnectURL:    getString(srvMap, "connectUrl"),
			UpdatedAt:     getString(srvMap, "updatedAt"),
			CreatedAt:     getString(srvMap, "createdAt"),
			Registry:      getString(srvMap, "registry"),
		}

		// Parse repository_info if present
		if repoInfo, ok := srvMap["repository_info"].(map[string]interface{}); ok {
			contractSrv.RepositoryInfo = &contracts.RepositoryInfo{}
			if npm, ok := repoInfo["npm"].(map[string]interface{}); ok {
				contractSrv.RepositoryInfo.NPM = &contracts.NPMPackageInfo{
					Exists:     getBool(npm, "exists"),
					InstallCmd: getString(npm, "install_cmd"),
				}
			}
		}

		contractServers[i] = contractSrv
	}

	response := contracts.SearchRegistryServersResponse{
		RegistryID: registryID,
		Servers:    contractServers,
		Total:      len(contractServers),
		Query:      query,
		Tag:        tag,
		Cache:      cacheInfo,
	}

	s.writeSuccess(w, response)
}

// handleAddFromRegistry godoc
// @Summary      Add an upstream server from a registry reference
// @Description  Resolves a registry server reference server-side, re-derives a validated config, and persists it quarantined (spec 070 keystone). The client never sends a config blob — command/args/url and the quarantine flag are derived from the registry entry, not the request.
// @Tags         registries
// @Accept       json
// @Produce      json
// @Param        id        path      string                            true   "Registry ID"
// @Param        serverId  path      string                            true   "Server ID within the registry"
// @Param        body      body      contracts.AddFromRegistryRequest  false  "Optional overrides (name, env, enabled)"
// @Success      200       {object}  contracts.SuccessResponse         "Server added (quarantined)"
// @Failure      400       {object}  contracts.ErrorResponse           "no_install_info | missing_required_input | duplicate_name | recipe_env_fixed"
// @Failure      404       {object}  contracts.ErrorResponse           "registry_not_found | server_not_found"
// @Failure      409       {object}  contracts.ErrorResponse           "service_conflict (a service of that name already runs something else)"
// @Failure      500       {object}  contracts.ErrorResponse           "Internal server error"
// @Security     ApiKeyAuth
// @Security     ApiKeyQuery
// @Failure      403 {object} contracts.ErrorResponse "Forbidden (agent tokens cannot add servers)"
// @Router       /api/v1/registries/{id}/servers/{serverId}/add [post]
// decodePathParam percent-decodes a chi path parameter. chi matches routes on
// the raw (encoded) path, so parameters that legitimately contain reserved
// characters such as "/" (encoded as %2F) arrive encoded. On a malformed escape
// sequence it returns the original value unchanged so the downstream lookup can
// surface a normal not-found rather than a decode panic.
func decodePathParam(raw string) string {
	if decoded, err := url.PathUnescape(raw); err == nil {
		return decoded
	}
	return raw
}

// decodeServerIDParam percent-decodes the {id} path param of the /servers/{id}
// route subtree in place. chi matches the parent /servers/{id} segment (and thus
// populates "id") before mounting this subrouter, so the value is available to
// this middleware. Slash-name servers (io.github.owner/repo) arrive as
// io.github.owner%2Frepo; decoding here makes every sub-resource handler's
// exact-match server lookup work without each one having to call
// decodePathParam (MCP-1118).
func decodeServerIDParam(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if rctx := chi.RouteContext(r.Context()); rctx != nil {
			for i, k := range rctx.URLParams.Keys {
				if k == "id" {
					rctx.URLParams.Values[i] = decodePathParam(rctx.URLParams.Values[i])
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) handleAddFromRegistry(w http.ResponseWriter, r *http.Request) {
	// chi routes on RawPath, so path params arrive percent-encoded. Official
	// modelcontextprotocol/registry v0.1 ids are namespace/name, so the slash
	// reaches us as %2F and must be decoded before the exact-match registry
	// lookup, otherwise every namespaced server is un-addable (MCP-1056).
	registryID := decodePathParam(chi.URLParam(r, "id"))
	serverID := decodePathParam(chi.URLParam(r, "serverId"))
	if registryID == "" || serverID == "" {
		s.writeError(w, r, http.StatusBadRequest, "registry id and server id are required")
		return
	}

	// Body is optional: missing/empty body means "no overrides".
	var req contracts.AddFromRegistryRequest
	if r.Body != nil {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			s.writeError(w, r, http.StatusBadRequest, fmt.Sprintf("Invalid request body: %v", err))
			return
		}
	}

	if err := contracts.ValidateEnvKeys(req.Env); err != nil {
		s.writeError(w, r, http.StatusBadRequest, err.Error())
		return
	}

	logger := s.getRequestLogger(r)
	cfg, rerr, err := s.controller.AddServerFromRegistryRef(r.Context(), registryID, serverID, req.Name, req.Env, req.Enabled)
	if err != nil {
		status := registryAddErrorStatus(rerr.Code)
		if status >= http.StatusInternalServerError {
			logger.Errorw("Add from registry failed", "registry", registryID, "server", serverID, "error", err)
		}
		s.writeRegistryAddError(w, r, status, rerr)
		return
	}
	if cfg == nil {
		// A controller that reports success without a server config (the
		// test doubles do) used to be dereferenced here; chi's recoverer
		// turned that into a bare 500 — and on windows/amd64 the recovered
		// hardware fault corrupts the Go heap under Go 1.26 (golang/go#81238),
		// so the httpapi test binary then died in a later GC. Same
		// nil-tolerance as redactedRegistrySummary.
		logger.Errorw("Add from registry returned no server config", "registry", registryID, "server", serverID)
		s.writeError(w, r, http.StatusInternalServerError, "registry returned no server configuration")
		return
	}

	// Issue #1148, round 8: the MCP twin of this handler
	// (`upstream_servers add_from_registry`) has sourced this echo from the
	// shared redacted view since round 1; this one still read the struct, so a
	// registry entry carrying `?token=…` or a `--api-key …` arg vector was
	// masked on one surface and republished on the other. Same summary, same
	// view, one answer.
	registryView := oauth.RedactedConfigView("", cfg)
	s.writeSuccess(w, contracts.AddFromRegistryData{
		Server: contracts.AddedServerSummary{
			Name:        cfg.Name,
			Protocol:    cfg.Protocol,
			Command:     viewString(registryView, "command", cfg.Command),
			Args:        oauth.LiveRedaction.Argv(cfg.Args),
			URL:         viewString(registryView, "url", cfg.URL),
			Enabled:     cfg.Enabled,
			Quarantined: cfg.Quarantined,
		},
	})
}

// handleAddRegistrySource godoc
// @Summary      Add a user-supplied registry source
// @Description  Adds a generic modelcontextprotocol/registry v0.1 https endpoint as a custom registry (MCP-866). The source is always tagged custom/unverified, so every server discovered through it lands quarantined and can never skip quarantine.
// @Tags         registries
// @Accept       json
// @Produce      json
// @Param        body  body      contracts.AddRegistrySourceRequest  true  "Registry source (https url + optional protocol/id/name)"
// @Success      200   {object}  contracts.SuccessResponse           "Registry source added"
// @Failure      400   {object}  contracts.ErrorResponse             "invalid_registry_url"
// @Failure      403   {object}  contracts.ErrorResponse             "registries_locked"
// @Failure      409   {object}  contracts.ErrorResponse             "registry_shadows_builtin | duplicate_registry"
// @Security     ApiKeyAuth
// @Security     ApiKeyQuery
// @Failure      403 {object} contracts.ErrorResponse "Forbidden (agent tokens cannot mutate registries)"
// @Router       /api/v1/registries [post]
func (s *Server) handleAddRegistrySource(w http.ResponseWriter, r *http.Request) {
	var req contracts.AddRegistrySourceRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		s.writeError(w, r, http.StatusBadRequest, fmt.Sprintf("Invalid request body: %v", err))
		return
	}
	if req.URL == "" {
		s.writeError(w, r, http.StatusBadRequest, "url is required")
		return
	}

	logger := s.getRequestLogger(r)
	entry, rerr, err := s.controller.AddRegistrySourceRef(req.URL, req.Protocol, req.ID, req.Name)
	if err != nil {
		status := registryAddErrorStatus(rerr.Code)
		if status >= http.StatusInternalServerError {
			logger.Errorw("Add registry source failed", "url", req.URL, "error", err)
		}
		s.writeRegistryAddError(w, r, status, rerr)
		return
	}

	s.writeSuccess(w, contracts.AddRegistrySourceData{
		Registry: redactedRegistrySummary(entry),
	})
}

// handleRemoveRegistrySource godoc
// @Summary      Remove a user-added custom registry source
// @Description  Removes a custom/unverified registry previously added via add-source (MCP-1057). Built-in registries are refused with registry_shadows_builtin; an unknown id yields registry_not_found. The change is persisted copy-on-write.
// @Tags         registries
// @Produce      json
// @Param        id   path      string  true  "Registry ID"
// @Success      200  {object}  contracts.SuccessResponse  "Registry source removed"
// @Failure      400  {object}  contracts.ErrorResponse    "Registry ID is required"
// @Failure      403  {object}  contracts.ErrorResponse    "registries_locked"
// @Failure      404  {object}  contracts.ErrorResponse    "registry_not_found"
// @Failure      409  {object}  contracts.ErrorResponse    "registry_shadows_builtin"
// @Security     ApiKeyAuth
// @Security     ApiKeyQuery
// @Router       /api/v1/registries/{id} [delete]
func (s *Server) handleRemoveRegistrySource(w http.ResponseWriter, r *http.Request) {
	registryID := decodePathParam(chi.URLParam(r, "id"))
	if registryID == "" {
		s.writeError(w, r, http.StatusBadRequest, "Registry ID is required")
		return
	}

	logger := s.getRequestLogger(r)
	entry, rerr, err := s.controller.RemoveRegistrySourceRef(registryID)
	if err != nil {
		status := registryAddErrorStatus(rerr.Code)
		if status >= http.StatusInternalServerError {
			logger.Errorw("Remove registry source failed", "id", registryID, "error", err)
		}
		s.writeRegistryAddError(w, r, status, rerr)
		return
	}

	s.writeSuccess(w, contracts.RemoveRegistrySourceData{
		Registry: redactedRegistrySummary(entry),
	})
}

// handleEditRegistrySource godoc
// @Summary      Edit a user-added custom registry source
// @Description  Updates a custom registry previously added via add-source (MCP-1072): name, url, servers-url. Empty fields are left unchanged. Built-in registries are refused with registry_shadows_builtin; an unknown id yields registry_not_found; a non-https url yields invalid_registry_url. The change is persisted copy-on-write.
// @Tags         registries
// @Accept       json
// @Produce      json
// @Param        id    path      string                               true  "Registry ID"
// @Param        body  body      contracts.EditRegistrySourceRequest  true  "Fields to update (name/url/servers_url; empty = unchanged)"
// @Success      200   {object}  contracts.SuccessResponse            "Registry source updated"
// @Failure      400   {object}  contracts.ErrorResponse              "Registry ID is required | invalid_registry_url"
// @Failure      403   {object}  contracts.ErrorResponse              "registries_locked"
// @Failure      404   {object}  contracts.ErrorResponse              "registry_not_found"
// @Failure      409   {object}  contracts.ErrorResponse              "registry_shadows_builtin"
// @Security     ApiKeyAuth
// @Security     ApiKeyQuery
// @Router       /api/v1/registries/{id} [put]
func (s *Server) handleEditRegistrySource(w http.ResponseWriter, r *http.Request) {
	registryID := decodePathParam(chi.URLParam(r, "id"))
	if registryID == "" {
		s.writeError(w, r, http.StatusBadRequest, "Registry ID is required")
		return
	}

	var req contracts.EditRegistrySourceRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		s.writeError(w, r, http.StatusBadRequest, fmt.Sprintf("Invalid request body: %v", err))
		return
	}

	logger := s.getRequestLogger(r)
	entry, rerr, err := s.controller.EditRegistrySourceRef(registryID, req.Name, req.URL, req.ServersURL)
	if err != nil {
		status := registryAddErrorStatus(rerr.Code)
		if status >= http.StatusInternalServerError {
			logger.Errorw("Edit registry source failed", "id", registryID, "error", err)
		}
		s.writeRegistryAddError(w, r, status, rerr)
		return
	}

	s.writeSuccess(w, contracts.EditRegistrySourceData{
		Registry: redactedRegistrySummary(entry),
	})
}

// handleRefreshRegistryCache godoc
// @Summary      Refresh a registry's cached server list
// @Description  Invalidates the cached server lists for a registry so the next search re-fetches fresh data from the source (spec 070 FR-007). Returns how many cache entries were dropped.
// @Tags         registries
// @Produce      json
// @Param        id   path      string  true  "Registry ID"
// @Success      200  {object}  contracts.RefreshRegistryResponse  "Registry cache refreshed"
// @Failure      400  {object}  contracts.ErrorResponse            "Registry ID is required"
// @Failure      500  {object}  contracts.ErrorResponse            "Failed to refresh registry cache"
// @Router       /api/v1/registries/{id}/refresh [post]
func (s *Server) handleRefreshRegistryCache(w http.ResponseWriter, r *http.Request) {
	registryID := decodePathParam(chi.URLParam(r, "id"))
	if registryID == "" {
		s.writeError(w, r, http.StatusBadRequest, "Registry ID is required")
		return
	}

	cleared, err := s.controller.RefreshRegistryCache(registryID)
	if err != nil {
		s.logger.Errorw("Failed to refresh registry cache", "registry", registryID, "error", err)
		s.writeError(w, r, http.StatusInternalServerError, fmt.Sprintf("Failed to refresh registry cache: %v", err))
		return
	}

	s.writeSuccess(w, contracts.RefreshRegistryResponse{
		RegistryID: registryID,
		Cleared:    cleared,
	})
}

// registryAddErrorStatus maps a stable add-from-registry error code to its HTTP
// status (spec 070 contract). An unknown/empty code is an internal error.
func registryAddErrorStatus(code string) int {
	switch code {
	case "registry_not_found", "server_not_found":
		return http.StatusNotFound
	case "no_install_info", "missing_required_input", "duplicate_name", "invalid_registry_url",
		"registry_source_unusable", "unsupported_registry_protocol", "recipe_env_fixed":
		return http.StatusBadRequest
	case "recipe_not_allowed":
		return http.StatusForbidden
	case "registries_locked":
		return http.StatusForbidden
	case "registry_shadows_builtin", "duplicate_registry", "service_conflict":
		return http.StatusConflict
	default:
		return http.StatusInternalServerError
	}
}

// writeRegistryAddError writes the structured cross-surface error envelope so
// every surface can read the same stable `code` and (for missing inputs) the
// exact keys to supply.
func (s *Server) writeRegistryAddError(w http.ResponseWriter, r *http.Request, status int, rerr *contracts.RegistryAddError) {
	requestID := reqcontext.GetRequestID(r.Context())
	body := struct {
		Success       bool     `json:"success"`
		Error         string   `json:"error"`
		Code          string   `json:"code"`
		MissingInputs []string `json:"missing_inputs,omitempty"`
		RequestID     string   `json:"request_id,omitempty"`
	}{
		Success:       false,
		Error:         rerr.Message,
		Code:          rerr.Code,
		MissingInputs: rerr.MissingInputs,
		RequestID:     requestID,
	}
	s.writeJSON(w, status, body)
}

// Helper functions for type conversion
func getString(m map[string]interface{}, key string) string {
	if val, ok := m[key].(string); ok {
		return val
	}
	return ""
}

func getBool(m map[string]interface{}, key string) bool {
	if val, ok := m[key].(bool); ok {
		return val
	}
	return false
}

// Session management handlers

// handleGetSessions godoc
// @Summary      Get active MCP sessions
// @Description  Retrieves paginated list of active and recent MCP client sessions. Each session represents a connection from an MCP client to MCPProxy, tracking initialization time, tool calls, and connection status.
// @Tags         sessions
// @Produce      json
// @Param        limit   query     int                               false  "Maximum number of sessions to return (1-100, default 10)"
// @Param        offset  query     int                               false  "Number of sessions to skip for pagination (default 0)"
// @Param        status  query     string                            false  "Filter by session status"  Enums(active, closed)
// @Param        profile query     string                            false  "Filter by the session's latest effective profile; - selects sessions with none (Spec 108)"
// @Param        client  query     string                            false  "Filter by the client id the session's credential is bound to; - selects sessions with none (Spec 108)"
// @Param        token   query     string                            false  "Filter by the token name the session initialized with; - selects sessions with none (Spec 108)"
// @Param        agent   query     string                            false  "Alias of token"
// @Success      200     {object}  contracts.GetSessionsResponse     "Sessions retrieved successfully"
// @Failure      400     {object}  contracts.ErrorResponse           "Invalid status filter, token and agent naming different tokens, or client_name (not supported here; filter by client)"
// @Failure      401     {object}  contracts.ErrorResponse           "Unauthorized - missing or invalid API key"
// @Failure      403     {object}  contracts.ErrorResponse           "Agent tokens cannot read MCP session history"
// @Failure      405     {object}  contracts.ErrorResponse           "Method not allowed"
// @Failure      500     {object}  contracts.ErrorResponse           "Failed to get sessions"
// @Security     ApiKeyAuth
// @Security     ApiKeyQuery
// @Router       /api/v1/sessions [get]
func (s *Server) handleGetSessions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		s.writeError(w, r, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}

	if !s.requireAdminRead(w, r, sessionsDenialMessage) {
		return
	}

	// Spec 108 FR-031: /sessions honours profile, client and token (`agent` is
	// an alias of token). client_name is advisory and not filterable here.
	if !rejectUnsupportedScopeFilters(w, r, "profile", "client", "token") {
		return
	}
	if !s.rejectClientNameParam(w, r) {
		return
	}

	// Parse query parameters
	limitStr := r.URL.Query().Get("limit")
	offsetStr := r.URL.Query().Get("offset")

	limit := 10 // default for sessions
	if limitStr != "" {
		if parsed, err := strconv.Atoi(limitStr); err == nil && parsed > 0 && parsed <= 100 {
			limit = parsed
		}
	}

	offset := 0
	if offsetStr != "" {
		if parsed, err := strconv.Atoi(offsetStr); err == nil && parsed >= 0 {
			offset = parsed
		}
	}

	// Status filter. The domain is closed ("active" / "closed"), so an unknown
	// value is a client bug — rejecting it is honest, where silently ignoring it
	// would return unfiltered sessions that the caller believes are filtered.
	status := r.URL.Query().Get("status")
	if status != "" && status != "active" && status != "closed" {
		s.writeError(w, r, http.StatusBadRequest, "Invalid status. Use 'active' or 'closed'")
		return
	}

	sessionFilter, err := sessionFilterFromQuery(r.URL.Query(), limit, status)
	if err != nil {
		s.writeError(w, r, http.StatusBadRequest, err.Error())
		return
	}
	sessionFilter.Offset = offset

	// Get recent sessions from controller
	sessions, total, err := s.controller.GetRecentSessions(sessionFilter)
	if err != nil {
		s.logger.Errorw("Failed to get sessions", "error", err)
		s.writeError(w, r, http.StatusInternalServerError, "Failed to get sessions")
		return
	}

	// Convert to non-pointer slice
	sessionList := make([]contracts.MCPSession, 0, len(sessions))
	for _, session := range sessions {
		if session != nil {
			sessionList = append(sessionList, *session)
		}
	}

	response := contracts.GetSessionsResponse{
		Sessions: sessionList,
		Total:    total,
		Limit:    limit,
		Offset:   offset,
	}

	s.writeSuccess(w, response)
}

// handleGetSessionDetail godoc
// @Summary      Get MCP session details by ID
// @Description  Retrieves detailed information about a specific MCP client session including initialization parameters, connection status, tool call count, and activity timestamps.
// @Tags         sessions
// @Produce      json
// @Param        id   path      string                                  true  "Session ID"
// @Success      200  {object}  contracts.GetSessionDetailResponse      "Session details retrieved successfully"
// @Failure      400  {object}  contracts.ErrorResponse                 "Session ID required"
// @Failure      401  {object}  contracts.ErrorResponse                 "Unauthorized - missing or invalid API key"
// @Failure      403  {object}  contracts.ErrorResponse                 "Agent tokens cannot read MCP session history"
// @Failure      404  {object}  contracts.ErrorResponse                 "Session not found"
// @Failure      405  {object}  contracts.ErrorResponse                 "Method not allowed"
// @Security     ApiKeyAuth
// @Security     ApiKeyQuery
// @Router       /api/v1/sessions/{id} [get]
func (s *Server) handleGetSessionDetail(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		s.writeError(w, r, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}

	if !s.requireAdminRead(w, r, sessionsDenialMessage) {
		return
	}

	id := chi.URLParam(r, "id")
	if id == "" {
		s.writeError(w, r, http.StatusBadRequest, "Session ID required")
		return
	}

	// Get session by ID
	session, err := s.controller.GetSessionByID(id)
	if err != nil {
		s.logger.Errorw("Failed to get session detail", "id", id, "error", err)
		s.writeError(w, r, http.StatusNotFound, "Session not found")
		return
	}

	response := contracts.GetSessionDetailResponse{
		Session: *session,
	}

	s.writeSuccess(w, response)
}

// handleGetDockerStatus godoc
// @Summary Get Docker status
// @Description Retrieve current Docker availability and recovery status
// @Tags docker
// @Produce json
// @Security ApiKeyAuth
// @Security ApiKeyQuery
// @Success 200 {object} contracts.SuccessResponse "Docker status information"
// @Failure 500 {object} contracts.ErrorResponse "Internal server error"
// @Router /api/v1/docker/status [get]
func (s *Server) handleGetDockerStatus(w http.ResponseWriter, r *http.Request) {
	status := s.controller.GetDockerRecoveryStatus()
	if status == nil {
		s.writeError(w, r, http.StatusInternalServerError, "failed to get Docker status")
		return
	}

	// Report GENUINE daemon availability from a real probe, not the synthetic
	// DockerAvailable:true that GetDockerRecoveryStatus returns when Docker
	// recovery is disabled (isolation off). See MCP-2478: the dashboard bound
	// its "Docker isolation active" badge to docker_available and lit up on
	// hosts that have no Docker daemon at all. The recovery fields below stay
	// purely diagnostic.
	dockerAvailable := s.controller.IsDockerAvailable()

	// isolation_enabled lets the UI label the badge "active" only when the user
	// actually turned Docker isolation on AND the daemon is reachable.
	isolationEnabled := false
	if cfg, err := s.controller.GetConfig(); err == nil && cfg != nil && cfg.DockerIsolation != nil {
		isolationEnabled = cfg.DockerIsolation.Enabled
	}

	response := map[string]interface{}{
		"docker_available":  dockerAvailable,
		"isolation_enabled": isolationEnabled,
		"recovery_mode":     status.RecoveryMode,
		"failure_count":     status.FailureCount,
		"attempts_since_up": status.AttemptsSinceUp,
		"last_attempt":      status.LastAttempt,
		// Round 8: a Docker daemon failure quotes the `docker run` command line
		// it choked on, `-e API_KEY=…` and all. One shared free-text rule.
		"last_error":         oauth.ScrubUpstreamText(status.LastError),
		"last_successful_at": status.LastSuccessfulAt,
	}

	s.writeSuccess(w, response)
}

// approveToolsRequest is the body of POST /api/v1/servers/{id}/tools/approve.
type approveToolsRequest struct {
	Tools      []string `json:"tools"`
	ApproveAll bool     `json:"approve_all"`
	// ExpectedHashes binds the approval to the reviewed definitions (Spec
	// 117 PR-2, #1566): tool name -> the review's current_hash. Absent or
	// null is an unbound (legacy) request; {} is bound.
	ExpectedHashes map[string]string `json:"expected_hashes,omitempty" extensions:"x-nullable"`
	// ExpectedIncarnation binds the approval to the server the client
	// reviewed (Spec 116 FR-017); 409 server_replaced on a mismatch. It is
	// independent of ExpectedHashes and the two may be sent together.
	ExpectedIncarnation int64 `json:"expected_incarnation,omitempty"`
	// ApproveTitles is the Spec 137 FR-012 title intent: the tools whose
	// titles the client displayed in this confirmation. Only a bound request
	// (expected_hashes) may carry it; each named tool must also be in tools
	// (or, with approve_all, have a pending title). The valid pending titles
	// of the named tools are approved together with their contracts; an
	// approved tool named here gets its titles approved alone. Absent or
	// empty approves contracts only.
	ApproveTitles titleIntent `json:"approve_titles,omitempty"`
}

// jsonDuplicateKey reports the first object key repeated within one JSON
// object at any depth. Top-level keys are request fields, which
// encoding/json matches case-insensitively, so they compare case-folded;
// nested keys (tool names in expected_hashes) compare exactly. Numbers are
// read as json.Number so a value beyond float64 (which encoding/json skips in
// an unknown field) cannot end the walk early; any walk error is returned so
// the caller fails closed (Spec 137 review round 28).
const jsonDuplicateKeyMaxDepth = 10000

func jsonDuplicateKey(data []byte) (string, bool, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	depth := 0
	var walk func() (string, bool, error)
	walk = func() (string, bool, error) {
		tok, err := dec.Token()
		if err != nil {
			return "", false, err
		}
		delim, ok := tok.(json.Delim)
		if !ok {
			return "", false, nil
		}
		// encoding/json refuses nesting deeper than 10,000; the walk stops
		// there too instead of recursing through an 8 MiB body (round 29).
		if depth >= jsonDuplicateKeyMaxDepth {
			return "", false, errors.New("JSON nesting too deep")
		}
		switch delim {
		case '{':
			topLevel := depth == 0
			depth++
			defer func() { depth-- }()
			seen := make(map[string]struct{})
			for dec.More() {
				kt, err := dec.Token()
				if err != nil {
					return "", false, err
				}
				key, _ := kt.(string)
				// Top-level keys are struct fields, which encoding/json
				// matches with Unicode simple folding; nested keys (tool
				// names) are exact.
				id := key
				if topLevel {
					id = simpleFoldKey(key)
				}
				if _, dup := seen[id]; dup {
					return key, true, nil
				}
				seen[id] = struct{}{}
				if k, dup, err := walk(); dup || err != nil {
					return k, dup, err
				}
			}
		case '[':
			depth++
			defer func() { depth-- }()
			for dec.More() {
				if k, dup, err := walk(); dup || err != nil {
					return k, dup, err
				}
			}
		}
		_, err = dec.Token() // closing delimiter
		return "", false, err
	}
	return walk()
}

// simpleFoldKey maps s to one representative of its Unicode simple-folding
// class (the smallest rune of each rune's fold orbit), so two strings are
// strings.EqualFold exactly when their keys are equal.
func simpleFoldKey(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		low := r
		for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
			if f < low {
				low = f
			}
		}
		b.WriteRune(low)
	}
	return b.String()
}

// approveToolsBodyMaxBytes bounds a tools/approve request body: about
// 40,000 bound tool entries, far above any real review.
const approveToolsBodyMaxBytes = 8 << 20

// errTitleIntentEntry refuses a null or empty approve_titles entry.
var errTitleIntentEntry = errors.New("approve_titles entries must be tool names: null or empty entries are not allowed")

// titleIntent decodes approve_titles into a fresh slice each time, so a
// repeated approve_titles field cannot keep an element of an earlier one
// (encoding/json reuses a slice's backing array and leaves a string
// untouched for null), and rejects null or empty entries as malformed.
type titleIntent []string

func (ti *titleIntent) UnmarshalJSON(data []byte) error {
	var raw []*string
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	if raw == nil {
		*ti = nil
		return nil
	}
	out := make(titleIntent, 0, len(raw))
	for _, name := range raw {
		if name == nil || *name == "" {
			return errTitleIntentEntry
		}
		out = append(out, *name)
	}
	*ti = out
	return nil
}

// reviewedTitleController is the controller half of the Spec 137 title
// intent.
type reviewedTitleController interface {
	ApproveToolsReviewedWithTitlesOutcomeAt(serverName string, toolNames []string, allTools bool, expected map[string]string, titles []string, approvedBy string, expectedIncarnation int64) (internalRuntime.TitleApprovalOutcome, error)
}

// errTitleIntentUnsupported refuses a title intent the controller cannot
// honour: approving the contracts alone would silently drop what the client
// asked for.
var errTitleIntentUnsupported = fmt.Errorf("%w: not supported by this server", internalRuntime.ErrTitleIntentInvalid)

// approveAllReviewed / approveToolsReviewed run the review-bound writers,
// carrying the expected incarnation when the controller supports it.
//
// titlesApproved is the number of tools whose titles the locked operation
// approved (Spec 137); -1 when the request carried no title intent.
func (s *Server) approveAllReviewed(serverID string, expected map[string]string, titles []string, inc int64) (count, titlesApproved int, err error) {
	if len(titles) > 0 {
		tc, ok := s.controller.(reviewedTitleController)
		if !ok {
			return 0, -1, errTitleIntentUnsupported
		}
		out, err := tc.ApproveToolsReviewedWithTitlesOutcomeAt(serverID, nil, true, expected, titles, "api", inc)
		return out.Approved, out.TitlesApproved, err
	}
	if ic, ok := s.controller.(reviewedIncarnationController); ok {
		count, err = ic.ApproveAllToolsReviewedAt(serverID, expected, "api", inc)
		return count, -1, err
	}
	count, err = s.controller.ApproveAllToolsReviewed(serverID, expected, "api")
	return count, -1, err
}

func (s *Server) approveToolsReviewed(serverID string, tools []string, expected map[string]string, titles []string, inc int64) (titlesApproved int, err error) {
	if len(titles) > 0 {
		tc, ok := s.controller.(reviewedTitleController)
		if !ok {
			return -1, errTitleIntentUnsupported
		}
		out, err := tc.ApproveToolsReviewedWithTitlesOutcomeAt(serverID, tools, false, expected, titles, "api", inc)
		return out.TitlesApproved, err
	}
	return -1, s.approveToolsReviewedPlain(serverID, tools, expected, inc)
}

func (s *Server) approveToolsReviewedPlain(serverID string, tools []string, expected map[string]string, inc int64) error {
	if ic, ok := s.controller.(reviewedIncarnationController); ok {
		_, err := ic.ApproveToolsReviewedAt(serverID, tools, expected, "api", inc)
		return err
	}
	_, err := s.controller.ApproveToolsReviewed(serverID, tools, expected, "api")
	return err
}

// handleApproveTools handles POST /api/v1/servers/{id}/tools/approve
//
// @Summary Approve tools for a server
// @Description Approves the given pending/changed tools (or all of them with approve_all). With expected_hashes (tool name -> the review's current_hash) the approval is bound to the reviewed definitions: when a requested tool (approve_all: any pending or changed tool) no longer matches, the response is 409 review_out_of_date and nothing is approved. approve_titles (bound requests only) names the tools whose pending titles the client showed; their titles are approved in the same write (Spec 137). Without it no title is approved.
// @Tags servers
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Security ApiKeyQuery
// @Param id path string true "Server name"
// @Param body body approveToolsRequest true "Tools to approve, or approve_all, with an optional review binding"
// @Success 200 {object} contracts.SuccessResponse "Approval outcome"
// @Failure 400 {object} contracts.ErrorResponse "Invalid request"
// @Failure 409 {object} StaleReviewErrorResponse "The review is out of date; nothing was approved"
// @Router /api/v1/servers/{id}/tools/approve [post]
func (s *Server) handleApproveTools(w http.ResponseWriter, r *http.Request) {
	serverID := chi.URLParam(r, "id")
	if serverID == "" {
		s.writeError(w, r, http.StatusBadRequest, "Server ID required")
		return
	}

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, approveToolsBodyMaxBytes))
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			s.writeError(w, r, http.StatusBadRequest, fmt.Sprintf("Request body is larger than %d bytes", approveToolsBodyMaxBytes))
			return
		}
		s.writeError(w, r, http.StatusBadRequest, fmt.Sprintf("Invalid request body: %v", err))
		return
	}
	// A repeated field is ambiguous: encoding/json merges maps and keeps
	// earlier slice elements, so a binding sent once could survive a later
	// empty one (Spec 137 review round 23).
	if key, dup, err := jsonDuplicateKey(body); err != nil {
		s.writeError(w, r, http.StatusBadRequest, fmt.Sprintf("Invalid request body: %v", err))
		return
	} else if dup {
		s.writeError(w, r, http.StatusBadRequest, fmt.Sprintf("Invalid request body: duplicate field %q", key))
		return
	}
	var req approveToolsRequest
	if err := json.Unmarshal(body, &req); err != nil {
		s.writeError(w, r, http.StatusBadRequest, fmt.Sprintf("Invalid request body: %v", err))
		return
	}
	if req.ExpectedIncarnation < 0 {
		// Zero means unbound; a negative value is malformed and must not
		// fall back to the current server (as the skills endpoints refuse).
		s.writeError(w, r, http.StatusBadRequest, "expected_incarnation must not be negative")
		return
	}
	bound := req.ExpectedHashes != nil
	ic := s.incarnationController()
	if len(req.ApproveTitles) > 0 && !bound {
		s.writeError(w, r, http.StatusBadRequest, "approve_titles requires expected_hashes: only a review-bound approval can approve titles")
		return
	}
	// titleIntent refused null or empty entries while decoding (400): one
	// dispatched would read as a missing tool and answer 409, which no
	// refresh fixes.
	req.ApproveTitles = uniqueStrings(req.ApproveTitles)

	if req.ApproveAll {
		var (
			count          int
			titlesApproved = -1
			err            error
		)
		switch {
		case bound:
			// Both bindings travel together: the incarnation (server
			// identity) and the hashes (reviewed definitions).
			count, titlesApproved, err = s.approveAllReviewed(serverID, req.ExpectedHashes, req.ApproveTitles, req.ExpectedIncarnation)
		case ic != nil:
			count, err = ic.ApproveAllToolsAt(serverID, "api", req.ExpectedIncarnation)
		default:
			count, err = s.controller.ApproveAllTools(serverID, "api")
		}
		if s.writeStaleReview(w, r, err) {
			return
		}
		if errors.Is(err, internalRuntime.ErrTitleIntentInvalid) {
			s.writeError(w, r, http.StatusBadRequest, err.Error())
			return
		}
		if err != nil {
			s.writeApprovalWriteError(w, r, err, "Failed to approve tools")
			return
		}
		response := map[string]interface{}{
			"approved": count,
			"message":  fmt.Sprintf("Approved %d tools for server %s", count, serverID),
		}
		if _, outcome, ok := s.toolApprovalOutcomeFor(serverID); ok {
			outcome.addTo(response)
			if held := outcome.StillPending + outcome.StillChanged; held > 0 {
				response["message"] = fmt.Sprintf("Approved %d tools for server %s; %d still need review", count, serverID, held)
			}
		} else {
			response["outcome_unavailable"] = true
			response["message"] = fmt.Sprintf("Approved %d tools for server %s, but the remaining tool state could not be read back; check it with GET /api/v1/servers/%s/review", count, serverID, serverID)
		}
		if titlesApproved >= 0 {
			// Counted by the locked operation itself (Spec 137).
			response["titles_approved"] = titlesApproved
			response["message"] = fmt.Sprintf("%s; approved the titles of %d", response["message"], titlesApproved)
		}
		s.writeSuccess(w, response)
		return
	}

	if len(req.Tools) == 0 {
		s.writeError(w, r, http.StatusBadRequest, "Either 'tools' array or 'approve_all: true' required")
		return
	}

	var approveErr error
	titlesApproved := -1
	if bound {
		// A bound request validates, writes and reports each name once
		// (Spec 117 edge case: duplicates).
		req.Tools = uniqueStrings(req.Tools)
		titlesApproved, approveErr = s.approveToolsReviewed(serverID, req.Tools, req.ExpectedHashes, req.ApproveTitles, req.ExpectedIncarnation)
	} else if ic != nil {
		approveErr = ic.ApproveToolsAt(serverID, req.Tools, "api", req.ExpectedIncarnation)
	} else {
		approveErr = s.controller.ApproveTools(serverID, req.Tools, "api")
	}
	if s.writeStaleReview(w, r, approveErr) {
		return
	}
	if errors.Is(approveErr, internalRuntime.ErrTitleIntentInvalid) {
		s.writeError(w, r, http.StatusBadRequest, approveErr.Error())
		return
	}
	if approveErr != nil {
		s.writeApprovalWriteError(w, r, approveErr, "Failed to approve tools")
		return
	}

	// UX-02: report what actually applied. "approved" counts the requested
	// tools whose records now read approved (it used to echo the request
	// length even for names with no record); "not_approved" lists the rest.
	// When the records cannot be read back the outcome is unknown: report 0
	// applied with outcome_unavailable rather than echoing the request.
	approved := 0
	response := map[string]interface{}{"tools": req.Tools}
	if titlesApproved >= 0 {
		// Counted by the locked operation: known even when the readback
		// below fails (Spec 137).
		response["titles_approved"] = titlesApproved
	}
	records, outcome, ok := s.toolApprovalOutcomeFor(serverID)
	if !ok {
		response["approved"] = 0
		response["outcome_unavailable"] = true
		response["message"] = fmt.Sprintf("Approval of %d tools for server %s was submitted, but the resulting state could not be read back; check it with GET /api/v1/servers/%s/review", len(req.Tools), serverID, serverID)
		s.writeSuccess(w, response)
		return
	}
	byName := make(map[string]*storage.ToolApprovalRecord, len(records))
	for _, rec := range records {
		if rec != nil {
			byName[rec.ToolName] = rec
		}
	}
	var notApproved []string
	for _, name := range req.Tools {
		if rec := byName[name]; rec != nil && rec.Status == storage.ToolApprovalStatusApproved {
			approved++
		} else {
			notApproved = append(notApproved, name)
		}
	}
	if len(notApproved) > 0 {
		response["not_approved"] = notApproved
	}
	outcome.addTo(response)
	response["approved"] = approved
	response["message"] = fmt.Sprintf("Approved %d of %d requested tools for server %s", approved, len(req.Tools), serverID)
	if titlesApproved >= 0 {
		response["message"] = fmt.Sprintf("Approved %d of %d requested tools and the titles of %d for server %s", approved, len(req.Tools), titlesApproved, serverID)
	}
	s.writeSuccess(w, response)
}

// handleBlockTools handles POST /api/v1/servers/{id}/tools/block
// A block is an atomic approve+disable performed in the runtime so the pair is
// all-or-nothing — a tool is never left approved+enabled. Mirrors
// handleApproveTools: accepts either {"tools":[...]} or {"block_all":true}.
//
// @Summary Block (approve+disable) tools for a server
// @Description Atomically approves AND disables the given tools (or all pending/changed tools when block_all=true) for a server. The approve and disable land in a single write per tool, so a tool is never left in the approved+enabled state. The "blocked" field counts tools actually blocked. An optional expected_incarnation binds the write to the reviewed server (Spec 116): a remove and re-add since then answers 409 server_replaced and writes nothing.
// @Tags servers
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Security ApiKeyQuery
// @Param id path string true "Server ID or name"
// @Success 200 {object} contracts.SuccessResponse "Block result"
// @Failure 400 {object} contracts.ErrorResponse "Bad request"
// @Failure 404 {object} contracts.ErrorResponse "Server not found"
// @Failure 409 {object} contracts.ErrorResponse "server_replaced: the server was removed or re-added since expected_incarnation"
// @Failure 500 {object} contracts.ErrorResponse "Internal server error"
// @Failure 403 {object} contracts.ErrorResponse "Forbidden (agent tokens cannot mutate servers)"
// @Router /api/v1/servers/{id}/tools/block [post]
func (s *Server) handleBlockTools(w http.ResponseWriter, r *http.Request) {
	serverID := chi.URLParam(r, "id")
	if serverID == "" {
		s.writeError(w, r, http.StatusBadRequest, "Server ID required")
		return
	}

	var req struct {
		Tools    []string `json:"tools"`
		BlockAll bool     `json:"block_all"`
		// ExpectedIncarnation: Spec 116 FR-017 (see handleApproveTools).
		ExpectedIncarnation int64 `json:"expected_incarnation,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.writeError(w, r, http.StatusBadRequest, fmt.Sprintf("Invalid request body: %v", err))
		return
	}
	ic := s.incarnationController()

	if req.BlockAll {
		var (
			count int
			err   error
		)
		if ic != nil {
			count, err = ic.BlockAllToolsAt(serverID, "api", req.ExpectedIncarnation)
		} else {
			count, err = s.controller.BlockAllTools(serverID, "api")
		}
		if err != nil {
			s.writeApprovalWriteError(w, r, err, "Failed to block tools")
			return
		}
		s.writeSuccess(w, map[string]interface{}{
			"blocked": count,
			"message": fmt.Sprintf("Blocked %d tools for server %s", count, serverID),
		})
		return
	}

	if len(req.Tools) == 0 {
		s.writeError(w, r, http.StatusBadRequest, "Either 'tools' array or 'block_all: true' required")
		return
	}

	var (
		count int
		err   error
	)
	if ic != nil {
		count, err = ic.BlockToolsAt(serverID, req.Tools, "api", req.ExpectedIncarnation)
	} else {
		count, err = s.controller.BlockTools(serverID, req.Tools, "api")
	}
	if err != nil {
		s.writeApprovalWriteError(w, r, err, "Failed to block tools")
		return
	}

	s.writeSuccess(w, map[string]interface{}{
		"blocked": count,
		"tools":   req.Tools,
		"message": fmt.Sprintf("Blocked %d tools for server %s", count, serverID),
	})
}

// handleGetToolDiff handles GET /api/v1/servers/{id}/tools/{tool}/diff
func (s *Server) handleSetToolEnabled(w http.ResponseWriter, r *http.Request) {
	authCtx := auth.AuthContextFromContext(r.Context())
	if authCtx == nil || !authCtx.IsAdmin() {
		s.writeError(w, r, http.StatusForbidden, "operation requires admin access")
		return
	}

	serverID := chi.URLParam(r, "id")
	toolName := decodePathParam(chi.URLParam(r, "tool"))
	if serverID == "" || toolName == "" {
		s.writeError(w, r, http.StatusBadRequest, "Server ID and tool name required")
		return
	}

	var req struct {
		Enabled bool `json:"enabled"`
		// ExpectedIncarnation: Spec 116 FR-017 (see handleApproveTools).
		ExpectedIncarnation int64 `json:"expected_incarnation,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.writeError(w, r, http.StatusBadRequest, fmt.Sprintf("Invalid request body: %v", err))
		return
	}

	// Reject attempts to enable a tool the server config forbids.
	if req.Enabled {
		if configChecker, ok := s.controller.(interface {
			IsToolConfigDenied(serverName, toolName string) bool
		}); ok && configChecker.IsToolConfigDenied(serverID, toolName) {
			s.writeError(w, r, http.StatusConflict,
				"tool is denied by server config (enabled_tools / disabled_tools); remove the config restriction to enable this tool")
			return
		}
	}

	controller, ok := s.controller.(interface {
		SetToolEnabled(serverName, toolName string, enabled bool, updatedBy string) error
	})
	if !ok {
		s.writeError(w, r, http.StatusNotImplemented, "Tool enable toggle not supported by controller")
		return
	}

	var setErr error
	if ic := s.incarnationController(); ic != nil {
		setErr = ic.SetToolEnabledAt(serverID, toolName, req.Enabled, "api", req.ExpectedIncarnation)
	} else {
		setErr = controller.SetToolEnabled(serverID, toolName, req.Enabled, "api")
	}
	if setErr != nil {
		s.writeApprovalWriteError(w, r, setErr, "Failed to update tool enabled state")
		return
	}

	s.writeSuccess(w, map[string]any{
		"server_name": serverID,
		"tool_name":   toolName,
		"enabled":     req.Enabled,
	})
}

// handleSetAllToolsEnabled returns an HTTP handler that bulk-toggles every
// tool of a server to `enabled`. The two route registrations (enable_all,
// disable_all) share this body to keep semantics identical and so the OpenAPI
// docs stay aligned. Response shape mirrors handleSetToolEnabled, plus a
// "changed" count for the bulk variant.
//
// @Summary Enable or disable all tools for a server
// @Description Bulk-toggles every known tool of a server. The "changed" field
//
//	in the response counts tools whose state actually changed (tools already
//	in the desired state are skipped to avoid no-op SSE traffic).
//
// @Tags servers
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Security ApiKeyQuery
// @Param id path string true "Server ID or name"
// @Success 200 {object} contracts.SuccessResponse "Operation result"
// @Param body body expectedIncarnationBody false "Optional incarnation of the reviewed server (Spec 116)"
// @Failure 400 {object} contracts.ErrorResponse "Bad request"
// @Failure 404 {object} contracts.ErrorResponse "Server not found"
// @Failure 409 {object} contracts.ErrorResponse "server_replaced: the server was removed or re-added since expected_incarnation"
// @Failure 500 {object} contracts.ErrorResponse "Internal server error"
// @Router /api/v1/servers/{id}/tools/enable_all [post]
// @Router /api/v1/servers/{id}/tools/disable_all [post]
func (s *Server) handleSetAllToolsEnabled(enabled bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		authCtx := auth.AuthContextFromContext(r.Context())
		if authCtx == nil || !authCtx.IsAdmin() {
			s.writeError(w, r, http.StatusForbidden, "operation requires admin access")
			return
		}

		serverID := chi.URLParam(r, "id")
		if serverID == "" {
			s.writeError(w, r, http.StatusBadRequest, "Server ID required")
			return
		}

		controller, ok := s.controller.(interface {
			SetAllToolsEnabled(serverName string, enabled bool, updatedBy string) (int, error)
		})
		if !ok {
			s.writeError(w, r, http.StatusNotImplemented, "Bulk tool enable toggle not supported by controller")
			return
		}

		expected, err := readOptionalExpectedIncarnation(r)
		if err != nil {
			s.writeError(w, r, http.StatusBadRequest, fmt.Sprintf("Invalid request body: %v", err))
			return
		}
		var changed int
		if ic := s.incarnationController(); ic != nil {
			changed, err = ic.SetAllToolsEnabledAt(serverID, enabled, "api", expected)
		} else {
			changed, err = controller.SetAllToolsEnabled(serverID, enabled, "api")
		}
		if err != nil {
			s.writeApprovalWriteError(w, r, err, "Failed to update tool states")
			return
		}

		s.writeSuccess(w, map[string]any{
			"server_name": serverID,
			"enabled":     enabled,
			"changed":     changed,
		})
	}
}

func (s *Server) handleGetToolDiff(w http.ResponseWriter, r *http.Request) {
	serverID := chi.URLParam(r, "id")
	toolName := decodePathParam(chi.URLParam(r, "tool"))

	if serverID == "" || toolName == "" {
		s.writeError(w, r, http.StatusBadRequest, "Server ID and tool name required")
		return
	}
	if profileController, ok := s.controller.(profileToolVisibilityController); ok &&
		!profileController.ToolAllowedByProfile(r.Context(), serverID, toolName) {
		s.writeError(w, r, http.StatusNotFound, "Tool approval record not found")
		return
	}

	record, err := s.controller.GetToolApproval(serverID, toolName)
	if err != nil {
		if errors.Is(err, storage.ErrToolApprovalNotFound) {
			s.writeError(w, r, http.StatusNotFound, "Tool approval record not found")
			return
		}
		s.writeError(w, r, http.StatusNotFound, fmt.Sprintf("Tool approval record not found: %v", err))
		return
	}

	if record.Status != storage.ToolApprovalStatusChanged {
		s.writeError(w, r, http.StatusNotFound, "No changes detected for this tool")
		return
	}

	// Surface every field that participates in the approval hash so the operator
	// can see exactly what changed. The output schema is part of the hashed
	// contract (internal/runtime/tool_quarantine.go); omitting it here made
	// output-schema-only changes (e.g. an upstream adding a new enum value) look
	// like phantom rug-pull flags because the visible description was unchanged
	// (MCP-2085).
	s.writeSuccess(w, map[string]interface{}{
		"server_name":            record.ServerName,
		"tool_name":              record.ToolName,
		"status":                 record.Status,
		"approved_hash":          record.ApprovedHash,
		"current_hash":           record.CurrentHash,
		"previous_description":   record.PreviousDescription,
		"current_description":    record.CurrentDescription,
		"previous_schema":        record.PreviousSchema,
		"current_schema":         record.CurrentSchema,
		"previous_output_schema": record.PreviousOutputSchema,
		"current_output_schema":  record.CurrentOutputSchema,
		// Why the change is held, when trust_mode: scan produced the hold
		// (spec 086 FR-018). Absent for holds with no scan evidence.
		"held_reason":  record.HeldReason,
		"held_verdict": record.HeldVerdict,
		"held_signals": record.HeldSignals,
	})
}

// handleExportToolDescriptions handles GET /api/v1/servers/{id}/tools/export
func (s *Server) handleExportToolDescriptions(w http.ResponseWriter, r *http.Request) {
	serverID := chi.URLParam(r, "id")
	if serverID == "" {
		s.writeError(w, r, http.StatusBadRequest, "Server ID required")
		return
	}

	// Spec 116 FR-017: read before the records (see handleGetServerTools).
	// Review round 7: settled across the read (readAtSettledIncarnation).
	var records []*storage.ToolApprovalRecord
	incarnation, err := s.readAtSettledIncarnation(serverID, func() error {
		var rerr error
		records, rerr = s.controller.ListToolApprovals(serverID)
		return rerr
	})
	if errors.Is(err, errIncarnationUnsettled) {
		s.writeError(w, r, http.StatusConflict, err.Error())
		return
	}
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, fmt.Sprintf("Failed to list tool approvals: %v", err))
		return
	}
	if profileController, ok := s.controller.(profileToolVisibilityController); ok {
		visible := records[:0]
		for _, record := range records {
			if profileController.ToolAllowedByProfile(r.Context(), record.ServerName, record.ToolName) {
				visible = append(visible, record)
			}
		}
		records = visible
	}

	format := r.URL.Query().Get("format")
	if format == "" {
		format = "json"
	}

	if format == "text" {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		for _, record := range records {
			fmt.Fprintf(w, "=== %s:%s ===\n", record.ServerName, record.ToolName)
			fmt.Fprintf(w, "Status: %s\n", record.Status)
			fmt.Fprintf(w, "Hash: %s\n", record.CurrentHash)
			if record.CurrentDescription != "" {
				fmt.Fprintf(w, "Description:\n%s\n", record.CurrentDescription)
			}
			if record.CurrentSchema != "" {
				fmt.Fprintf(w, "Schema:\n%s\n", record.CurrentSchema)
			}
			fmt.Fprintln(w)
		}
		return
	}

	// JSON format
	type toolExport struct {
		ServerName  string `json:"server_name"`
		ToolName    string `json:"tool_name"`
		Status      string `json:"status"`
		Hash        string `json:"hash"`
		Description string `json:"description"`
		Schema      string `json:"schema,omitempty"`
		Enabled     bool   `json:"enabled"`
		Disabled    bool   `json:"disabled"`
	}

	var exports []toolExport
	for _, record := range records {
		exports = append(exports, toolExport{
			ServerName:  record.ServerName,
			ToolName:    record.ToolName,
			Status:      record.Status,
			Hash:        record.CurrentHash,
			Description: record.CurrentDescription,
			Schema:      record.CurrentSchema,
			Enabled:     !record.Disabled,
			Disabled:    record.Disabled,
		})
	}

	payload := map[string]interface{}{
		"server_name": serverID,
		"tools":       exports,
		"count":       len(exports),
	}
	if incarnation > 0 {
		payload["incarnation"] = incarnation
	}
	s.writeSuccess(w, payload)
}

// handleAnnotationCoverage godoc
// @Summary Get annotation coverage report
// @Description Reports how many upstream tools have MCP annotations vs don't, broken down by server
// @Tags annotations
// @Produce json
// @Security ApiKeyAuth
// @Security ApiKeyQuery
// @Success 200 {object} contracts.SuccessResponse "Annotation coverage report"
// @Router /api/v1/annotations/coverage [get]
func (s *Server) handleAnnotationCoverage(w http.ResponseWriter, r *http.Request) {
	type serverCoverage struct {
		Name            string  `json:"name"`
		TotalTools      int     `json:"total_tools"`
		AnnotatedTools  int     `json:"annotated_tools"`
		CoveragePercent float64 `json:"coverage_percent"`
	}

	type coverageResponse struct {
		TotalTools      int              `json:"total_tools"`
		AnnotatedTools  int              `json:"annotated_tools"`
		CoveragePercent float64          `json:"coverage_percent"`
		Servers         []serverCoverage `json:"servers"`
	}

	allServers, err := s.controller.GetAllServers()
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "Failed to get servers")
		return
	}

	resp := coverageResponse{
		Servers: make([]serverCoverage, 0, len(allServers)),
	}

	for _, srv := range allServers {
		name, _ := srv["name"].(string)
		if name == "" {
			continue
		}
		// #1166: same enumeration gate as GET /api/v1/tools — this route emits
		// one row per server name.
		if !canSeeServer(r.Context(), name) {
			continue
		}
		// #1064: a quarantined server's tools are not available, so they are
		// not part of the annotation-coverage denominator either.
		if quarantined, _ := srv["quarantined"].(bool); quarantined {
			continue
		}

		tools, err := s.controller.GetServerTools(name)
		if err != nil {
			// Skip servers whose tools can't be retrieved (disconnected, etc.)
			continue
		}

		sc := serverCoverage{
			Name:       name,
			TotalTools: len(tools),
		}

		for _, tool := range tools {
			if hasAnnotationHints(tool) {
				sc.AnnotatedTools++
			}
		}

		if sc.TotalTools > 0 {
			sc.CoveragePercent = math.Round(float64(sc.AnnotatedTools)/float64(sc.TotalTools)*10000) / 100
		}

		resp.TotalTools += sc.TotalTools
		resp.AnnotatedTools += sc.AnnotatedTools
		resp.Servers = append(resp.Servers, sc)
	}

	if resp.TotalTools > 0 {
		resp.CoveragePercent = math.Round(float64(resp.AnnotatedTools)/float64(resp.TotalTools)*10000) / 100
	}

	s.writeSuccess(w, resp)
}

// hasAnnotationHints checks if a tool map has meaningful annotation hints.
// A tool is considered "annotated" if its Annotations is non-nil AND at least
// one of ReadOnlyHint, DestructiveHint, IdempotentHint, OpenWorldHint is set.
// Title alone does not count as a meaningful annotation.
func hasAnnotationHints(tool map[string]interface{}) bool {
	ann, ok := tool["annotations"]
	if !ok || ann == nil {
		return false
	}

	// Check if it's a *config.ToolAnnotations (direct from stateview)
	if ta, ok := ann.(*config.ToolAnnotations); ok {
		return ta.ReadOnlyHint != nil || ta.DestructiveHint != nil ||
			ta.IdempotentHint != nil || ta.OpenWorldHint != nil
	}

	// Fallback: check as map (e.g., from JSON round-trip)
	if m, ok := ann.(map[string]interface{}); ok {
		for _, key := range []string{"readOnlyHint", "destructiveHint", "idempotentHint", "openWorldHint"} {
			if v, exists := m[key]; exists && v != nil {
				return true
			}
		}
	}

	return false
}

// toolApprovalPriority returns sort priority (lower = first) for approval status
func toolApprovalPriority(status string) int {
	switch status {
	case "pending":
		return 0
	case "changed":
		return 1
	default:
		return 2
	}
}

// joinValidationMessages renders config validation errors as one client-facing
// message. Messages name headers only, never values (Spec 112).
func joinValidationMessages(errs []config.ValidationError) string {
	msgs := make([]string, 0, len(errs))
	for _, e := range errs {
		msgs = append(msgs, e.Field+": "+e.Message)
	}
	return strings.Join(msgs, "; ")
}

// uniqueStrings returns in without repeats, in first-seen order.
func uniqueStrings(in []string) []string {
	out := make([]string, 0, len(in))
	seen := make(map[string]struct{}, len(in))
	for _, v := range in {
		if _, ok := seen[v]; ok {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	return out
}

// numbersToFloat64 turns every json.Number in v into a float64, as plain
// JSON decoding would have.
func numbersToFloat64(v interface{}) interface{} {
	switch t := v.(type) {
	case json.Number:
		if f, err := t.Float64(); err == nil {
			return f
		}
		return t.String()
	case map[string]interface{}:
		for k, x := range t {
			t[k] = numbersToFloat64(x)
		}
		return t
	case []interface{}:
		for i, x := range t {
			t[i] = numbersToFloat64(x)
		}
		return t
	}
	return v
}

// numbersInRange reports whether every json.Number in v fits a float64.
func numbersInRange(v interface{}) bool {
	switch t := v.(type) {
	case json.Number:
		_, err := t.Float64()
		return err == nil
	case map[string]interface{}:
		for _, x := range t {
			if !numbersInRange(x) {
				return false
			}
		}
	case []interface{}:
		for _, x := range t {
			if !numbersInRange(x) {
				return false
			}
		}
	}
	return true
}
