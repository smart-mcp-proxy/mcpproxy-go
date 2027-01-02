// Package contracts defines typed data transfer objects for API communication
package contracts

import (
	"encoding/json"
	"errors"
	"time"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/clientaddr"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
)

// ErrServerNotFound is returned (wrapped) by controllers when a named upstream
// server does not exist, so the REST layer can answer 404 via errors.Is.
var ErrServerNotFound = errors.New("server not found")

// APIResponse is the standard wrapper for all API responses
type APIResponse struct {
	Success   bool        `json:"success"`
	Data      interface{} `json:"data,omitempty" swaggertype:"object"`
	Error     string      `json:"error,omitempty"`
	RequestID string      `json:"request_id,omitempty"`
	// Policy is the machine-readable refusal of a call a policy rule refused
	// (Spec 149); only on a 403 from a dispatching REST door.
	Policy map[string]interface{} `json:"policy,omitempty" swaggertype:"object"`
}

// Server represents an upstream MCP server configuration and status
type Server struct {
	ID              string            `json:"id"`
	Name            string            `json:"name"`
	URL             string            `json:"url,omitempty"`
	Protocol        string            `json:"protocol"`
	Command         string            `json:"command,omitempty"`
	Args            []string          `json:"args,omitempty"`
	WorkingDir      string            `json:"working_dir,omitempty"`
	Env             map[string]string `json:"env,omitempty"`
	Headers         map[string]string `json:"headers,omitempty"`
	OAuth           *OAuthConfig      `json:"oauth,omitempty"`
	Enabled         bool              `json:"enabled"`
	Quarantined     bool              `json:"quarantined"`
	Connected       bool              `json:"connected"`
	Connecting      bool              `json:"connecting"`
	Status          string            `json:"status"`
	LastError       string            `json:"last_error,omitempty"`
	ConnectedAt     *time.Time        `json:"connected_at,omitempty"`
	LastReconnectAt *time.Time        `json:"last_reconnect_at,omitempty"`
	ReconnectCount  int               `json:"reconnect_count"`
	ToolCount       int               `json:"tool_count"`
	Created         time.Time         `json:"created"`
	Updated         time.Time         `json:"updated"`
	Isolation       *IsolationConfig  `json:"isolation,omitempty"`
	// IsolationDefaults exposes the resolved baseline values that
	// would apply when no per-server override is set. Populated on
	// list/get responses; never consumed on PATCH requests.
	IsolationDefaults *IsolationDefaults `json:"isolation_defaults,omitempty"`
	// IsolationEffective exposes the resolved isolation state (and the rule
	// that decided it) so clients can distinguish "inherits global" from an
	// explicit per-server choice. Read-only; never consumed on PATCH.
	IsolationEffective *IsolationEffective `json:"isolation_effective,omitempty"`
	Authenticated      bool                `json:"authenticated"`                  // OAuth authentication status
	OAuthStatus        string              `json:"oauth_status,omitempty"`         // OAuth status: "authenticated", "expired", "error", "none"
	TokenExpiresAt     *time.Time          `json:"token_expires_at,omitempty"`     // When the OAuth token expires (ISO 8601)
	ToolListTokenSize  int                 `json:"tool_list_token_size,omitempty"` // Token size for this server's tools
	ShouldRetry        bool                `json:"should_retry,omitempty"`
	RetryCount         int                 `json:"retry_count,omitempty"`
	LastRetryTime      *time.Time          `json:"last_retry_time,omitempty"`
	// RetryStopped reports that automatic reconnection has been given up for
	// good because the failure is deterministic and unrecoverable — a missing
	// binary, an image without the interpreter, an unparseable config (GH
	// #1145). It is NOT ordinary exponential backoff, which keeps retrying;
	// nothing will happen until the user fixes the config or restarts the
	// server. RetryStoppedCode is the stable MCPX_* code that proved it and
	// RetryStoppedReason the catalog message explaining how to fix it. All three
	// are omitted for servers that are healthy or still retrying.
	RetryStopped       bool             `json:"retry_stopped,omitempty"`
	RetryStoppedCode   string           `json:"retry_stopped_code,omitempty"`
	RetryStoppedReason string           `json:"retry_stopped_reason,omitempty"`
	UserLoggedOut      bool             `json:"user_logged_out,omitempty"`  // True if user explicitly logged out (prevents auto-reconnection)
	Health             *HealthStatus    `json:"health,omitempty"`           // Unified health status calculated by the backend
	Quarantine         *QuarantineStats `json:"quarantine,omitempty"`       // Tool quarantine metrics for this server
	ReconnectOnUse     bool             `json:"reconnect_on_use,omitempty"` // Attempt reconnection when a tool call targets this disconnected server
	// AutoApproveToolChanges mirrors config.ServerConfig.AutoApproveToolChanges
	// (MCP-2930): the per-server intent to auto-approve new/changed tools past
	// the trust baseline. Tri-state *bool — nil means "never set" (omitted from
	// the payload), so the Web UI toggle (MCP-2932) can distinguish unset from
	// an explicit false. Read-only on the GET path; PATCH/POST accept it via
	// AddServerRequest.
	AutoApproveToolChanges *bool `json:"auto_approve_tool_changes,omitempty"`
	// InstructionsStatus is the review state of the server's upstream
	// instructions (Spec 146 FR-013): none|checking|pending|approved|changed|
	// unusable|absent|blocked|off. Administrators only; omitted otherwise.
	InstructionsStatus string `json:"instructions_status,omitempty"`
	// Generation is the server's committed config generation (Spec 116
	// FR-017): it changes whenever the server's configuration changes.
	Generation int64 `json:"generation,omitempty"`
	// Incarnation changes only when the name is removed and created again
	// (Spec 116 FR-017). Approval endpoints accept it back as
	// expected_incarnation and answer 409 server_replaced on a mismatch.
	Incarnation int64 `json:"incarnation,omitempty"`
	// ListingRevision moves when the server's served tool listing changes (a
	// tool definition, a title or another listing field), also when no count or
	// state does (Spec 137 FR-021). Opaque: a client compares it with the value
	// it loaded the tools under. Absent until the first change after a start.
	ListingRevision int64 `json:"listing_revision,omitempty"`
	// TrustMode mirrors config.ServerConfig.TrustMode (spec 086): the per-server
	// trust tier ("auto"/"scan"/"manual"). Surfaced on the GET path so clients can
	// read back the persisted mode; PATCH/POST accept it via AddServerRequest.
	// Omitted when empty (server predates the field / relies on legacy flags).
	TrustMode             string `json:"trust_mode,omitempty"`
	ToolArgumentErrorMode string `json:"tool_argument_error_mode,omitempty"`
	// InitTimeout mirrors config.ServerConfig.InitTimeout (MCP-3322 / GH #760):
	// the per-server MCP `initialize` handshake deadline override. Serialized as
	// a duration string (e.g. "120s"); nil/omitted means "inherit the global
	// default". Surfaced on the GET path so clients can read back a configured
	// override; PATCH/POST accept it via AddServerRequest.
	InitTimeout *config.Duration `json:"init_timeout,omitempty" swaggertype:"string"`
	// ExposePrompts mirrors config.ServerConfig.ExposePrompts (F9): the per-server
	// prompt-aggregation override. Tri-state *bool — nil/omitted means "inherit
	// default aggregation". Surfaced on GET so a caller that PATCHed the override
	// can read it back; PATCH/POST accept it via AddServerRequest.
	ExposePrompts *bool `json:"expose_prompts,omitempty"`
	// ExposeResources mirrors config.ServerConfig.ExposeResources (Spec 139):
	// the per-server resource-aggregation override. nil/omitted = inherit.
	ExposeResources *bool `json:"expose_resources,omitempty"`
	// ExposeSkills mirrors config.ServerConfig.ExposeSkills: the per-server
	// skills override. Tri-state *bool; nil/omitted means "inherit".
	ExposeSkills *bool `json:"expose_skills,omitempty"`
	// ClientFeatures mirrors config.ServerConfig.ClientFeatures: which of the
	// calling client's elicitation, sampling and roots this server may use.
	// Omitted when none.
	ClientFeatures []string `json:"client_features,omitempty"`
	// ForwardHeaders mirrors config.ServerConfig.ForwardHeaders (Spec 112): the
	// allowlist of inbound MCP client header NAMES forwarded to this server on
	// tools/call. Names only, never values. Omitted when empty.
	ForwardHeaders []string `json:"forward_headers,omitempty"`
	// DependsOn mirrors config.ServerConfig.DependsOn: the services this server
	// waits for. Omitted when none.
	DependsOn    []string             `json:"depends_on,omitempty"`
	SecurityScan *SecurityScanSummary `json:"security_scan,omitempty"` // Latest security scan results summary
	// Spec 044 — structured diagnostic error and stable error code. Both
	// are populated when the server is in a failed state and the error
	// has been classified by internal/diagnostics. Healthy servers omit
	// these fields.
	Diagnostic *Diagnostic `json:"diagnostic,omitempty"`
	ErrorCode  string      `json:"error_code,omitempty"`
	// MCP-901 — registry provenance of an upstream that was added from a
	// registry. SourceRegistryID names the source registry (empty for
	// manually-configured servers); SourceRegistryProvenance is the trust tag
	// recorded at add time ("official/trusted" or "custom/unverified"). Both
	// are projected from config.ServerConfig so the approval/quarantine view
	// can render an "added from <registry> · unverified" origin badge. Optional
	// and omitted when empty — clients that pre-date this treat them as absent.
	SourceRegistryID         string `json:"source_registry_id,omitempty"`
	SourceRegistryProvenance string `json:"source_registry_provenance,omitempty"`
	// Spec 093 (GH #955) — per-server concurrency overrides, scope (c) of
	// FR-020. Each setting is tri-state: nil (omitted) means "inherit
	// server_concurrency_defaults", 0 disables that setting for this server,
	// positive overrides it. Surfaced on the GET path so a caller can read back
	// what it set; PATCH/POST accept them via AddServerRequest. The effective
	// concurrency for a server is additionally bounded by the global aggregate
	// limiter, which is NOT an inheritance source for these fields.
	MaxConcurrentRequests *int             `json:"max_concurrent_requests,omitempty"`
	QueueSize             *int             `json:"queue_size,omitempty"`
	QueueTimeout          *config.Duration `json:"queue_timeout,omitempty" swaggertype:"string"`
}

// Diagnostic is the REST-API representation of a classified server failure.
// It is additive: clients that pre-date spec 044 simply ignore it.
type Diagnostic struct {
	Code        string              `json:"code"`
	Severity    string              `json:"severity"`
	Cause       string              `json:"cause,omitempty"`
	DetectedAt  *time.Time          `json:"detected_at,omitempty"`
	UserMessage string              `json:"user_message,omitempty"`
	FixSteps    []DiagnosticFixStep `json:"fix_steps,omitempty"`
	DocsURL     string              `json:"docs_url,omitempty"`
}

// DiagnosticFixStep mirrors internal/diagnostics.FixStep for the REST API.
type DiagnosticFixStep struct {
	Type        string `json:"type"`
	Label       string `json:"label"`
	Command     string `json:"command,omitempty"`
	URL         string `json:"url,omitempty"`
	FixerKey    string `json:"fixer_key,omitempty"`
	Destructive bool   `json:"destructive,omitempty"`
}

// SecurityScanSummary provides a compact scan status for the server list view.
type SecurityScanSummary struct {
	LastScanAt    *time.Time     `json:"last_scan_at,omitempty"`
	RiskScore     int            `json:"risk_score"` // 0-100
	Status        string         `json:"status"`     // "clean", "warnings", "dangerous", "failed", "not_scanned", "scanning"
	FindingCounts *FindingCounts `json:"finding_counts,omitempty"`
	// Scanner coverage for the primary (baseline) scan pass — informational only.
	// Spec 077 US3 (FR-008/FR-014): Status is derived SOLELY from the
	// deterministic baseline findings; a failed Docker deep scanner no longer
	// downgrades a clean verdict. That failure is surfaced via DeepScan instead.
	ScannersRun    int `json:"scanners_run"`
	ScannersFailed int `json:"scanners_failed"`
	ScannersTotal  int `json:"scanners_total"`
	// DeepScan reports the opt-in "deep scan" layer status (Spec 077 US3),
	// SEPARATELY from the baseline verdict above. Always emitted on a computed
	// summary — when deep scan is off (the default) it reports enabled=false
	// plus any enabled-but-skipped Docker scanners. It never influences Status.
	DeepScan *DeepScanDescriptor `json:"deep_scan,omitempty"`
}

// DeepScanDescriptor reports the informational status of the opt-in "deep scan"
// layer (Docker-based scanners + source extraction) separately from the
// baseline verdict (Spec 077 US3, FR-008). A disabled, unavailable, or failed
// deep scan is a quiet note — it never downgrades an otherwise clean baseline
// and never gates approval.
//
// Invariant: when Enabled is false, Ran and Available are false and
// ScannersFailed is empty; SkippedScanners is only populated in that disabled
// state.
type DeepScanDescriptor struct {
	Enabled        bool                     `json:"enabled"`
	Ran            bool                     `json:"ran"`
	Available      bool                     `json:"available"`
	ScannersFailed []DeepScanScannerFailure `json:"scanners_failed,omitempty"`
	// SkippedScanners lists Docker scanners the user enabled that are skipped
	// because security.deep_scan.enabled is false (informational).
	SkippedScanners []string `json:"skipped_scanners,omitempty"`
}

// DeepScanScannerFailure names a single deep scanner that could not run and why.
// It is informational only and never affects the baseline verdict.
type DeepScanScannerFailure struct {
	ID     string `json:"id"`
	Reason string `json:"reason"`
}

// FindingCounts groups findings by user-facing threat category.
type FindingCounts struct {
	Dangerous int `json:"dangerous"` // Tool poisoning, active prompt injection
	Warning   int `json:"warning"`   // Rug pull, supply chain CVEs with exploits
	Info      int `json:"info"`      // Low-severity CVEs, informational
	Total     int `json:"total"`
}

// QuarantineStats represents tool quarantine metrics for a server.
type QuarantineStats struct {
	PendingCount      int  `json:"pending_count"`                 // Number of newly discovered tools awaiting approval
	ChangedCount      int  `json:"changed_count"`                 // Number of tools whose description/schema changed since approval
	BlockedCount      int  `json:"blocked_count"`                 // Disabled tools in the catalog, or all disabled records when stale
	BlockedCountStale bool `json:"blocked_count_stale,omitempty"` // Catalog unavailable; blocked_count may include removed tools
}

// OAuthConfig represents OAuth configuration for a server
type OAuthConfig struct {
	ClientID string `json:"client_id"`
	// ClientSecret is the configured secret as the read door renders it:
	// masked (or a ${keyring:…} reference) unless the caller may reveal
	// secrets. Echoing the masked value back on PATCH keeps the stored one.
	ClientSecret         string            `json:"client_secret,omitempty"`
	RedirectURI          string            `json:"redirect_uri,omitempty"`
	CallbackBaseURL      string            `json:"callback_base_url,omitempty"`
	Scopes               []string          `json:"scopes,omitempty"`
	ExtraParams          map[string]string `json:"extra_params,omitempty"`
	RedirectPort         int               `json:"redirect_port,omitempty"`
	PKCEEnabled          bool              `json:"pkce_enabled,omitempty"`
	RefreshReplayEnabled *bool             `json:"refresh_replay_enabled,omitempty"`
	SkipIssuerValidation *bool             `json:"skip_issuer_validation,omitempty"`
	// Spec 113-b operator overrides of OAuth discovery (https-or-loopback URLs,
	// never credentials). Empty means "use discovery".
	AuthorizationEndpoint string     `json:"authorization_endpoint,omitempty"`
	TokenEndpoint         string     `json:"token_endpoint,omitempty"`
	RegistrationEndpoint  string     `json:"registration_endpoint,omitempty"`
	AuthServerMetadataURL string     `json:"auth_server_metadata_url,omitempty"`
	TokenExpiresAt        *time.Time `json:"token_expires_at,omitempty"` // When the OAuth token expires
	TokenValid            bool       `json:"token_valid,omitempty"`      // Whether token is currently valid
	// Autodiscovery is true when the server has no oauth block in its config
	// and this object only reports OAuth detected at runtime; false means
	// the block is configured (possibly empty, which still forces OAuth).
	Autodiscovery bool `json:"autodiscovery,omitempty"`

	// The fields below are read-only state the runtime reports next to the
	// configured block. A write ignores them.

	// Discovery is the authorization server the last connection or sign-in
	// of this process found; absent until one ran.
	Discovery *OAuthDiscovery `json:"discovery,omitempty"`
	// RegisteredClientID and RegisteredRedirectURI are the client a dynamic
	// client registration stored; the registration's secret is never shown.
	RegisteredClientID    string `json:"registered_client_id,omitempty"`
	RegisteredRedirectURI string `json:"registered_redirect_uri,omitempty"`
	// HasRefreshToken reports whether the stored sign-in can be refreshed.
	HasRefreshToken bool `json:"has_refresh_token,omitempty"`
}

// OAuthDiscovery is the authorization server metadata OAuth discovery found
// for a server (RFC 8414), and the URL it was read from.
type OAuthDiscovery struct {
	MetadataURL           string `json:"metadata_url,omitempty"`
	Issuer                string `json:"issuer,omitempty"`
	AuthorizationEndpoint string `json:"authorization_endpoint,omitempty"`
	TokenEndpoint         string `json:"token_endpoint,omitempty"`
	RegistrationEndpoint  string `json:"registration_endpoint,omitempty"`
}

// IsolationConfig represents Docker isolation configuration as it is
// exposed over the REST API. Mirrors the per-server overrides in
// config.IsolationConfig so the web UI and native tray can both edit
// these fields without reaching into config-file internals.
type IsolationConfig struct {
	// Enabled is the EFFECTIVE isolation state for this server: whether its
	// process is actually CONFINED, after the global setting, the per-server
	// override, the structural gates and the host's capabilities. It is NOT the
	// raw per-server override — read EnabledOverride for that (GH #1142).
	//
	// READ-ONLY. The write surfaces reject an `enabled` key precisely because
	// it is derived: echoing it back would convert "inherits the global
	// setting" into a permanent explicit override. Write EnabledOverride.
	//
	// It stays a non-pointer bool that is always present on the wire: the macOS
	// tray decodes it as a non-optional Swift Bool, so omitting or nulling the
	// key would fail Codable for the whole server payload. Older clients that
	// read this field now simply get a true answer.
	Enabled bool `json:"enabled"`
	// EnabledOverride is the RAW per-server `isolation.enabled` override, as
	// persisted. Absent means "inherit the global setting" — which is a
	// distinct state from an explicit false, and the distinction the reporting
	// bug used to destroy.
	EnabledOverride *bool `json:"enabled_override,omitempty"`
	// ModeOverride is the RAW per-server `isolation.mode` override
	// ("docker" | "sandbox" | "mxc" | "none"). Absent means "inherit".
	ModeOverride string   `json:"mode_override,omitempty"`
	Image        string   `json:"image,omitempty"`
	NetworkMode  string   `json:"network_mode,omitempty"`
	ExtraArgs    []string `json:"extra_args,omitempty"`
	MemoryLimit  string   `json:"memory_limit,omitempty"`
	CPULimit     string   `json:"cpu_limit,omitempty"`
	WorkingDir   string   `json:"working_dir,omitempty"`
	Timeout      string   `json:"timeout,omitempty"`
}

// IsolationEffective reports the resolved isolation state of a server together
// with the rule that produced it, so a UI can say WHY a server is (or is not)
// isolated instead of rendering a bare toggle whose meaning is ambiguous.
//
// Read-only output; clients must not echo it back on PATCH requests.
type IsolationEffective struct {
	// Mode is the effective isolation mode: "docker" | "sandbox" | "mxc" | "none" —
	// exactly what the spawn path branches on.
	Mode string `json:"mode"`
	// Isolated reports whether the process is actually CONFINED. It is NOT
	// simply Mode != "none": "sandbox" on a host that cannot enforce Landlock
	// (any non-Linux OS, or a kernel without the LSM) runs the server
	// unconfined, and Source then says "sandbox-unavailable" (GH #1142). For
	// "mxc" it is true only while the server runs in MXC, and Source says
	// "mxc-not-running" otherwise.
	Isolated bool `json:"isolated"`
	// GlobalMode is what "inherit" resolves to right now.
	GlobalMode string `json:"global_mode,omitempty"`
	// Inherited is true when the server sets neither `isolation.enabled` nor
	// `isolation.mode`, so its state tracks the global setting.
	Inherited bool `json:"inherited"`
	// Source names the deciding rule: "global", "server-mode",
	// "server-opt-out", "server-opt-in-ignored", "not-stdio",
	// "already-docker", "sandbox-unavailable", "mxc-not-running" or
	// "unsupported-mode".
	// Treat an unrecognized value as "global".
	Source string `json:"source,omitempty"`
}

// IsolationDefaults reports the resolved baseline Docker isolation
// settings for a server's detected runtime. UI clients (web UI, macOS
// tray) use this to render meaningful placeholders for the override
// fields — e.g. when a Python/uvx server has no Image override, the
// placeholder shows the actual image (`ghcr.io/astral-sh/uv:python3.13-...`)
// that will be used. This makes the "empty = inherit" semantic
// discoverable instead of mysterious.
//
// All fields are read-only outputs; clients must not echo them back on
// PATCH requests. They are computed from the global DockerIsolationConfig
// + the server's command (via runtime detection) on every server-list
// response.
type IsolationDefaults struct {
	RuntimeType string   `json:"runtime_type,omitempty"`
	Image       string   `json:"image,omitempty"`
	NetworkMode string   `json:"network_mode,omitempty"`
	ExtraArgs   []string `json:"extra_args,omitempty"`
	WorkingDir  string   `json:"working_dir,omitempty"`
}

// ToolAnnotation represents MCP tool behavior hints
type ToolAnnotation struct {
	Title           string `json:"title,omitempty"`
	ReadOnlyHint    *bool  `json:"readOnlyHint,omitempty"`
	DestructiveHint *bool  `json:"destructiveHint,omitempty"`
	IdempotentHint  *bool  `json:"idempotentHint,omitempty"`
	OpenWorldHint   *bool  `json:"openWorldHint,omitempty"`
}

// MCPSession represents a client session with MCPProxy
type MCPSession struct {
	ID            string     `json:"id"`
	ClientName    string     `json:"client_name,omitempty"`
	ClientVersion string     `json:"client_version,omitempty"`
	Status        string     `json:"status"`
	StartTime     time.Time  `json:"start_time"`
	EndTime       *time.Time `json:"end_time,omitempty"`
	LastActivity  time.Time  `json:"last_activity"`
	ToolCallCount int        `json:"tool_call_count"`
	TotalTokens   int        `json:"total_tokens"`
	// MCP Client Capabilities
	HasRoots     bool     `json:"has_roots,omitempty"`
	HasSampling  bool     `json:"has_sampling,omitempty"`
	Experimental []string `json:"experimental,omitempty"`

	// Workspace / work session (Spec 082). WorkspaceName is the project's
	// basename — the full local path is never exposed. WorkSessionID groups the
	// reconnects that make up one stretch of user work.
	WorkspaceName string `json:"workspace_name,omitempty"`
	WorkSessionID string `json:"work_session_id,omitempty"`

	// Scope attribution (Spec 108 FR-033). ClientID and TokenName are the
	// credential the session initialized with; Profile and ProfileSource are
	// the session's latest effective resolution. Empty on legacy sessions.
	ClientID      string `json:"client_id,omitempty"`
	TokenName     string `json:"token_name,omitempty"`
	Profile       string `json:"profile,omitempty"`
	ProfileSource string `json:"profile_source,omitempty"`

	// From is the latest address the session's requests came from (Spec 145
	// FR-050): kind local, proxy, network or forwarded. A forwarded address is
	// what the named header reported, not a verified fact. Absent when none
	// was recorded.
	From *clientaddr.Info `json:"from,omitempty"`

	// AutoRouting is the tool surface this live session was bound to under
	// routing_mode "auto" (Spec 104). Absent for every other session and once
	// the session ended.
	AutoRouting *SessionRouting `json:"auto_routing,omitempty"`
}

// SessionRouting is one session's Spec 104 binding. Reason and Revision are
// empty when nothing was measured for it (a remote session).
type SessionRouting struct {
	Rung     string `json:"rung"`
	Reason   string `json:"reason,omitempty"`
	Revision string `json:"revision,omitempty"`
}

// Tool represents an MCP tool with its metadata
type Tool struct {
	Name        string                 `json:"name"`
	ServerName  string                 `json:"server_name"`
	Description string                 `json:"description"`
	Schema      map[string]interface{} `json:"schema,omitempty" swaggertype:"object"`
	Usage       int                    `json:"usage"`
	LastUsed    *time.Time             `json:"last_used,omitempty"`
	Annotations *ToolAnnotation        `json:"annotations,omitempty"`
	// Tier is computed by AnnotationTier (Spec 109 FR-028/X11) from
	// Annotations — read|write|destructive|unannotated. Set by every producer
	// of a Tool (enrichServerTools, the global tools handler); never left for
	// a consuming surface to compute.
	Tier           Tier   `json:"tier,omitempty"`
	ApprovalStatus string `json:"approval_status,omitempty"`
	// ProfileTier and Access are present only in a view-as listing (a tools
	// listing with ?client= or ?profile=, Spec 108 FR-032). ProfileTier is the
	// tool's tier under the viewed subject's profile (Tier above stays the
	// intrinsic tier); Access is the subject's verdict for the tool. Absent
	// otherwise, so an ordinary listing is byte-identical to before.
	ProfileTier Tier        `json:"profile_tier,omitempty"`
	Access      *ToolAccess `json:"access,omitempty"`
	// Disabled mirrors ToolApprovalRecord.Disabled so per-tool enable state is
	// available without a second round-trip to the approvals endpoint. Absent
	// in the JSON when false (default) to keep responses compact.
	Disabled bool `json:"disabled,omitempty"`
	// ConfigDenied is true when the tool is denied by the server's static
	// enabled_tools / disabled_tools config. The user cannot override this toggle.
	ConfigDenied bool `json:"config_denied,omitempty"`
	// HeldReason, HeldVerdict and HeldSignals mirror the same-named fields on
	// storage.ToolApprovalRecord: the offline-scan evidence that made
	// trust_mode: scan hold this tool for review (spec 086 FR-018). HeldSignals
	// names the matched deterministic check ids, e.g.
	// "tpa.TPA-2026-0001.hidden_instruction", so a reviewer can see WHY the tool
	// is held. All three are omitted for tools that are not held by the scan gate
	// (including every record written before the field existed).
	HeldReason  string   `json:"held_reason,omitempty"`
	HeldVerdict string   `json:"held_verdict,omitempty"`
	HeldSignals []string `json:"held_signals,omitempty"`
	// ServerIncarnation is the committed incarnation of the server this row
	// was read for (Spec 116 FR-017), captured before the tools were fetched.
	// A client echoes it as expected_incarnation on a per-tool decision, so a
	// stale row is refused (409 server_replaced) after a same-name re-add.
	// Omitted when the server has no committed incarnation.
	ServerIncarnation int64 `json:"server_incarnation,omitempty"`
	// Hash is the tool's current stored hash rendered in the preflight pin
	// format "sha256/v{N}:{hex}" (Spec 098 FR-011), where N is the approval
	// record's HashSchemaVersion. It is the authoring surface for
	// `POST /api/v1/preflight` pins and `mcpproxy tools preflight --pin`:
	// copy the value straight into a pin.
	//
	// Disclosure is OPERATOR TIER ONLY — same rule as the preflight per-tool
	// result. The field is omitted for agent-token callers and for tools with
	// no stored hash (no approval record yet, or a record written before
	// hashes existed).
	Hash string `json:"hash,omitempty"`

	// Listing fields (Spec 137 FR-020). Every caller gets icons,
	// defer_loading, task_support, title and title_pending; the others are
	// filled for a positively authenticated ADMINISTRATOR only.
	// All are omitted when the upstream does not set them, so a tool without
	// extras is byte-identical to before.

	// Icons are the validated icons (https or image data: URIs, never fetched
	// by mcpproxy); IconsDropped records why others were dropped (src never
	// kept).
	Icons        []ToolIcon        `json:"icons,omitempty"`
	IconsDropped *ToolIconsDropped `json:"icons_dropped,omitempty"`
	// DeferLoading is the upstream's defer_loading hint.
	DeferLoading bool `json:"defer_loading,omitempty"`
	// TaskSupport is execution.taskSupport: forbidden, optional, required or
	// unknown (any other value). Shown, never forwarded (#2043).
	TaskSupport string `json:"task_support,omitempty"`
	// Meta is the upstream _meta object minus progressToken (at most 16 KiB);
	// MetaDropped is too_large or server_budget when it was not stored.
	Meta        json.RawMessage `json:"meta,omitempty" swaggertype:"object"`
	MetaDropped string          `json:"meta_dropped,omitempty"`
	// Title is the emitted top-level title (Spec 137): approved and servable.
	Title string `json:"title,omitempty"`
	// TitlePending is true when either title waits for review. Every caller
	// gets it; the text itself is administrator-only (FR-013a).
	TitlePending bool `json:"title_pending,omitempty"`
	// ApprovedTitle / ApprovedAnnotationsTitle are the last approved values.
	ApprovedTitle            string `json:"approved_title,omitempty"`
	ApprovedAnnotationsTitle string `json:"approved_annotations_title,omitempty"`
	// PendingTitle / PendingAnnotationsTitle are the captured, valid titles
	// that no review has approved yet. Upstream-controlled text: never shown
	// to agents.
	PendingTitle            string `json:"pending_title,omitempty"`
	PendingAnnotationsTitle string `json:"pending_annotations_title,omitempty"`
	// TitleInvalid / AnnotationsTitleInvalid report a live title that failed
	// validation (too long, control or bidi character): the reason and an
	// escaped preview of at most 64 characters, never the raw value.
	TitleInvalid            *ToolTitleInvalid `json:"title_invalid,omitempty"`
	AnnotationsTitleInvalid *ToolTitleInvalid `json:"annotations_title_invalid,omitempty"`
}

// ToolIcon is one validated tool icon (Spec 137 FR-003).
type ToolIcon struct {
	Src      string   `json:"src"`
	MIMEType string   `json:"mime_type,omitempty"`
	Sizes    []string `json:"sizes,omitempty"`
	Theme    string   `json:"theme,omitempty"`
}

// ToolIconsDropped is the bounded icon drop diagnostic: the first drops (at
// most 8) and the exact total.
type ToolIconsDropped struct {
	Count int            `json:"count"`
	Items []ToolIconDrop `json:"items,omitempty"`
}

// ToolIconDrop is one dropped icon: its upstream index and the reason
// (scheme, too_long, bad_data_uri, mime, mime_mismatch, sizes, theme, count,
// tool_budget, server_budget).
type ToolIconDrop struct {
	Index  int    `json:"index"`
	Reason string `json:"reason"`
}

// ToolTitleInvalid is why a live title was refused (too_long, control_char,
// bidi_control) and a preview with control characters escaped as \u{XXXX}.
type ToolTitleInvalid struct {
	Reason  string `json:"reason"`
	Preview string `json:"preview"`
}

// DisabledToolStatus is the single machine-branchable reason a tool exists but
// is not callable (Spec 049). Exactly one value per locked tool. The
// classifier (classifyServerToolStatus) assigns the index-discoverable reasons
// by fixed first-match precedence (server-off → config → user → pending →
// unknown). DisabledStatusServerQuarantined is assigned separately by the
// quarantined-tool discovery pass (quarantined tools are never in the index),
// not by the classifier.
type DisabledToolStatus = string

const (
	DisabledStatusServerDisabled    DisabledToolStatus = "server_disabled"
	DisabledStatusServerQuarantined DisabledToolStatus = "server_quarantined"
	DisabledStatusByConfig          DisabledToolStatus = "disabled_by_config"
	DisabledStatusByUser            DisabledToolStatus = "disabled_by_user"
	DisabledStatusPendingApproval   DisabledToolStatus = "pending_approval"
	DisabledStatusUnknown           DisabledToolStatus = "disabled_unknown"
)

// LockedToolEntry is the lean discovery shape for a non-callable tool returned
// by retrieve_tools when include_disabled=true (Spec 049). No input schema —
// the agent only needs enough to tell the user the capability exists and why.
type LockedToolEntry struct {
	Name        string             `json:"name"`
	Server      string             `json:"server"`
	Description string             `json:"description"`
	Status      DisabledToolStatus `json:"status"`
}

// ServerToolCounts is a compact per-server rollup of tool callability,
// attached to an upstream_servers entry only when a non-callable count > 0
// (Spec 049). Zero-valued reasons are omitted to keep the payload minimal.
type ServerToolCounts struct {
	Callable         int `json:"callable"`
	DisabledByConfig int `json:"disabled_by_config,omitempty"`
	DisabledByUser   int `json:"disabled_by_user,omitempty"`
	PendingApproval  int `json:"pending_approval,omitempty"`
	ServerDisabled   int `json:"server_disabled,omitempty"`
	DisabledUnknown  int `json:"disabled_unknown,omitempty"`
}

// SearchResult represents a search result for tools
type SearchResult struct {
	Tool    Tool    `json:"tool"`
	Score   float64 `json:"score"`
	Snippet string  `json:"snippet,omitempty"`
	Matches int     `json:"matches"`
}

// ServerStats represents aggregated statistics about servers
type ServerStats struct {
	TotalServers       int                 `json:"total_servers"`
	ConnectedServers   int                 `json:"connected_servers"`
	QuarantinedServers int                 `json:"quarantined_servers"`
	TotalTools         int                 `json:"total_tools"`
	DockerContainers   int                 `json:"docker_containers"`
	TokenMetrics       *ServerTokenMetrics `json:"token_metrics,omitempty"`
}

// ServerTokenMetrics represents token usage and savings metrics
type ServerTokenMetrics struct {
	TotalServerToolListSize int            `json:"total_server_tool_list_size"` // All upstream tools combined (tokens)
	AverageQueryResultSize  int            `json:"average_query_result_size"`   // Typical retrieve_tools output (tokens)
	SavedTokens             int            `json:"saved_tokens"`                // Difference
	SavedTokensPercentage   float64        `json:"saved_tokens_percentage"`     // Percentage saved
	PerServerToolListSizes  map[string]int `json:"per_server_tool_list_sizes"`  // Token size per server
	// Estimated (Spec 109-k FR-070-ish, url-filter-contract.md / audit F-Token):
	// true while AverageQueryResultSize is a synthetic simulation (a sample of
	// the first `tools_limit` tools' schemas — no real retrieve_tools call has
	// completed yet in this runtime's usage aggregate); false once at least one
	// real retrieve_tools call has, at which point AverageQueryResultSize is
	// derived from the real observed average response size instead. The Web
	// UI and macOS render an "estimate" label while this is true.
	Estimated bool `json:"estimated"`
}

// UsageAggregateResponse is the GET /api/v1/activity/usage payload (Spec 069 A3).
// It is served from the actor-owned in-memory usage aggregate snapshot (never a
// per-request full-log scan, SC-005).
//
// Windowing semantics (informed by the A2 aggregate shape, data-model.md §2):
//   - The per-tool rollup (Tools) carries lifetime-cumulative metrics. `window`
//     scopes the tool LIST to tools last used within the span (by LastUsed); the
//     counts/bytes/latency themselves are lifetime totals over the aggregate's
//     retention horizon. basis=window counts the window instead, from a bounded
//     scan of the activity records (see WindowStats).
//   - The Timeline buckets are global (not per-tool); `window` trims them to the
//     requested span. Timeline is therefore not filtered by tool/server/status.
//   - tool/server/status act as membership filters on the per-tool rollup.
type UsageAggregateResponse struct {
	Window                string    `json:"window"`
	GeneratedAt           time.Time `json:"generated_at"`
	FreshnessMs           int64     `json:"freshness_ms"` // age of the underlying snapshot in ms
	TokenSource           string    `json:"token_source"` // "bytes" (size-based proxy, FR-006)
	TokensSaved           int       `json:"tokens_saved"` // echoed from ServerTokenMetrics (FR-007)
	TokensSavedPercentage float64   `json:"tokens_saved_percentage"`
	// TokensSavedEstimated echoes ServerTokenMetrics.Estimated (Spec 109-k):
	// true while TokensSaved is a synthetic simulation rather than derived
	// from a real retrieve_tools call. Dropped (false, the zero value) for a
	// scoped caller along with TokensSaved itself, above.
	TokensSavedEstimated bool              `json:"tokens_saved_estimated"`
	Tools                []UsageToolStat   `json:"tools"`
	Other                *UsageOtherBucket `json:"other,omitempty"` // present only when the list was truncated to top-N
	Timeline             []UsageTimeBucket `json:"timeline"`
	// TotalCalls and TotalErrors are the headline counts for the window: the sum
	// of the timeline this same response carries, so the tiles and the histogram
	// under them cannot disagree. They are NOT the sum of Tools — that list is
	// lifetime-cumulative, upstream-only and truncated to top-N, and summing it
	// client-side is what made the Usage tab print a third number for the same
	// 24 hours (audit finding F1, #1046). The population is
	// storage.CountsAsCall, shared with ActivitySummaryResponse.CallCount.
	//
	// Two bounds on how exactly this matches the Activity Log's own count.
	// Both are bounded and disclosed, unlike the population mismatch they
	// replace, which was unbounded and silent:
	//
	//   - Window granularity is the timeline's: whole hour buckets, so the span
	//     is the requested window rounded up to a bucket edge.
	//   - This response is served from a snapshot behind a short read cache
	//     (observability.usage_cache_ttl, 5s by default) so the endpoint never
	//     scans the activity log per request, while the summary endpoint counts
	//     live. Calls that land inside that window appear on the Activity Log
	//     first. FreshnessMs and GeneratedAt say how old the figures are, and
	//     the Usage tab prints it ("Updated 3s ago").
	TotalCalls  int64 `json:"total_calls"`
	TotalErrors int64 `json:"total_errors"`

	// Basis is "window" when the request asked for basis=window (#2435): every
	// figure then counts only the records of the window. Absent otherwise.
	Basis string `json:"basis,omitempty"`
	// WindowStats is present with basis=window only.
	WindowStats *UsageWindowStats `json:"window_stats,omitempty"`
}

// Values of UsageWindowStats.Coverage and CoverageReasons.
const (
	UsageCoverageComplete = "complete"
	UsageCoveragePartial  = "partial"
	UsageCoverageUnknown  = "unknown"

	UsageCoverageScanLimit = "scan_limit" // more matching records than one request reads
	UsageCoverageTimeLimit = "time_limit" // the read took too long
	UsageCoverageRetention = "retention"  // retention may have removed records of the window
)

// UsageWindowStats says what a basis=window response counted and how much of
// the window it covers. The counts of a partial
// response are a lower bound, never proof of no traffic.
type UsageWindowStats struct {
	WindowStart *time.Time `json:"window_start,omitempty"` // absent for window=all
	WindowEnd   time.Time  `json:"window_end"`
	Coverage    string     `json:"coverage"` // complete | partial | unknown
	// CoverageReasons is set when coverage is partial: scan_limit, time_limit, retention.
	CoverageReasons []string `json:"coverage_reasons,omitempty"`
	// CoveredFrom is the oldest record counted when a scan or time limit cut
	// the read: the figures are for this time to window_end.
	CoveredFrom    *time.Time `json:"covered_from,omitempty"`
	RecordsMatched int64      `json:"records_matched"` // call records read for this response
	// ToolCalls is the sum of calls over every tool, the ones folded into
	// `other` included. total_calls also counts MCPProxy's own tools and
	// refused attempts for an administrator.
	ToolCalls      int64         `json:"tool_calls"`
	LatencySamples int64         `json:"latency_samples"` // executed calls with a measured run time
	Outcomes       UsageOutcomes `json:"outcomes"`
}

// UsageOutcomes splits tool call attempts by how they ended. Each attempt is in
// one field, so the fields add up to calls + blocked + rejected of the row.
type UsageOutcomes struct {
	Success       int64 `json:"success"`
	UpstreamError int64 `json:"upstream_error"`
	ProxyError    int64 `json:"proxy_error"`
	ClientError   int64 `json:"client_error"` // the caller's fault, such as invalid arguments
	Cancelled     int64 `json:"cancelled"`
	Unclassified  int64 `json:"unclassified"` // failed, stored without a fault domain
	Blocked       int64 `json:"blocked"`      // refused by a policy
	Rejected      int64 `json:"rejected"`     // shed by a concurrency limit
}

// UsageToolStat is the per-(server,tool) rollup row in UsageAggregateResponse.
type UsageToolStat struct {
	Server         string  `json:"server"`
	Tool           string  `json:"tool"`
	Calls          int64   `json:"calls"`
	Errors         int64   `json:"errors"`
	ErrorRate      float64 `json:"error_rate"`
	Blocked        int64   `json:"blocked"`
	Rejected       int64   `json:"rejected"` // spec 093: shed by a concurrency limit; never executed, so excluded from calls/latency
	TotalRespBytes int64   `json:"total_resp_bytes"`
	AvgRespBytes   *int64  `json:"avg_resp_bytes"` // null when sized_calls == 0 (only legacy 0-byte calls)
	TotalReqBytes  int64   `json:"total_req_bytes"`
	AvgReqBytes    *int64  `json:"avg_req_bytes"` // null when no sized request calls
	SizedCalls     int64   `json:"sized_calls"`   // calls with known response size (basis for avg_resp_bytes)
	// P50Ms and P95Ms are read off a fixed latency histogram, so they are BUCKET
	// BOUNDS, not measured durations: the true percentile is at or below the
	// value, and a client must render it as a bound ("≤ 5 ms"). P50Exceeds /
	// P95Exceeds flip that reading for the unbounded overflow bucket, where the
	// value is the last bound and the truth is above it ("> 10 s").
	P50Ms      int64     `json:"p50_ms"`
	P50Exceeds bool      `json:"p50_exceeds"`
	P95Ms      int64     `json:"p95_ms"`
	P95Exceeds bool      `json:"p95_exceeds"`
	LastUsed   time.Time `json:"last_used"`
	// LatencySamples and Outcomes are present with basis=window only. There the
	// percentiles are taken over LatencySamples measured calls; with 0 samples
	// p50_ms and p95_ms mean "not measured".
	LatencySamples *int64         `json:"latency_samples,omitempty"`
	Outcomes       *UsageOutcomes `json:"outcomes,omitempty"`
}

// UsageOtherBucket folds the tail of the per-tool list beyond top-N (FR: charts
// stay readable on high-cardinality logs).
type UsageOtherBucket struct {
	ToolsFolded    int   `json:"tools_folded"`
	Calls          int64 `json:"calls"`
	TotalRespBytes int64 `json:"total_resp_bytes"`
}

// UsageTimeBucket is one timeline bar (executed calls only; blocked attempts and
// non-tool records are excluded by the aggregate).
type UsageTimeBucket struct {
	Start          time.Time `json:"start"`
	Calls          int64     `json:"calls"`
	Errors         int64     `json:"errors"`
	TotalRespBytes int64     `json:"total_resp_bytes"`
}

// LogEntry represents a single log entry
type LogEntry struct {
	Timestamp time.Time              `json:"timestamp"`
	Level     string                 `json:"level"`
	Message   string                 `json:"message"`
	Server    string                 `json:"server,omitempty"`
	Fields    map[string]interface{} `json:"fields,omitempty" swaggertype:"object"`
}

// SystemStatus represents the overall system status
type SystemStatus struct {
	Phase      string        `json:"phase"`
	Message    string        `json:"message"`
	Uptime     time.Duration `json:"uptime"`
	StartedAt  time.Time     `json:"started_at"`
	ConfigPath string        `json:"config_path"`
	LogDir     string        `json:"log_dir"`
	Runtime    RuntimeStatus `json:"runtime"`
	Servers    ServerStats   `json:"servers"`
}

// RuntimeStatus represents runtime-specific status information
type RuntimeStatus struct {
	Version        string    `json:"version"`
	GoVersion      string    `json:"go_version"`
	BuildTime      string    `json:"build_time,omitempty"`
	IndexStatus    string    `json:"index_status"`
	StorageStatus  string    `json:"storage_status"`
	LastConfigLoad time.Time `json:"last_config_load"`
}

// ToolCallRequest represents a request to call a tool
type ToolCallRequest struct {
	ToolName string                 `json:"tool_name"`
	Args     map[string]interface{} `json:"args" swaggertype:"object"`
}

// ToolCallResponse represents the response from a tool call
type ToolCallResponse struct {
	ToolName   string      `json:"tool_name"`
	ServerName string      `json:"server_name"`
	Result     interface{} `json:"result" swaggertype:"object"`
	Error      string      `json:"error,omitempty"`
	Duration   string      `json:"duration"`
	Timestamp  time.Time   `json:"timestamp"`
}

// Event represents a system event for SSE streaming
type Event struct {
	Type      string                 `json:"type"`
	Data      interface{}            `json:"data" swaggertype:"object"`
	Server    string                 `json:"server,omitempty"`
	Timestamp time.Time              `json:"timestamp"`
	Metadata  map[string]interface{} `json:"metadata,omitempty" swaggertype:"object"`
}

// API Request/Response DTOs

// GetServersResponse is the response for GET /api/v1/servers
type GetServersResponse struct {
	Servers []Server    `json:"servers"`
	Stats   ServerStats `json:"stats"`
}

// GetServerToolsResponse is the response for GET /api/v1/servers/{id}/tools
type GetServerToolsResponse struct {
	ServerName string `json:"server_name"`
	Tools      []Tool `json:"tools"`
	Count      int    `json:"count"`
	// Incarnation is the committed incarnation of the server the tools were
	// read for (Spec 116 FR-017), captured before they were fetched; omitted
	// when unknown.
	Incarnation int64 `json:"incarnation,omitempty"`
}

// GlobalToolsStats is the aggregate rollup shown on the global tools page
// (spec 050). Disabled counts a tool that is user-disabled OR config-denied;
// Enabled = Total - Disabled; PendingApproval counts pending/changed approval.
type GlobalToolsStats struct {
	Total           int `json:"total"`
	Enabled         int `json:"enabled"`
	Disabled        int `json:"disabled"`
	PendingApproval int `json:"pending_approval"`
}

// GlobalToolsResponse is the response for GET /api/v1/tools — every tool from
// every configured server (including disabled servers and disabled/
// config-denied tools), enriched with approval state and usage. Partial is set
// when one or more servers could not be read; the list still contains every
// tool that could be gathered.
type GlobalToolsResponse struct {
	Tools         []Tool           `json:"tools"`
	Stats         GlobalToolsStats `json:"stats"`
	Partial       bool             `json:"partial,omitempty"`
	FailedServers []string         `json:"failed_servers,omitempty"`
	// Counts is present only for a NON-administrator profile view-as (Spec 108
	// FR-032): the response then lists only the visible rows, and this is the
	// only trace of the rest, with no per-server, per-tier or per-reason
	// breakdown.
	Counts *ViewAsCounts `json:"counts,omitempty"`
}

// ToolAccess is a view-as verdict for one tool (Spec 108 FR-032). Reason is
// empty when the tool is callable; otherwise it is one of profile.AccessReasons
// (server_not_in_profile, denied_by_rule, unannotated_hidden, above_tier_cap,
// credential, profile, server_in_scope, token_permission, global_gate,
// server_state, tool_approval). Visible means the subject's discovery would
// list the tool; Callable means a real call would succeed.
type ToolAccess struct {
	Visible  bool   `json:"visible"`
	Callable bool   `json:"callable"`
	Reason   string `json:"reason,omitempty"`
}

// ViewAsCounts is the row accounting of a non-administrator profile view-as.
type ViewAsCounts struct {
	Visible int `json:"visible"`
	Hidden  int `json:"hidden"`
}

// SearchToolsResponse is the response for GET /api/v1/index/search
type SearchToolsResponse struct {
	Query   string         `json:"query"`
	Results []SearchResult `json:"results"`
	Total   int            `json:"total"`
	Took    string         `json:"took"`
}

// GetServerLogsResponse is the response for GET /api/v1/servers/{id}/logs
type GetServerLogsResponse struct {
	ServerName string     `json:"server_name"`
	Logs       []LogEntry `json:"logs"`
	Count      int        `json:"count"`
}

// ServerActionResponse is the response for server enable/disable/restart actions
type ServerActionResponse struct {
	Server  string `json:"server"`
	Action  string `json:"action"`
	Success bool   `json:"success"`
	Async   bool   `json:"async,omitempty"`
	// Revocation is set on a logout only (issue #2281): what the upstream's
	// authorization server said about revoking the token the logout cleared.
	// The local logout succeeded whatever it says.
	Revocation *TokenRevocation `json:"revocation,omitempty"`
}

// Token revocation outcomes of an OAuth logout (RFC 7009, issue #2281).
const (
	// TokenRevocationRevoked: the authorization server answered 200 to every
	// revocation request the logout sent.
	TokenRevocationRevoked = "revoked"
	// TokenRevocationFailed: a request was refused, timed out or could not
	// be sent; Detail says which. The token may still be valid upstream.
	TokenRevocationFailed = "failed"
	// TokenRevocationUnsupported: the authorization server's metadata lists
	// no revocation_endpoint.
	TokenRevocationUnsupported = "unsupported"
	// TokenRevocationSkipped: there was nothing the logout could revoke (no
	// stored token, or a stored token that could not be read).
	TokenRevocationSkipped = "skipped"
)

// TokenRevocation reports the upstream revocation of an OAuth logout. Detail
// is a short machine-readable reason (for example "timeout",
// "http_status_400", "no_revocation_endpoint", "token_unreadable"); it never
// carries a token, a secret or the provider's response body.
type TokenRevocation struct {
	Status string `json:"status" enums:"revoked,failed,unsupported,skipped"`
	Detail string `json:"detail,omitempty"`
	// Endpoint is the host of the revocation endpoint the logout used.
	Endpoint string `json:"endpoint,omitempty"`
}

// QuarantinedServersResponse is the response for quarantined servers
type QuarantinedServersResponse struct {
	Servers []Server `json:"servers"`
	Count   int      `json:"count"`
}

// Secret management DTOs

// Ref represents a reference to a secret value
type Ref struct {
	Type     string `json:"type"`     // "env", "keyring", etc.
	Name     string `json:"name"`     // The secret name/key
	Original string `json:"original"` // Original reference string like "${env:API_KEY}"
}

// MigrationCandidate represents a potential secret that could be migrated to secure storage
type MigrationCandidate struct {
	Field      string  `json:"field"`      // Field path in configuration
	Value      string  `json:"value"`      // Masked value for display
	Suggested  string  `json:"suggested"`  // Suggested secret reference
	Confidence float64 `json:"confidence"` // Confidence score (0.0 to 1.0)
}

// MigrationAnalysis represents the result of analyzing configuration for potential secrets
type MigrationAnalysis struct {
	Candidates []MigrationCandidate `json:"candidates"`
	TotalFound int                  `json:"total_found"`
}

// GetRefsResponse is the response for GET /api/v1/secrets/refs
type GetRefsResponse struct {
	Refs []Ref `json:"refs"`
}

// GetMigrationAnalysisResponse is the response for POST /api/v1/secrets/migrate
type GetMigrationAnalysisResponse struct {
	Analysis MigrationAnalysis `json:"analysis"`
}

// Diagnostics types

// DiagnosticIssue represents a single diagnostic issue
type DiagnosticIssue struct {
	Type      string                 `json:"type"`                                    // error, warning, info
	Category  string                 `json:"category"`                                // oauth, connection, secrets, config
	Server    string                 `json:"server,omitempty"`                        // Associated server (if any)
	Title     string                 `json:"title"`                                   // Short title
	Message   string                 `json:"message"`                                 // Detailed message
	Timestamp time.Time              `json:"timestamp"`                               // When detected
	Severity  string                 `json:"severity"`                                // critical, high, medium, low
	Metadata  map[string]interface{} `json:"metadata,omitempty" swaggertype:"object"` // Additional context
}

// MissingSecret represents an unresolved secret reference
type MissingSecret struct {
	Name      string `json:"name"`      // Variable/secret name
	Reference string `json:"reference"` // Original reference (e.g., "${env:API_KEY}")
	Server    string `json:"server"`    // Which server needs it
	Type      string `json:"type"`      // env, keyring, etc.
}

// DiagnosticsResponse represents the aggregated diagnostics
type DiagnosticsResponse struct {
	UpstreamErrors  []DiagnosticIssue `json:"upstream_errors"`
	OAuthRequired   []string          `json:"oauth_required"` // Server names
	MissingSecrets  []MissingSecret   `json:"missing_secrets"`
	RuntimeWarnings []DiagnosticIssue `json:"runtime_warnings"`
	TotalIssues     int               `json:"total_issues"`
	LastUpdated     time.Time         `json:"last_updated"`
}

// Diagnostics represents aggregated health information from all MCPProxy components.
// This is the new unified diagnostics format for the management service.
type Diagnostics struct {
	TotalIssues       int                       `json:"total_issues"`
	UpstreamErrors    []UpstreamError           `json:"upstream_errors"`
	OAuthRequired     []OAuthRequirement        `json:"oauth_required"`
	OAuthIssues       []OAuthIssue              `json:"oauth_issues"`    // OAuth parameter mismatches
	MissingSecrets    []MissingSecretInfo       `json:"missing_secrets"` // Renamed to avoid conflict
	RuntimeWarnings   []string                  `json:"runtime_warnings"`
	DeprecatedConfigs []DeprecatedConfigWarning `json:"deprecated_configs,omitempty"` // Deprecated config fields found
	DockerStatus      *DockerStatus             `json:"docker_status,omitempty"`
	// OAuthTokenStorage (Spec 123 FR-030) reports the state of the stored
	// upstream OAuth rows: encryption on or off, the public key id, the row
	// counts by state, the undecryptable servers and the compaction advice.
	// It never carries key material or the key reference.
	OAuthTokenStorage *OAuthTokenStorageReport `json:"oauth_token_storage,omitempty"`
	// ActivityRetention (Spec 124 FR-035) reports whether the activity caps
	// hold the whole work-session retention window. Administrators only.
	ActivityRetention *ActivityRetentionReport `json:"activity_retention,omitempty"`
	// RemoteOAuth (Spec 145 FR-035) is the remote sign-in section: present
	// only while remote mode is on or its marker exists. Administrators only.
	RemoteOAuth *RemoteOAuthReport `json:"remote_oauth,omitempty"`
	Timestamp   time.Time          `json:"timestamp"`
}

// Remote sign-in warning codes (Spec 145 FR-035).
const (
	RemoteOAuthWarnListenNotLoopback = "listen_not_loopback"       // (1) LAN clients are now remote
	RemoteOAuthWarnTrustedHosts      = "trusted_hosts_set"         // (1) local reverse proxies are now remote
	RemoteOAuthWarnTrustedProxies    = "trusted_proxies_set"       // (1)
	RemoteOAuthWarnNoRemoteTraffic   = "no_remote_traffic"         // (2) tunnel may strip every header
	RemoteOAuthWarnMCPAuthOff        = "require_mcp_auth_off"      // (3)
	RemoteOAuthWarnProfileWrites     = "profile_allows_writes"     // (4)
	RemoteOAuthWarnProfileModeOff    = "profile_remote_mode_off"   // (4a) informational
	RemoteOAuthWarnStaleGrants       = "grants_origin_mismatch"    // (5)
	RemoteOAuthWarnPendingCap        = "pending_cap_hit"           // (6)
	RemoteOAuthWarnMarkerModeOff     = "remote_off_marker_present" // (7)
	// RemoteOAuthWarnClientProfileMissing: a remote client bound to no
	// profile or to a deleted one (spec edge case "Profile deleted").
	RemoteOAuthWarnClientProfileMissing = "remote_client_profile_missing"
)

// RemoteOAuthReport is the remote sign-in section of doctor and the data of
// GET /api/v1/oauth/remote/status. It never carries tokens, codes or
// requester addresses.
type RemoteOAuthReport struct {
	// Enabled: remote mode is on and usable (mcp_oauth_enabled on, a valid
	// public origin).
	Enabled      bool   `json:"enabled"`
	PublicOrigin string `json:"public_origin,omitempty"`
	// MarkerPresent: remote mode was used and not reset (FR-025a). While it
	// is present and Enabled is false, every tunnel request gets 404.
	MarkerPresent bool `json:"marker_present"`
	// ClassifiedLast24h counts requests classified remote in the last 24
	// hours by the signal that classified them; RefusedLast24h counts
	// refused remote requests by "<reason>/<signal>".
	ClassifiedLast24h map[string]int `json:"classified_last_24h"`
	RefusedLast24h    map[string]int `json:"refused_last_24h"`
	PendingRequests   int            `json:"pending_requests"`
	RemoteClients     int            `json:"remote_clients"`
	ActiveLogins      int            `json:"active_logins"`
	// AllowRemoteProfiles names the profiles with allow_remote on.
	AllowRemoteProfiles []string             `json:"allow_remote_profiles"`
	Warnings            []RemoteOAuthWarning `json:"warnings"`
}

// RemoteOAuthWarning is one doctor warning of the remote sign-in section.
type RemoteOAuthWarning struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	// Informational warnings need no action.
	Informational bool `json:"informational,omitempty"`
}

// ActivityRetentionReport is the activity retention section of doctor and of
// GET /api/v1/diagnostics (Spec 124 FR-035).
type ActivityRetentionReport struct {
	// WindowDays is the work-session retention window.
	WindowDays int `json:"window_days"`
	// Shortfall is true when a work session inside the window lost rows
	// because a cap was reached, and a full window has not passed since.
	Shortfall bool `json:"shortfall"`
	// Cause is age_cap, record_cap or size_cap.
	Cause string `json:"cause,omitempty"`
	// ObservedAt is when the shortfall was last observed.
	ObservedAt *time.Time `json:"observed_at,omitempty"`
	// OldestCompleteSessionAt is the start of the oldest session that still
	// has all of its rows: complete history reaches back to here.
	OldestCompleteSessionAt *time.Time `json:"oldest_complete_session_at,omitempty"`
	// Raise names the settings to raise for the cause.
	Raise []string `json:"raise,omitempty"`
}

// OAuthTokenStorageReport is the OAuth token storage section of doctor and of
// `mcpproxy auth tokens status` (Spec 123 FR-030). The three counts
// (Plaintext, Sealed, Undecryptable) partition the rows and sum to the row
// total; a key_mismatch row is counted once, under Undecryptable. It carries
// the public key id and key-source metadata only: never the key, its bytes,
// the contents of the key source or the key reference.
type OAuthTokenStorageReport struct {
	// EncryptionEnabled is true when an encryption key is configured.
	EncryptionEnabled bool `json:"encryption_enabled"`
	// KeyID is the public, non-secret id of the configured key (administrator only).
	KeyID string `json:"key_id,omitempty"`
	// KeySourceKind is how the key was obtained: literal, env, env_file,
	// ref_file, ref_env or ref_keyring (administrator only).
	KeySourceKind string `json:"key_source_kind,omitempty"`
	// KeySourceInDataDir is true when the key file lies inside the data directory.
	KeySourceInDataDir bool `json:"key_source_in_data_dir,omitempty"`
	// Plaintext counts valid JSON rows; Sealed counts envelopes the configured
	// key opens; Undecryptable counts everything else.
	Plaintext     int `json:"plaintext"`
	Sealed        int `json:"sealed"`
	Undecryptable int `json:"undecryptable"`
	// UndecryptableByReason breaks Undecryptable down by reason.
	UndecryptableByReason OAuthTokenUndecryptableByReason `json:"undecryptable_by_reason"`
	// Servers lists the undecryptable rows by server.
	Servers []OAuthTokenStorageServer `json:"servers"`
	// CompactionAdvised mirrors the compaction marker: freed pages may still
	// hold old plaintext until `mcpproxy db compact --keep-backup=false`.
	CompactionAdvised bool `json:"compaction_advised"`
	// Warnings are stable codes: literal_key, key_file_in_data_dir,
	// plaintext_rows_with_key, compaction_advised, backup_file_present
	// (administrator only).
	Warnings []string `json:"warnings"`
}

// OAuthTokenUndecryptableByReason counts undecryptable rows by reason.
type OAuthTokenUndecryptableByReason struct {
	NoKey              int `json:"no_key"`
	KeyMismatch        int `json:"key_mismatch"`
	AuthFailed         int `json:"auth_failed"`
	UnsupportedVersion int `json:"unsupported_version"`
	Malformed          int `json:"malformed"`
}

// OAuthTokenStorageServer is one undecryptable row.
type OAuthTokenStorageServer struct {
	BucketKey string `json:"bucket_key"`
	Server    string `json:"server"`
	Reason    string `json:"reason"`
	// RowKeyID is the key id in the row's envelope (administrator only).
	RowKeyID string `json:"row_key_id,omitempty"`
}

// DeprecatedConfigWarning represents a deprecated configuration field found in the config file.
type DeprecatedConfigWarning struct {
	Field       string `json:"field"`
	Message     string `json:"message"`
	Replacement string `json:"replacement,omitempty"`
}

// UpstreamError represents a connection or runtime error from an upstream MCP server.
type UpstreamError struct {
	ServerName   string    `json:"server_name"`
	ErrorMessage string    `json:"error_message"`
	Timestamp    time.Time `json:"timestamp"`
}

// OAuthRequirement represents an OAuth authentication requirement for a server.
type OAuthRequirement struct {
	ServerName string     `json:"server_name"`
	State      string     `json:"state"`
	ExpiresAt  *time.Time `json:"expires_at,omitempty"`
	Message    string     `json:"message"`
}

// OAuthIssue represents an OAuth configuration issue (e.g., missing parameters).
type OAuthIssue struct {
	ServerName       string   `json:"server_name"`
	Issue            string   `json:"issue"`
	Error            string   `json:"error"`
	MissingParams    []string `json:"missing_params,omitempty"`
	Resolution       string   `json:"resolution"`
	DocumentationURL string   `json:"documentation_url,omitempty"`
}

// MissingSecretInfo represents a secret referenced in configuration but not found.
// This is used by the new Diagnostics type to avoid field name conflicts.
type MissingSecretInfo struct {
	SecretName string   `json:"secret_name"`
	UsedBy     []string `json:"used_by"`
}

// DockerStatus represents the availability of Docker daemon for stdio server isolation.
type DockerStatus struct {
	Available bool   `json:"available"`
	Version   string `json:"version,omitempty"`
	Error     string `json:"error,omitempty"`
}

// AuthStatus represents detailed OAuth authentication status for a single server.
type AuthStatus struct {
	ServerName string     `json:"server_name"`
	State      string     `json:"state"`
	ExpiresAt  *time.Time `json:"expires_at,omitempty"`
	TokenType  string     `json:"token_type,omitempty"`
	Scopes     []string   `json:"scopes,omitempty"`
	Message    string     `json:"message"`
}

// ServerLoginRequest is the optional body of POST /api/v1/servers/{id}/login.
type ServerLoginRequest struct {
	// SignInURL confirms the server's own sign-in page (health.sign_in_url),
	// which the user was shown; without it that page is not opened.
	SignInURL string `json:"sign_in_url,omitempty"`
	// NoBrowser asks the daemon to open no browser for this login and only
	// return auth_url (GH #2282: `auth login --no-browser`, or HEADLESS set
	// for the CLI). It never makes a headless daemon open one. A daemon that
	// predates the field ignores it and opens the browser as before.
	NoBrowser bool `json:"no_browser,omitempty"`
}

// OAuthStartResponse is returned by POST /api/v1/servers/{id}/login when OAuth flow starts successfully.
// Spec 020: OAuth Login Error Feedback
type OAuthStartResponse struct {
	Success       bool   `json:"success"`                 // Always true for successful start
	ServerName    string `json:"server_name"`             // Name of the server being authenticated
	CorrelationID string `json:"correlation_id"`          // UUID for tracking this flow
	AuthURL       string `json:"auth_url,omitempty"`      // Authorization URL (always included for manual use)
	BrowserOpened bool   `json:"browser_opened"`          // Whether browser launch succeeded
	BrowserError  string `json:"browser_error,omitempty"` // Error message if browser launch failed
	Message       string `json:"message"`                 // Human-readable status message
}

// OAuthValidationError is returned for pre-flight validation failures before OAuth is attempted.
// Returned with HTTP 400.
// Implements the error interface so it can be returned as an error while carrying structured data.
// Spec 020: OAuth Login Error Feedback
type OAuthValidationError struct {
	Success          bool     `json:"success"`                     // Always false
	ErrorType        string   `json:"error_type"`                  // Category of validation failure
	ServerName       string   `json:"server_name"`                 // Requested server name
	Message          string   `json:"message"`                     // Human-readable error description
	Suggestion       string   `json:"suggestion"`                  // Actionable remediation hint
	AvailableServers []string `json:"available_servers,omitempty"` // List of valid server names (for server_not_found)
	CorrelationID    string   `json:"correlation_id,omitempty"`    // Existing flow ID (for flow_in_progress)
}

// Error implements the error interface for OAuthValidationError.
func (e *OAuthValidationError) Error() string {
	return e.Message
}

// NewOAuthValidationError creates a new OAuthValidationError with the given parameters.
func NewOAuthValidationError(serverName, errorType, message, suggestion string) *OAuthValidationError {
	return &OAuthValidationError{
		Success:    false,
		ServerName: serverName,
		ErrorType:  errorType,
		Message:    message,
		Suggestion: suggestion,
	}
}

// OAuthFlowError is returned for OAuth runtime failures (after validation passes but before browser opens).
// Examples: metadata discovery failure, DCR failure, authorization URL construction failure.
// Implements the error interface so it can be returned as an error while carrying structured data.
// Spec 020: OAuth Login Error Feedback
type OAuthFlowError struct {
	Success       bool               `json:"success"`           // Always false
	ErrorType     string             `json:"error_type"`        // Category of OAuth runtime failure
	ErrorCode     string             `json:"error_code"`        // Machine-readable error code (e.g., OAUTH_NO_METADATA)
	ServerName    string             `json:"server_name"`       // Server that failed OAuth
	CorrelationID string             `json:"correlation_id"`    // Flow tracking ID for log correlation
	RequestID     string             `json:"request_id"`        // HTTP request ID (from PR #237)
	Message       string             `json:"message"`           // Human-readable error description
	Details       *OAuthErrorDetails `json:"details,omitempty"` // Structured discovery/failure details
	Suggestion    string             `json:"suggestion"`        // Actionable remediation hint
	DebugHint     string             `json:"debug_hint"`        // CLI command for log lookup
}

// Error implements the error interface for OAuthFlowError.
func (e *OAuthFlowError) Error() string {
	return e.Message
}

// NewOAuthFlowError creates a new OAuthFlowError with the given parameters.
func NewOAuthFlowError(serverName, errorType, errorCode, message, suggestion string) *OAuthFlowError {
	return &OAuthFlowError{
		Success:    false,
		ServerName: serverName,
		ErrorType:  errorType,
		ErrorCode:  errorCode,
		Message:    message,
		Suggestion: suggestion,
		DebugHint:  "For logs: mcpproxy upstream logs " + serverName,
	}
}

// OAuthErrorDetails contains structured discovery/failure details for OAuth errors.
type OAuthErrorDetails struct {
	ServerURL                   string          `json:"server_url"`
	ProtectedResourceMetadata   *MetadataStatus `json:"protected_resource_metadata,omitempty"`
	AuthorizationServerMetadata *MetadataStatus `json:"authorization_server_metadata,omitempty"`
	DCRStatus                   *DCRStatus      `json:"dcr_status,omitempty"`
}

// MetadataStatus represents the status of OAuth metadata discovery.
type MetadataStatus struct {
	Found                bool     `json:"found"`
	URLChecked           string   `json:"url_checked"`
	Error                string   `json:"error,omitempty"`
	AuthorizationServers []string `json:"authorization_servers,omitempty"`
}

// DCRStatus represents the status of Dynamic Client Registration.
type DCRStatus struct {
	Attempted  bool   `json:"attempted"`
	Success    bool   `json:"success"`
	StatusCode int    `json:"status_code,omitempty"`
	Error      string `json:"error,omitempty"`
}

// OAuth validation error type constants
const (
	OAuthValidationServerNotFound    = "server_not_found"
	OAuthValidationServerDisabled    = "server_disabled"
	OAuthValidationServerQuarantined = "server_quarantined"
	OAuthValidationNotSupported      = "oauth_not_supported"
	OAuthValidationFlowInProgress    = "flow_in_progress"
)

// OAuth flow error type constants
const (
	OAuthErrorMetadataMissing  = "oauth_metadata_missing"
	OAuthErrorMetadataInvalid  = "oauth_metadata_invalid"
	OAuthErrorResourceMismatch = "oauth_resource_mismatch"
	OAuthErrorClientIDRequired = "oauth_client_id_required"
	OAuthErrorDCRFailed        = "oauth_dcr_failed"
	OAuthErrorFlowFailed       = "oauth_flow_failed"
)

// OAuth flow error code constants (machine-readable)
const (
	OAuthCodeNoMetadata       = "OAUTH_NO_METADATA"
	OAuthCodeBadMetadata      = "OAUTH_BAD_METADATA"
	OAuthCodeResourceMismatch = "OAUTH_RESOURCE_MISMATCH"
	OAuthCodeNoClientID       = "OAUTH_NO_CLIENT_ID"
	OAuthCodeDCRFailed        = "OAUTH_DCR_FAILED"
	OAuthCodeFlowFailed       = "OAUTH_FLOW_FAILED"
)

// OAuth Authentication State Constants
const (
	AuthStateAuthenticated   = "authenticated"
	AuthStateUnauthenticated = "unauthenticated"
	AuthStateExpired         = "expired"
	AuthStateRefreshing      = "refreshing"
)

// Tool Call History types

// TokenMetrics represents token usage statistics for a tool call
type TokenMetrics struct {
	InputTokens     int     `json:"input_tokens"`               // Tokens in the request
	OutputTokens    int     `json:"output_tokens"`              // Tokens in the response
	TotalTokens     int     `json:"total_tokens"`               // Total tokens (input + output)
	Model           string  `json:"model"`                      // Model used for tokenization
	Encoding        string  `json:"encoding"`                   // Encoding used (e.g., cl100k_base)
	EstimatedCost   float64 `json:"estimated_cost,omitempty"`   // Optional cost estimate
	TruncatedTokens int     `json:"truncated_tokens,omitempty"` // Tokens removed by truncation
	WasTruncated    bool    `json:"was_truncated"`              // Whether response was truncated
}

// ToolCallRecord represents a single recorded tool call with full context
type ToolCallRecord struct {
	ID               string                 `json:"id"`                                      // Unique identifier
	ServerID         string                 `json:"server_id"`                               // Server identity hash
	ServerName       string                 `json:"server_name"`                             // Human-readable server name
	ToolName         string                 `json:"tool_name"`                               // Tool name (without server prefix)
	Arguments        map[string]interface{} `json:"arguments" swaggertype:"object"`          // Tool arguments
	Response         interface{}            `json:"response,omitempty" swaggertype:"object"` // Tool response (success only)
	Error            string                 `json:"error,omitempty"`                         // Error message (failure only)
	Duration         int64                  `json:"duration"`                                // Duration in nanoseconds
	Timestamp        time.Time              `json:"timestamp"`                               // When the call was made
	ConfigPath       string                 `json:"config_path"`                             // Active config file path
	RequestID        string                 `json:"request_id,omitempty"`                    // Request correlation ID
	Metrics          *TokenMetrics          `json:"metrics,omitempty"`                       // Token usage metrics (nil for older records)
	ParentCallID     string                 `json:"parent_call_id,omitempty"`                // Links nested calls to parent code_execution
	ExecutionType    string                 `json:"execution_type,omitempty"`                // "direct" or "code_execution"
	MCPSessionID     string                 `json:"mcp_session_id,omitempty"`                // MCP session identifier
	MCPClientName    string                 `json:"mcp_client_name,omitempty"`               // MCP client name from InitializeRequest
	MCPClientVersion string                 `json:"mcp_client_version,omitempty"`            // MCP client version
	Annotations      *ToolAnnotation        `json:"annotations,omitempty"`                   // Tool behavior hints snapshot

	// ResponseTruncated and ResponseBytes describe a STORAGE-side cut (#1176):
	// the caller received the response whole, and only the persisted copy was
	// shortened to tool_call_max_response_size. When ResponseTruncated is true
	// the Response object carries {truncated, original_bytes, preview, note}
	// instead of the upstream result, and ResponseBytes is its size before the
	// cut.
	ResponseTruncated bool  `json:"response_truncated,omitempty"` // Stored copy was shortened
	ResponseBytes     int64 `json:"response_bytes,omitempty"`     // Marshalled response size before truncation
	// ArgumentsTruncated marks Arguments as a placeholder rather than the
	// arguments the tool was called with. Replaying such a record without
	// supplying arguments explicitly is refused.
	ArgumentsTruncated bool `json:"arguments_truncated,omitempty"`
}

// GetToolCallsResponse is the response for GET /api/v1/tool-calls
type GetToolCallsResponse struct {
	ToolCalls []ToolCallRecord `json:"tool_calls"`
	Total     int              `json:"total"`
	Limit     int              `json:"limit"`
	Offset    int              `json:"offset"`
}

// GetToolCallDetailResponse is the response for GET /api/v1/tool-calls/{id}
type GetToolCallDetailResponse struct {
	ToolCall ToolCallRecord `json:"tool_call"`
}

// GetServerToolCallsResponse is the response for GET /api/v1/servers/{name}/tool-calls
type GetServerToolCallsResponse struct {
	ServerName string           `json:"server_name"`
	ToolCalls  []ToolCallRecord `json:"tool_calls"`
	Total      int              `json:"total"`
}

// GetSessionsResponse is the response for GET /api/v1/sessions
type GetSessionsResponse struct {
	Sessions []MCPSession `json:"sessions"`
	Total    int          `json:"total"`
	Limit    int          `json:"limit"`
	Offset   int          `json:"offset"`
}

// GetSessionDetailResponse is the response for GET /api/v1/sessions/{id}
type GetSessionDetailResponse struct {
	Session MCPSession `json:"session"`
}

// Configuration management types

// ValidationError represents a single configuration validation error
type ValidationError struct {
	Field   string `json:"field"`
	Message string `json:"message"`
}

// ConfigApplyResult represents the result of applying a configuration change
type ConfigApplyResult struct {
	Success            bool              `json:"success"`
	AppliedImmediately bool              `json:"applied_immediately"`
	RequiresRestart    bool              `json:"requires_restart"`
	RestartReason      string            `json:"restart_reason,omitempty"`
	ValidationErrors   []ValidationError `json:"validation_errors,omitempty"`
	ChangedFields      []string          `json:"changed_fields,omitempty"`
	// OverriddenByEnvironment holds, for each changed field that an
	// environment variable overrides, the value that stays in effect. The edit
	// itself is saved.
	OverriddenByEnvironment map[string]int `json:"overridden_by_environment,omitempty"`
}

// GetConfigResponse is the response for GET /api/v1/config
type GetConfigResponse struct {
	Config     interface{} `json:"config" swaggertype:"object"` // The configuration object
	ConfigPath string      `json:"config_path"`                 // Path to config file
	// FileKeys are the dotted paths of the settings the config file itself
	// sets ("listen", "audit_log.enabled"); every other setting is at its
	// default. Lets a UI mark the settings the user changed.
	FileKeys []string `json:"file_keys,omitempty"`
}

// ValidateConfigRequest is the request for POST /api/v1/config/validate
type ValidateConfigRequest struct {
	Config interface{} `json:"config" swaggertype:"object"` // The configuration to validate
}

// ValidateConfigResponse is the response for POST /api/v1/config/validate
type ValidateConfigResponse struct {
	Valid  bool              `json:"valid"`
	Errors []ValidationError `json:"errors,omitempty"`
}

// ApplyConfigRequest is the request for POST /api/v1/config/apply
type ApplyConfigRequest struct {
	Config interface{} `json:"config" swaggertype:"object"` // The new configuration to apply
}

// Tool call replay types

// ReplayToolCallRequest is the request for POST /api/v1/tool-calls/{id}/replay
type ReplayToolCallRequest struct {
	Arguments map[string]interface{} `json:"arguments" swaggertype:"object"` // Modified arguments for replay
}

// ReplayToolCallResponse is the response for POST /api/v1/tool-calls/{id}/replay
type ReplayToolCallResponse struct {
	Success      bool           `json:"success"`
	NewCallID    string         `json:"new_call_id"`     // ID of the newly created call
	NewToolCall  ToolCallRecord `json:"new_tool_call"`   // The new tool call record
	ReplayedFrom string         `json:"replayed_from"`   // Original call ID
	Error        string         `json:"error,omitempty"` // Error if replay failed
}

// Registry browsing types (Phase 7)

// Registry represents an MCP server registry
type Registry struct {
	ID          string      `json:"id"`
	Name        string      `json:"name"`
	Description string      `json:"description"`
	URL         string      `json:"url"`
	ServersURL  string      `json:"servers_url,omitempty"`
	Tags        []string    `json:"tags,omitempty"`
	Protocol    string      `json:"protocol,omitempty"`
	Count       interface{} `json:"count,omitempty" swaggertype:"primitive,string"` // number or string
	// Provenance is the trust tag (MCP-866): "official/trusted" for built-in
	// defaults, "custom/unverified" for user-added registries.
	Provenance string `json:"provenance,omitempty"`
	// Trusted indicates whether this is an official, shipped-by-default
	// registry. Trust is derived from membership in the default set, never
	// from self-assertion in config.
	Trusted bool `json:"trusted"`
}

// RepositoryInfo represents detected repository type information
type RepositoryInfo struct {
	NPM *NPMPackageInfo `json:"npm,omitempty"`
	// Future: PyPI, Docker Hub, etc.
}

// NPMPackageInfo represents NPM package information
type NPMPackageInfo struct {
	Exists     bool   `json:"exists"`
	InstallCmd string `json:"install_cmd"`
}

// RepositoryServer represents an MCP server from a registry
type RepositoryServer struct {
	ID             string          `json:"id"`
	Name           string          `json:"name"`
	Description    string          `json:"description"`
	URL            string          `json:"url,omitempty"`             // MCP endpoint for remote servers only
	SourceCodeURL  string          `json:"source_code_url,omitempty"` // Source repository URL
	InstallCmd     string          `json:"install_cmd,omitempty"`     // Installation command
	ConnectURL     string          `json:"connect_url,omitempty"`     // Alternative connection URL
	UpdatedAt      string          `json:"updated_at,omitempty"`
	CreatedAt      string          `json:"created_at,omitempty"`
	Registry       string          `json:"registry,omitempty"`        // Which registry this came from
	RepositoryInfo *RepositoryInfo `json:"repository_info,omitempty"` // Detected package info
}

// GetRegistriesResponse is the response for GET /api/v1/registries
type GetRegistriesResponse struct {
	Registries []Registry `json:"registries"`
	Total      int        `json:"total"`
}

// RegistryCacheInfo describes how fresh a registry search result is. AgeSeconds
// is the age of the cached server list (0 for a freshly fetched result); Stale
// is true once the cache entry has passed its TTL but is still served pending a
// manual refresh (FR-007).
type RegistryCacheInfo struct {
	AgeSeconds float64 `json:"age_seconds"`
	Stale      bool    `json:"stale"`
}

// RegistryUnavailable marks a registry that could not be queried — e.g. it
// requires an API key that is not configured. The overall search still
// succeeds; this block makes the registry's unavailability visible (FR-008).
type RegistryUnavailable struct {
	Reason string `json:"reason"`
}

// SearchRegistryServersResponse is the response for GET /api/v1/registries/{id}/servers
type SearchRegistryServersResponse struct {
	RegistryID  string               `json:"registry_id"`
	Servers     []RepositoryServer   `json:"servers"`
	Total       int                  `json:"total"`
	Query       string               `json:"query,omitempty"`
	Tag         string               `json:"tag,omitempty"`
	Cache       *RegistryCacheInfo   `json:"cache,omitempty"`
	Unavailable *RegistryUnavailable `json:"unavailable,omitempty"`
}

// RefreshRegistryResponse is the response for POST /api/v1/registries/{id}/refresh.
type RefreshRegistryResponse struct {
	RegistryID string `json:"registry_id"`
	Cleared    int    `json:"cleared"` // number of cached entries dropped
}

// AddFromRegistryRequest is the optional POST body for adding an upstream from
// a registry reference (spec 070, POST /registries/{id}/servers/{serverId}/add).
// The registry id + server id come from the URL path; this body carries only
// the optional overrides. The client never sends a config blob — the server
// re-derives the runnable config from the registry entry (CN-001 / security
// decision D1), so command/args/url and the quarantine flag cannot be smuggled.
type AddFromRegistryRequest struct {
	Name    string            `json:"name,omitempty"`    // optional name override
	Env     map[string]string `json:"env,omitempty"`     // overrides + required-input values
	Enabled *bool             `json:"enabled,omitempty"` // defaults to true when nil
}

// AddedServerSummary is the persisted-server view returned on a successful
// add-from-registry. It is intentionally a slim, stable projection of the
// re-derived config.ServerConfig (not the full struct) so the cross-surface
// contract does not leak unrelated config fields.
type AddedServerSummary struct {
	Name        string   `json:"name"`
	Protocol    string   `json:"protocol"`
	Command     string   `json:"command,omitempty"`
	Args        []string `json:"args,omitempty"`
	URL         string   `json:"url,omitempty"`
	Enabled     bool     `json:"enabled"`
	Quarantined bool     `json:"quarantined"`
}

// AddFromRegistryData is the success `data` payload for add-from-registry.
type AddFromRegistryData struct {
	Server AddedServerSummary `json:"server"`
}

// RegistryAddError carries the stable cross-surface failure code for an
// add-from-registry attempt (spec 070 CN-001). Every surface (REST, MCP, CLI)
// reports the same Code so a given failure reads identically everywhere.
// MissingInputs is populated only for code == "missing_required_input" so the
// caller can name the exact --env keys the user must supply (FR-003).
type RegistryAddError struct {
	Code          string   `json:"code"`
	Message       string   `json:"message"`
	MissingInputs []string `json:"missing_inputs,omitempty"`
}

// AddRegistrySourceRequest is the POST body for adding a user-supplied registry
// source (MCP-866, POST /api/v1/registries). Provenance is NOT part of the
// request — the server always tags an added source "custom".
type AddRegistrySourceRequest struct {
	URL      string `json:"url"`                // required https registry URL
	Protocol string `json:"protocol,omitempty"` // defaults to modelcontextprotocol/registry
	ID       string `json:"id,omitempty"`       // derived from the host when empty
	Name     string `json:"name,omitempty"`     // defaults to the id
}

// EditRegistrySourceRequest is the PUT body for editing a user-added custom
// registry (MCP-1072, PUT /api/v1/registries/{id}). All fields are optional;
// an empty field leaves the existing value unchanged.
type EditRegistrySourceRequest struct {
	Name       string `json:"name,omitempty"`        // new display name
	URL        string `json:"url,omitempty"`         // new base/servers https URL
	ServersURL string `json:"servers_url,omitempty"` // explicit servers-collection URL
}

// RegistrySummary is a slim, stable projection of a registry, including its
// provenance/trust so surfaces can flag third-party sources (MCP-866).
type RegistrySummary struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	URL        string `json:"url,omitempty"`
	ServersURL string `json:"servers_url,omitempty"`
	Protocol   string `json:"protocol,omitempty"`
	Provenance string `json:"provenance,omitempty"`
	Trusted    bool   `json:"trusted"`
}

// AddRegistrySourceData is the success `data` payload for add-source.
type AddRegistrySourceData struct {
	Registry RegistrySummary `json:"registry"`
}

// RemoveRegistrySourceData is the success `data` payload for remove-source
// (MCP-1057, DELETE /api/v1/registries/{id}). It echoes the removed registry.
type RemoveRegistrySourceData struct {
	Registry RegistrySummary `json:"registry"`
}

// EditRegistrySourceData is the success `data` payload for edit-source
// (MCP-1072, PUT /api/v1/registries/{id}). It echoes the updated registry.
type EditRegistrySourceData struct {
	Registry RegistrySummary `json:"registry"`
}

// SuccessResponse is the standard success response wrapper for API endpoints.
type SuccessResponse struct {
	Success bool        `json:"success"`
	Data    interface{} `json:"data" swaggertype:"object"`
}

// ErrorResponse is the standard error response for API endpoints.
// All error responses include a request_id for log correlation.
type ErrorResponse struct {
	Success   bool   `json:"success"`
	Error     string `json:"error"`
	RequestID string `json:"request_id,omitempty"`
	// Policy is the machine-readable refusal of a call a policy rule
	// refused (Spec 149 refusal shape: error "blocked_by_policy", reason,
	// rule, policy_revision, decision_id, retry_after_seconds, server_scope
	// "all_servers" when the server was in reach through the all-servers
	// scope). Only on a
	// 403 from a dispatching REST door.
	Policy map[string]interface{} `json:"policy,omitempty" swaggertype:"object"`
}

// HealthStatus represents the unified health status of an upstream MCP server.
// Calculated once in the backend and rendered identically by all interfaces.
type HealthStatus struct {
	// Level indicates the health level: "healthy", "degraded", or "unhealthy"
	Level string `json:"level"`

	// AdminState indicates the admin state: "enabled", "disabled", or "quarantined"
	AdminState string `json:"admin_state"`

	// Summary is a human-readable status message (e.g., "Connected (5 tools)")
	Summary string `json:"summary"`

	// Detail is an optional longer explanation of the status
	Detail string `json:"detail,omitempty"`

	// Action is the suggested fix action: "login", "restart", "enable", "approve", "view_logs", "set_secret", "configure", "edit_url", or "" (none)
	// Invariant: Action always equals Actions[0], or "" when Actions is empty.
	Action string `json:"action,omitempty"`

	// Status is the ONE status vocabulary rendered as text on every surface
	// (Web UI, macOS, tray, CLI) — Spec 109 FR-010/FR-011. Values: "ready",
	// "connecting", "sign_in_required", "needs_review", "needs_secret",
	// "needs_config", "error", "disabled". Unlike Level (a severity signal for
	// badge/tray coloring only), no renderer may print Level as text.
	Status string `json:"status"`

	// Usable reports whether the server can currently serve tool calls. True
	// only when Status == "ready".
	Usable bool `json:"usable"`

	// Actions lists every applicable next step in priority order (FR-012):
	// login > set_secret > configure > edit_url > approve > restart >
	// view_logs > enable. Always non-nil (empty slice, never null).
	Actions []string `json:"actions"`

	// SignInURL is the page the "login" action opens when the server asked
	// for its own sign-in (an MCP URL elicitation). Show it in full before
	// the user agrees, then send it back as ServerLoginRequest.SignInURL.
	SignInURL string `json:"sign_in_url,omitempty"`
}

// UpdateInfo represents version update check information
type UpdateInfo struct {
	Available        bool       `json:"available"`                   // Whether an update is available
	LatestVersion    string     `json:"latest_version,omitempty"`    // Latest version available (e.g., "v1.2.3")
	ReleaseURL       string     `json:"release_url,omitempty"`       // URL to the release page
	CheckedAt        *time.Time `json:"checked_at,omitempty"`        // When the update check was performed
	IsPrerelease     bool       `json:"is_prerelease,omitempty"`     // Whether the latest version is a prerelease
	CheckError       string     `json:"check_error,omitempty"`       // Error message if update check failed
	InstallChannel   string     `json:"install_channel,omitempty"`   // Detected install channel (homebrew, dmg, deb, rpm, docker, go-install, windows-installer, tarball, unknown) — Spec 079 FR-008
	UpdateCommand    string     `json:"update_command,omitempty"`    // One-line update command for the channel; only set when an update is available and the channel has one — Spec 079 FR-009
	NudgesSuppressed bool       `json:"nudges_suppressed,omitempty"` // UI surfaces must stay quiet (CI / non-interactive context); machine-readable fields still report the facts — Spec 079 FR-019

	// Spec 079 FR-002 — how far behind the running build is. All four are
	// additive (FR-021) and absent when the delta could not be resolved, in
	// which case every surface renders its pre-delta wording.
	BehindSummary           string `json:"behind_summary,omitempty"`            // Pre-rendered clause every surface prints verbatim, e.g. "8 releases / ~14 weeks behind" — render this, do not re-derive it
	ReleasesBehind          *int   `json:"releases_behind,omitempty"`           // Releases on the offered channel between the running and offered versions
	ReleasesBehindSaturated bool   `json:"releases_behind_saturated,omitempty"` // ReleasesBehind is a lower bound: the running build predates the scanned release window
	WeeksBehind             *int   `json:"weeks_behind,omitempty"`              // Whole weeks between the two releases' publish dates; 0 is a real value, absent means unknown
}

// InfoEndpoints represents the available API endpoints
type InfoEndpoints struct {
	HTTP   string `json:"http"`   // HTTP endpoint address (e.g., "127.0.0.1:8080")
	Socket string `json:"socket"` // Unix socket path (empty if disabled)
}

// InfoResponse is the response for GET /api/v1/info
type InfoResponse struct {
	Version    string        `json:"version"`          // Current MCPProxy version
	WebUIURL   string        `json:"web_ui_url"`       // URL to access the web control panel
	ListenAddr string        `json:"listen_addr"`      // Listen address (e.g., "127.0.0.1:8080")
	Endpoints  InfoEndpoints `json:"endpoints"`        // Available API endpoints
	Update     *UpdateInfo   `json:"update,omitempty"` // Update information (if available)
	// LaunchedBy is the durable launch provenance of the running core (Spec
	// 092 FR-001a): "tray" when a tray spawned it, "installer" when the macOS
	// PKG postinstall did, "" when user-launched or unknown. Always present
	// (possibly empty) so a tray can distinguish "old core, not mine" from
	// "old core I may supersede".
	LaunchedBy string `json:"launched_by"`
	// PID is the operating-system process id of the running core (Spec 092
	// FR-002). A tray that merely ATTACHED to a core holds no Process handle
	// for it, so without this there is no mechanism at all to stop a stale
	// core — the consent action would have nothing to act on and could only
	// print instructions. Paired with LaunchedBy it is what lets a newer tray
	// supersede a core an older tray started.
	PID int `json:"pid"`
	// UpdatePolicy is the effective, hot-reloadable update policy (Spec 092
	// FR-015). Always present: the `update` object above is omitted both when
	// update checking is disabled AND when no check has produced a result
	// yet, so its absence cannot tell a client whether it is allowed to run
	// its own (e.g. Sparkle feed) check. This field states the answer.
	UpdatePolicy UpdatePolicy `json:"update_policy"`
}

// UpdatePolicy is the effective update policy reported by GET /api/v1/info
// (Spec 092 FR-015). Mirrors updatecheck.Policy; duplicated here because the
// contracts package is the single source the OpenAPI spec and the frontend
// types are generated from.
type UpdatePolicy struct {
	// Enabled is the effective automatic-check kill switch: update_check.enabled
	// with MCPPROXY_DISABLE_AUTO_UPDATE=true winning over it. A user-initiated
	// "Check for Updates" stays available regardless.
	Enabled bool `json:"enabled"`
	// Channel is the tracked release channel: "stable" or "rc".
	Channel string `json:"channel"`
	// NudgesSuppressed asks UI surfaces to stay quiet (CI / non-interactive)
	// while machine-readable fields keep reporting the facts.
	NudgesSuppressed bool `json:"nudges_suppressed"`
}

// ---------------------------------------------------------------------------
// Required-tools preflight (Spec 098)
//
// The wire mirror of internal/preflight. The evaluator package owns the
// semantics (classes, retryability, precedence); these constants exist so the
// REST DTOs, the OpenAPI spec and the generated TypeScript all name the same
// values. An anti-drift unit test in internal/preflight asserts the two sets
// are identical, so a new code cannot land on one side only.
// ---------------------------------------------------------------------------

// PreflightStatus is the per-tool outcome. `ready` is a success status, not a
// failure reason: ready results omit reason/retryable/action/detail/remediation.
type PreflightStatus = string

const (
	PreflightStatusReady       PreflightStatus = "ready"
	PreflightStatusUnavailable PreflightStatus = "unavailable"
)

// PreflightReason is the closed 17-code failure enum (Spec 098 FR-003, plus
// tool_blocked_by_profile and token_permission_denied from issue #1548).
// Evolution is additive-only; consumers MUST treat an unknown code as
// non-retryable. `server_saturated` is reserved and deliberately absent.
type PreflightReason = string

const (
	PreflightReasonServerInitializing  PreflightReason = "server_initializing"
	PreflightReasonServerUnhealthy     PreflightReason = "server_unhealthy"
	PreflightReasonServerDisabled      PreflightReason = "server_disabled"
	PreflightReasonServerQuarantined   PreflightReason = "server_quarantined"
	PreflightReasonToolPendingApproval PreflightReason = "tool_pending_approval"
	PreflightReasonToolChanged         PreflightReason = "tool_changed"
	PreflightReasonToolBlockedByUser   PreflightReason = "tool_blocked_by_user"
	PreflightReasonOAuthRequired       PreflightReason = "oauth_required"
	PreflightReasonHashMismatch        PreflightReason = "hash_mismatch"
	PreflightReasonServerNotInScope    PreflightReason = "server_not_in_scope"
	PreflightReasonToolDeniedByConfig  PreflightReason = "tool_denied_by_config"
	PreflightReasonMissingAnnotation   PreflightReason = "missing_annotation"
	PreflightReasonPolicyFiltered      PreflightReason = "policy_filtered"
	PreflightReasonNotFound            PreflightReason = "not_found"
	PreflightReasonServerNotConfigured PreflightReason = "server_not_configured"
	// PreflightReasonToolBlockedByProfile (issue #1548, additive): the
	// effective profile tool policy excludes an existing tool. Operator tier
	// only; the agent-token tier answers not_found (FR-013).
	PreflightReasonToolBlockedByProfile PreflightReason = "tool_blocked_by_profile"
	// PreflightReasonTokenPermissionDenied (issue #1548 follow-up, additive):
	// the calling agent token's permissions do not include an existing tool's
	// tier. Shown at the agent-token tier (discovery lists the tool).
	PreflightReasonTokenPermissionDenied PreflightReason = "token_permission_denied"
)

// PreflightVerdict is the set-level aggregate: the worst class present. It
// drives the CLI exit code (ready 0 < degraded_retryable 10 < blocked 11 <
// unknown_ids 12).
type PreflightVerdict = string

const (
	PreflightVerdictReady             PreflightVerdict = "ready"
	PreflightVerdictDegradedRetryable PreflightVerdict = "degraded_retryable"
	PreflightVerdictBlocked           PreflightVerdict = "blocked"
	PreflightVerdictUnknownIDs        PreflightVerdict = "unknown_ids"
)

// PreflightToolRef is one requested tool id, optionally hash-pinned.
type PreflightToolRef struct {
	// ID is a canonical "<server>:<tool>" id. A malformed id is answered with a
	// per-ID not_found carrying a format hint, never a request-level error.
	ID string `json:"id"`
	// PinHash is "sha256/v{N}:{hex}" — the schema version is embedded so a
	// proxy-side hash-algorithm bump is distinguishable from upstream drift.
	PinHash string `json:"pin_hash,omitempty"`
}

// PreflightPolicy carries the annotation filters the check evaluates under
// (spec 094 semantics: read_only_only -> exclude_destructive ->
// exclude_open_world, first excluding filter owns the omission).
type PreflightPolicy struct {
	ReadOnlyOnly       bool `json:"read_only_only,omitempty"`
	ExcludeDestructive bool `json:"exclude_destructive,omitempty"`
	ExcludeOpenWorld   bool `json:"exclude_open_world,omitempty"`
}

// PreflightRequest is the POST /api/v1/preflight body.
type PreflightRequest struct {
	// Tools is 1..100 entries BEFORE dedup; duplicates are collapsed, and
	// duplicate ids carrying different pins are a validation error.
	Tools []PreflightToolRef `json:"tools"`
	// Profile evaluates under a named profile's server scope and tool policy;
	// it can only narrow a credential's own pin. Unknown: 400.
	Profile string           `json:"profile,omitempty"`
	Policy  *PreflightPolicy `json:"policy,omitempty"`
	// WaitMS polls local state for up to this many milliseconds (cap 10000)
	// while every failure is retryable-class.
	WaitMS int `json:"wait_ms,omitempty"`
}

// PreflightToolResult is one per-tool verdict. Failure fields are present only
// for `unavailable`; `action` is omitted (not "none") when a reason has no
// action, matching the health-action vocabulary.
type PreflightToolResult struct {
	ID          string          `json:"id"`
	Status      PreflightStatus `json:"status"`
	Reason      PreflightReason `json:"reason,omitempty"`
	Retryable   *bool           `json:"retryable,omitempty"`
	Action      string          `json:"action,omitempty"`
	Detail      string          `json:"detail,omitempty"`
	Remediation string          `json:"remediation,omitempty"`
	// Hash is the tool's current pin ("sha256/v{N}:{hex}") — operator tier,
	// ready results only. Never disclosed to an agent token.
	Hash string `json:"hash,omitempty"`
	// DidYouMean carries up to 3 nearest caller-visible ids on not_found. It
	// never crosses a scope boundary and never names a quarantined server's
	// tools.
	DidYouMean []string `json:"did_you_mean,omitempty"`
}

// PreflightResponse is the 200 body: HTTP status reports whether the CHECK
// executed; the availability verdict lives here.
type PreflightResponse struct {
	Verdict   PreflightVerdict `json:"verdict"`
	CheckedAt time.Time        `json:"checked_at"`
	// WaitedMS is present when wait_ms was requested (0 when the wait
	// semaphore was exhausted and the request resolved immediately).
	WaitedMS *int `json:"waited_ms,omitempty"`
	// Tools are ordered by first occurrence of each unique id in the request.
	Tools []PreflightToolResult `json:"tools"`
}
