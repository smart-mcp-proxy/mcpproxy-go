package config

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"os"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/headerfwd"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/secureenv"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/toollisting"
)

const (
	defaultPort = "127.0.0.1:8080" // Localhost-only binding by default for security

	// DefaultLauncherWaitTimeout is how long mcpproxy waits for a launched
	// HTTP/SSE server's URL when launcher_wait_timeout is unset.
	DefaultLauncherWaitTimeout = 30 * time.Second

	// Routing mode constants (Spec 031)
	RoutingModeRetrieveTools = "retrieve_tools" // Default: BM25 search via retrieve_tools + call_tool_read/write/destructive
	RoutingModeDirect        = "direct"         // All upstream tools exposed directly with serverName__toolName naming
	RoutingModeCodeExecution = "code_execution" // JS orchestration via code_execution tool with tool catalog

	// Tool response mode constants (Spec 085)
	ToolResponseModeFull    = "full"    // Default: today's schema-bearing retrieve_tools entries
	ToolResponseModeCompact = "compact" // Compact signatures + first-sentence descriptions

	// Direct-surface serialization constants (Spec 102). A SEPARATE axis from
	// ToolResponseMode above: that one governs the retrieve_tools surface, this
	// one governs the direct enumeration surface (/mcp/all, and /mcp plus the
	// legacy aliases when routing_mode is "direct"). They are orthogonal, and
	// compact + deferred is a legal combination in which each governs only its
	// own surface (plan.md D1).
	DirectToolResponseModeFull     = "full"     // Default: today's schema-bearing direct entries
	DirectToolResponseModeDeferred = "deferred" // Signature-suffixed descriptions, permissive schema
)

// ResolveRoutingMode resolves a configured routing mode to the one actually
// served, mirroring MCPProxyServer.GetMCPServerForMode: unset — and anything
// unrecognised — falls back to retrieve_tools. Callers that report "the routing
// mode" to an operator must resolve first, or a config holding "" reads as a
// mode nobody can act on.
func ResolveRoutingMode(mode string) string {
	switch mode {
	case RoutingModeDirect, RoutingModeCodeExecution, RoutingModeRetrieveTools:
		return mode
	default:
		return RoutingModeRetrieveTools
	}
}

// Duration is a wrapper around time.Duration that can be marshaled to/from JSON.
// When serialized to JSON, it is represented as a string (e.g., "30s", "5m").
// @swaggertype string
type Duration time.Duration

// MarshalJSON implements json.Marshaler interface
func (d Duration) MarshalJSON() ([]byte, error) {
	return json.Marshal(time.Duration(d).String())
}

// UnmarshalJSON implements json.Unmarshaler interface
func (d *Duration) UnmarshalJSON(data []byte) error {
	var s string
	if err := json.Unmarshal(data, &s); err != nil {
		return err
	}

	parsed, err := time.ParseDuration(s)
	if err != nil {
		return fmt.Errorf("invalid duration format: %w", err)
	}

	*d = Duration(parsed)
	return nil
}

// Duration returns the underlying time.Duration
func (d Duration) Duration() time.Duration {
	return time.Duration(d)
}

// Built-in defaults for the discovery/health-check loops (spec 074). They live
// here (not in DefaultConfig) so an unset key resolves to the historical
// behaviour and existing configs are unchanged (SC-005).
const (
	defaultHealthCheckInterval   = 30 * time.Second
	defaultToolDiscoveryInterval = 5 * time.Minute
	// defaultInitTimeout is the deadline applied to a stdio/HTTP upstream's MCP
	// `initialize` handshake when no per-server or global override is set
	// (MCP-3322 / GH #760). It preserves the historical ~30s behaviour.
	defaultInitTimeout = 30 * time.Second
	// Wake budget for reconnect_on_use: the first call on a sleeping server is
	// held until the upstream answers. Unset (or an explicit 0) resolves to
	// 60s, so a typo cannot remove the wait entirely. The validation window is
	// independent of the idle-sleep interval bounds.
	defaultWakeTimeout = 60 * time.Second
	minWakeTimeout     = time.Second
	maxWakeTimeout     = 5 * time.Minute

	// Idle-sleep defaults (issue #2098). They
	// live in the resolvers, not in DefaultConfig, because REST write paths
	// decode zero-valued Config documents that never see the constructor.
	// An UNSET key resolves to idle sleep ON, adaptive, 15m and [15m, 2h];
	// an explicit pointer to 0 still disables that scope.
	idleSleepModeFixed      = "fixed"
	idleSleepModeAdaptive   = "adaptive"
	defaultIdleSleepTimeout = 15 * time.Minute
	defaultIdleSleepMin     = 15 * time.Minute
	defaultIdleSleepMax     = 2 * time.Hour
	// Validation bounds are independent of the defaults: a user may still
	// choose any interval in {0} ∪ [1m, 24h] even though unset resolves to
	// 15m/2h.
	minIdleSleepInterval = time.Minute
	maxIdleSleepInterval = 24 * time.Hour
	maxIdleWarmWindows   = 8

	// Built-in defaults for the HTTP server's request deadlines (GH #965).
	// Like the intervals above they live here (not in DefaultConfig) so an
	// unset key resolves to the built-in behaviour and existing configs are
	// unchanged.
	defaultHTTPReadTimeout = 120 * time.Second
	// defaultHTTPWriteTimeout stays at 120s (GH #965). A write deadline is a
	// wall-clock cap on the ENTIRE response counted from the moment the request
	// headers were read, so it must NOT apply to long tool calls or event
	// streams — but it is real slow-reader protection for everything else, and
	// dropping it globally would strip that protection from REST, Web UI and
	// health endpoints on non-loopback deployments.
	//
	// The streaming routes are exempted per-request instead: the MCP endpoints
	// (/mcp*, plus the legacy /v1/tool_code and /v1/tool-code aliases) and the
	// SSE /events stream clear their own write deadline via
	// http.ResponseController, so this default never truncates them. Setting the
	// key to "0s" still disables the deadline globally.
	defaultHTTPWriteTimeout = 120 * time.Second
	defaultHTTPIdleTimeout  = 180 * time.Second
)

// resolveHTTPTimeout applies the tri-state contract shared by the three HTTP
// server deadlines (GH #965): nil = the built-in default, a pointer to 0 =
// DISABLED (net/http's zero value means "no deadline" — except IdleTimeout,
// where net/http falls back to ReadTimeout; see ResolveHTTPIdleTimeout), a
// positive value = that
// value. A negative value falls back to the default — validation rejects those
// anyway, this only keeps a hand-edited file from producing a nonsense deadline.
//
// Note the deliberate asymmetry with ResolveInitTimeout, where 0 maps back to
// the default: a connect handshake must always have a ceiling, whereas "no
// response deadline at all" is a legitimate HTTP setting an operator may want.
func resolveHTTPTimeout(v *Duration, def time.Duration) time.Duration {
	if v == nil {
		return def
	}
	if d := v.Duration(); d >= 0 {
		return d
	}
	return def
}

// ResolveHTTPReadTimeout resolves http.Server.ReadTimeout: unset → 120s,
// 0 → disabled, positive → that value (GH #965).
func (c *Config) ResolveHTTPReadTimeout() time.Duration {
	return resolveHTTPTimeout(c.HTTPReadTimeout, defaultHTTPReadTimeout)
}

// ResolveHTTPWriteTimeout resolves http.Server.WriteTimeout: unset → 120s,
// 0 → disabled, positive → that value (GH #965). Streaming routes (MCP + SSE
// /events) clear the resulting deadline per-request, so this value only
// governs non-streaming endpoints — see defaultHTTPWriteTimeout.
func (c *Config) ResolveHTTPWriteTimeout() time.Duration {
	return resolveHTTPTimeout(c.HTTPWriteTimeout, defaultHTTPWriteTimeout)
}

// ResolveHTTPIdleTimeout resolves http.Server.IdleTimeout: unset → 180s,
// 0 → no idle deadline of its own, positive → that value (GH #965). NOTE:
// net/http falls back to ReadTimeout when IdleTimeout is zero, so an explicit
// "0s" here fully disables the idle deadline only when http_read_timeout is
// also 0 — otherwise idle connections are reaped after the read timeout.
func (c *Config) ResolveHTTPIdleTimeout() time.Duration {
	return resolveHTTPTimeout(c.HTTPIdleTimeout, defaultHTTPIdleTimeout)
}

// resolveInterval applies the per-server → global → default precedence for an
// optional *Duration. A non-nil pointer wins at each level, including a pointer
// to 0 ("disabled"). Returns the resolved duration; a value <= 0 means the
// caller should disable the corresponding loop.
func resolveInterval(server, global *Duration, def time.Duration) time.Duration {
	if server != nil {
		return server.Duration()
	}
	if global != nil {
		return global.Duration()
	}
	return def
}

// ResolveHealthCheckInterval resolves the effective health-check probe interval
// for a server: per-server override → global → 30s default. A resolved value
// <= 0 disables the periodic probe for that server (spec 074, FR-006).
func (c *Config) ResolveHealthCheckInterval(sc *ServerConfig) time.Duration {
	var server *Duration
	if sc != nil {
		server = sc.HealthCheckInterval
	}
	return resolveInterval(server, c.HealthCheckInterval, defaultHealthCheckInterval)
}

// ResolveToolDiscoveryInterval resolves the effective tool-discovery sweep
// interval: per-server override → global → 5m default. A resolved value <= 0
// disables the periodic sweep (connect-time + reactive list_changed discovery
// still run). The periodic index rebuild is global; pass nil for the sweep.
func (c *Config) ResolveToolDiscoveryInterval(sc *ServerConfig) time.Duration {
	var server *Duration
	if sc != nil {
		server = sc.ToolDiscoveryInterval
	}
	return resolveInterval(server, c.ToolDiscoveryInterval, defaultToolDiscoveryInterval)
}

// ResolveInitTimeout resolves the effective MCP `initialize` handshake deadline
// for a server: per-server override → global → 30s default (MCP-3322 / GH #760).
// Unlike the discovery intervals, a resolved value <= 0 maps to the default
// rather than "disabled" — a zero/negative connect deadline would let a stuck
// upstream hang the connect path forever, so we always keep a real ceiling.
func (c *Config) ResolveInitTimeout(sc *ServerConfig) time.Duration {
	var server *Duration
	if sc != nil {
		server = sc.InitTimeout
	}
	resolved := resolveInterval(server, c.InitTimeout, defaultInitTimeout)
	if resolved <= 0 {
		return defaultInitTimeout
	}
	return resolved
}

// ResolveWakeTimeout resolves how long the first call waits for a sleeping
// server to reconnect: per-server override → global → 60s default. Like
// ResolveInitTimeout (and unlike the sleep timers), a resolved value <= 0 maps
// back to the default: a wake budget must always have a real ceiling.
func (c *Config) ResolveWakeTimeout(sc *ServerConfig) time.Duration {
	var server *Duration
	if sc != nil {
		server = sc.WakeTimeout
	}
	resolved := resolveInterval(server, c.WakeTimeout, defaultWakeTimeout)
	if resolved <= 0 {
		return defaultWakeTimeout
	}
	return resolved
}

// ResolveIdleSleepTimeout resolves the idle-sleep timeout: a non-nil
// per-server pointer wins (including a pointer to 0, which disables sleep for
// that server), else the global pointer, else the built-in 15m default.
func (c *Config) ResolveIdleSleepTimeout(sc *ServerConfig) time.Duration {
	var server *Duration
	if sc != nil {
		server = sc.IdleSleepTimeout
	}
	return resolveInterval(server, c.IdleSleepTimeout, defaultIdleSleepTimeout)
}

// ResolveMaxLifetime resolves the independent age-based recycle timer with the
// same tri-state precedence as ResolveIdleSleepTimeout: per-server → global →
// 0 (off).
func (c *Config) ResolveMaxLifetime(sc *ServerConfig) time.Duration {
	var server *Duration
	if sc != nil {
		server = sc.MaxLifetime
	}
	return resolveInterval(server, c.MaxLifetime, 0)
}

// ResolveIdleSleepMode resolves fixed|adaptive. A non-empty per-server value
// wins, else the global value, else "adaptive". An explicit per-server
// IdleSleepTimeout forces fixed semantics even when adaptive mode is
// configured: the user asked for that exact timeout, so adaptive bounds
// and counters must not override it.
func (c *Config) ResolveIdleSleepMode(sc *ServerConfig) string {
	if sc != nil && sc.IdleSleepTimeout != nil {
		return idleSleepModeFixed
	}
	if sc != nil && sc.IdleSleepMode != "" {
		return sc.IdleSleepMode
	}
	if c.IdleSleepMode != "" {
		return c.IdleSleepMode
	}
	return idleSleepModeAdaptive
}

// ResolveIdleSleepBounds resolves the adaptive-mode clamp [min, max]:
// per-server non-nil pointers win, else global, else 15m/2h. These bounds are
// advisory in fixed mode; an explicit per-server IdleSleepTimeout forces fixed
// semantics (see ResolveIdleSleepMode).
func (c *Config) ResolveIdleSleepBounds(sc *ServerConfig) (min, max time.Duration) {
	min, max = defaultIdleSleepMin, defaultIdleSleepMax
	if c.IdleSleepMin != nil {
		min = c.IdleSleepMin.Duration()
	}
	if c.IdleSleepMax != nil {
		max = c.IdleSleepMax.Duration()
	}
	if sc != nil {
		if sc.IdleSleepMin != nil {
			min = sc.IdleSleepMin.Duration()
		}
		if sc.IdleSleepMax != nil {
			max = sc.IdleSleepMax.Duration()
		}
	}
	return min, max
}

// isValidToonOutput reports whether s is an acceptable toon_output value
// (spec 084, FR-001). Empty is valid: it means "off" at the top level and
// "inherit global" per-server. The enum is duplicated from toonenc.Mode by
// design — internal/config must not import internal/toonenc (finding 4).
func isValidToonOutput(s string) bool {
	switch s {
	case "", "off", "adaptive", "always":
		return true
	default:
		return false
	}
}

// ResolveToonOutput resolves the effective toon_output mode for a server
// (spec 084, FR-001): per-server non-empty value > global non-empty value >
// "off". It deliberately returns a raw string, NOT a toonenc.Mode —
// internal/config is imported almost everywhere and must not depend on
// internal/toonenc; callers parse the string via toonenc.ParseMode at the
// server/bench boundary.
func (c *Config) ResolveToonOutput(sc *ServerConfig) string {
	if sc != nil && sc.ToonOutput != "" {
		return sc.ToonOutput
	}
	if c.ToonOutput != "" {
		return c.ToonOutput
	}
	return "off"
}

// Config represents the main configuration structure
// IdleWarmWindow is one adaptive-mode warm window. Start and
// End are 24-hour "HH:MM" wall-clock times in Timezone; End must be later than
// Start (overnight windows are not supported).
type IdleWarmWindow struct {
	Start    string `json:"start" mapstructure:"start"`
	End      string `json:"end" mapstructure:"end"`
	Timezone string `json:"timezone" mapstructure:"timezone"`
}

type Config struct {
	Listen       string `json:"listen" mapstructure:"listen"`                         // Address the HTTP API, Web UI and /mcp listen on. ":8080" listens on every interface; 127.0.0.1 keeps it local
	TrayEndpoint string `json:"tray_endpoint,omitempty" mapstructure:"tray-endpoint"` // Tray endpoint override (unix:// or npipe://)
	EnableSocket bool   `json:"enable_socket" mapstructure:"enable-socket"`           // Enable Unix socket/named pipe for local IPC (default: true)
	DataDir      string `json:"data_dir" mapstructure:"data-dir"`                     // Directory for the database, search index and certificates. Empty means ~/.mcpproxy
	// SecretFileDirs lists absolute directories where ${file:} references may
	// be resolved. Absent (nil) uses platform defaults; an explicit empty array
	// disables file references; exactly ["*"] allows any path (compatibility mode).
	SecretFileDirs *SecretFileDirs `json:"secret_file_dirs,omitempty" mapstructure:"secret-file-dirs"`
	// loadConfigPath is the path LoadFromFile read; used for policy checks during
	// validation (not serialized).
	loadConfigPath string `json:"-"`
	// Deprecated: EnableTray is unused and has no runtime effect. Kept for backward compatibility.
	EnableTray  bool            `json:"enable_tray,omitempty" mapstructure:"tray"`
	DebugSearch bool            `json:"debug_search" mapstructure:"debug-search"` // Debug logging for tool search
	Servers     []*ServerConfig `json:"mcpServers" mapstructure:"servers"`        // The upstream MCP servers
	// Profiles are optional named, server-scoped views exposed at /mcp/p/<name>
	// (Spec 057). Absent/empty is fully supported — /mcp is unchanged and configs
	// without this key serialize byte-identically (SC-004).
	Profiles []ProfileConfig `json:"profiles,omitempty" mapstructure:"profiles"`
	// Services are long-running helper processes mcpproxy keeps running for
	// the servers that need them (see ServiceConfig). Absent means none.
	Services []ServiceConfig `json:"services,omitempty" mapstructure:"services"`
	// AnonymousProfile confines every caller whose request authenticates as
	// credential kind "anonymous" (no credential, or an unrecognised
	// non-agent token accepted by the require_mcp_auth:false back-compat
	// branch) to the named profile (Spec 108 FR-008). Empty (default) means
	// unconfined, legacy anonymous behaviour. A name that does not match any
	// configured profile resolves anonymous callers to deny-all and is
	// reported as a validation warning (data-model.md §1).
	AnonymousProfile string `json:"anonymous_profile,omitempty" mapstructure:"anonymous-profile"`
	// Deprecated: TopK is superseded by ToolsLimit and has no runtime effect. Kept for backward compatibility.
	TopK              int      `json:"top_k,omitempty" mapstructure:"top-k"`
	ToolsLimit        int      `json:"tools_limit" mapstructure:"tools-limit"`                                  // Maximum number of tools retrieve_tools returns per request (1-1000)
	ToolResponseLimit int      `json:"tool_response_limit" mapstructure:"tool-response-limit"`                  // Maximum characters of a tool response (0 = unlimited); a longer one is truncated with a read_cache handle
	CallToolTimeout   Duration `json:"call_tool_timeout" mapstructure:"call-tool-timeout" swaggertype:"string"` // How long a tool call may run
	// MaxResultSizeChars is advertised on every tool as
	// `_meta.anthropic/maxResultSizeChars`; it raises Claude Code's
	// inline-response ceiling from 50k to up to 500k chars. Omit the key for
	// the 500000 default; set it to 0 to disable the annotation.
	MaxResultSizeChars *int `json:"max_result_size_chars,omitempty" mapstructure:"max-result-size-chars"`

	// Concurrency limits (spec 093, GH #955). Scope (a) of FR-020: the GLOBAL
	// AGGREGATE limiter — one proxy-wide cap on concurrently running upstream
	// tool calls, with its own bounded wait queue. Tri-state pointers: absent =
	// the limiter does not exist (default, zero behavior change); an explicit 0
	// max also disables it; positive = that cap. This scope is NEVER a
	// per-server inheritance source — per-server values come from
	// ServerConcurrencyDefaults / the per-server overrides — but a server's
	// effective concurrency is bounded by BOTH its own limiter and this one.
	// Resolved by ResolveGlobalConcurrency; hot-reloadable; overridable via
	// MCPPROXY_MAX_CONCURRENT_REQUESTS / _QUEUE_SIZE / _QUEUE_TIMEOUT (FR-022).
	MaxConcurrentRequests *int      `json:"max_concurrent_requests,omitempty" mapstructure:"max-concurrent-requests"`
	QueueSize             *int      `json:"queue_size,omitempty" mapstructure:"queue-size"` // How many calls may wait for a slot of max_concurrent_requests; 0 sheds a call that arrives at the cap
	QueueTimeout          *Duration `json:"queue_timeout,omitempty" mapstructure:"queue-timeout" swaggertype:"string"`

	// AgentTokenRateLimit caps how many upstream tool calls ONE agent token may
	// make: PerMinute on average, Burst at once (issue #1699). Every token is
	// counted separately, and a token's own rate_limit (set when it is created)
	// replaces this default for that token. Only agent-token callers are
	// limited; the admin API key, the unix socket and an unauthenticated /mcp
	// caller are not. Absent or per_minute 0 = no limit (default, zero behavior
	// change). The counters are in memory: a restart gives every token a full
	// allowance again. Hot-reloadable. File/API-configured only, no env scheme.
	AgentTokenRateLimit *AgentTokenRateLimit `json:"agent_token_rate_limit,omitempty" mapstructure:"agent-token-rate-limit"`

	// ServerConcurrencyDefaults is scope (b) of FR-020: the blanket per-server
	// default set inherited by every server that does not override a setting.
	// Absent (the default) = no per-server limiting unless a server configures
	// it explicitly. File/API-configured only — no env scheme (FR-022).
	ServerConcurrencyDefaults *ConcurrencyDefaults `json:"server_concurrency_defaults,omitempty" mapstructure:"server-concurrency-defaults"`

	// ToonOutput selects the TOON encoding mode for call_tool_* result text
	// blocks (spec 084): "off" (default — responses byte-identical to
	// pre-feature behavior), "adaptive" (encode only tabular-uniform payloads
	// that beat compact JSON by ToonMinSavingsPct), or "always"
	// (benchmark/debug only — encodes every JSON-parseable block and can
	// INCREASE token cost). Per-server override: ServerConfig.ToonOutput.
	// Resolved by ResolveToonOutput; hot-reloadable.
	ToonOutput string `json:"toon_output,omitempty" mapstructure:"toon-output"`
	// ToonMinSavingsPct is the minimum byte-savings percentage (validated
	// 1-90; 0/unset → 15) the complete TOON emission (marker + hint + body)
	// must achieve over the exact passthrough emission for adaptive mode to
	// encode a block. Byte savings approximate token savings for the tabular
	// payload class; the spec-083 profiler reports true token deltas.
	// Global-only (no per-server override, FR-001).
	ToonMinSavingsPct int `json:"toon_min_savings_pct,omitempty" mapstructure:"toon-min-savings-pct"`

	// Discovery & health-check cadence (spec 074, #608). Both are *Duration
	// tri-state pointers: nil = inherit the built-in default; a pointer to 0s =
	// the loop is disabled; a positive value = that interval. Defaults live only
	// in the resolvers (ResolveHealthCheckInterval / ResolveToolDiscoveryInterval)
	// so an unset key behaves exactly as before this feature (SC-005). Validated
	// in Validate(): health-check ∈ {0} ∪ [5s,1h]; tool-discovery ∈ {0} ∪ [30s,24h].
	HealthCheckInterval   *Duration `json:"health_check_interval,omitempty" mapstructure:"health-check-interval" swaggertype:"string"`
	ToolDiscoveryInterval *Duration `json:"tool_discovery_interval,omitempty" mapstructure:"tool-discovery-interval" swaggertype:"string"`

	// Idle sleep (issue #2098). All *Duration
	// keys are tri-state: nil = inherit, pointer to 0 = explicitly disabled,
	// positive = that interval. Validated to {0} ∪ [1m, 24h]. Per-server
	// overrides use the same JSON key names and resolve via the Resolve* helpers:
	// unset idle_sleep_timeout = 15m, unset mode = adaptive, unset bounds =
	// 15m/2h, unset max_lifetime = 0 (off). Explicit 0 always wins.
	// IdleSleepTimeout stops an idle upstream after the resolved interval;
	// MaxLifetime is an independent age-based recycle timer.
	IdleSleepTimeout *Duration `json:"idle_sleep_timeout,omitempty" mapstructure:"idle-sleep-timeout" swaggertype:"string"`
	MaxLifetime      *Duration `json:"max_lifetime,omitempty" mapstructure:"max-lifetime" swaggertype:"string"`
	// IdleSleepMode is adaptive (default) or fixed. Adaptive mode uses bounded
	// counters and the min/max/warm-window settings below; an explicit
	// per-server IdleSleepTimeout always forces fixed semantics.
	IdleSleepMode string `json:"idle_sleep_mode,omitempty" mapstructure:"idle-sleep-mode"`
	// IdleSleepMin and IdleSleepMax bound the adaptive timeout; unset means
	// 15m and 2h respectively.
	IdleSleepMin *Duration `json:"idle_sleep_min,omitempty" mapstructure:"idle-sleep-min" swaggertype:"string"`
	IdleSleepMax *Duration `json:"idle_sleep_max,omitempty" mapstructure:"idle-sleep-max" swaggertype:"string"`
	// IdleSleepWarmWindows lists clock windows during which adaptive mode uses
	// the maximum timeout. At most 8 entries.
	IdleSleepWarmWindows []IdleWarmWindow `json:"idle_sleep_warm_windows,omitempty" mapstructure:"idle-sleep-warm-windows"`

	// InitTimeout is the global default deadline for an upstream's MCP
	// `initialize` handshake (MCP-3322 / GH #760). *Duration tri-state: nil =
	// inherit the built-in 30s default; a positive value = that deadline. A
	// per-server InitTimeout overrides this. Resolved by ResolveInitTimeout;
	// validated to {0} ∪ [1s, 30m] in Validate(). Servers doing legitimate
	// first-run warmup (cache/index build) before answering `initialize` can
	// raise this so they are not killed mid-startup.
	InitTimeout *Duration `json:"init_timeout,omitempty" mapstructure:"init-timeout" swaggertype:"string"`

	// WakeTimeout bounds the synchronous reconnect-on-use that wakes a sleeping
	// server on the first tool/prompt call. *Duration tri-state: nil = inherit
	// the 60s default; 0s also resolves to that default (no way to disable the
	// wait by typo); a positive value is that budget. Validated to [1s, 5m].
	// Resolved by ResolveWakeTimeout; changing it never forces a reconnect.
	WakeTimeout *Duration `json:"wake_timeout,omitempty" mapstructure:"wake-timeout" swaggertype:"string"`

	// HTTP server request deadlines (GH #965). *Duration tri-state: nil =
	// inherit the built-in default; a pointer to 0s = DISABLED (no deadline —
	// with the idle-timeout caveat noted on HTTPIdleTimeout); a positive value
	// = that deadline. Validated to {0} ∪ [1s, 24h].
	//
	// Unlike init_timeout, an explicit 0 here is a SUPPORTED value, not a
	// synonym for the default: net/http treats a zero deadline as "no timeout".
	// Long-running tool calls and the SSE /events stream do not need that
	// escape hatch, though — the MCP endpoints (/mcp*, plus the legacy
	// /v1/tool_code and /v1/tool-code aliases) and /events clear their own
	// per-request write deadline via http.ResponseController, so the write
	// default only governs non-streaming endpoints (REST, Web UI, health).
	//
	// These are baked into http.Server at bind time, so changing any of them
	// REQUIRES A RESTART (DetectConfigChanges reports it as such). Resolved by
	// ResolveHTTPReadTimeout / ResolveHTTPWriteTimeout / ResolveHTTPIdleTimeout.
	// Note that call_tool_timeout separately caps tool execution (default 2m):
	// raise it too when allowing tool calls longer than two minutes.

	// HTTPReadTimeout caps how long reading a whole request (headers + body)
	// may take. Unset = 120s; "0s" disables it. Requires a restart.
	HTTPReadTimeout *Duration `json:"http_read_timeout,omitempty" mapstructure:"http-read-timeout" swaggertype:"string"`
	// HTTPWriteTimeout caps how long producing a whole response may take on
	// non-streaming endpoints (REST, Web UI, health). Unset = 120s; "0s"
	// disables it globally. MCP and SSE /events routes are exempt by design.
	HTTPWriteTimeout *Duration `json:"http_write_timeout,omitempty" mapstructure:"http-write-timeout" swaggertype:"string"`
	// HTTPIdleTimeout caps how long an idle keep-alive connection is kept open.
	// Unset = 180s. "0s" removes the dedicated idle deadline, but net/http then
	// falls back to ReadTimeout — idle is fully unbounded only when
	// http_read_timeout is also "0s". Requires a restart.
	HTTPIdleTimeout *Duration `json:"http_idle_timeout,omitempty" mapstructure:"http-idle-timeout" swaggertype:"string"`

	// Environment configuration for secure variable filtering
	Environment *secureenv.EnvConfig `json:"environment,omitempty" mapstructure:"environment"`

	// ForwardProxyEnv opts in to forwarding the ambient HTTP(S)/ALL/NO/FTP proxy
	// environment variables to spawned stdio upstream servers (MCP-2769). OFF by
	// default: proxy URLs commonly embed credentials (http://user:pass@proxy), so
	// forwarding them to every upstream is a credential-leak risk. When enabled,
	// values are forwarded with their userinfo (credentials) redacted.
	ForwardProxyEnv bool `json:"forward_proxy_env,omitempty" mapstructure:"forward-proxy-env"`

	// Logging configuration
	Logging *LogConfig `json:"logging,omitempty" mapstructure:"logging"`

	// Security settings
	APIKey         string `json:"api_key,omitempty" mapstructure:"api-key"`         // API key for REST API authentication
	RequireMCPAuth bool   `json:"require_mcp_auth" mapstructure:"require-mcp-auth"` // Require authentication on /mcp endpoint (default: false)
	// OAuthTokenEncryptionKey seals the upstream OAuth tokens stored in
	// config.db (Spec 123). Empty (the default) leaves them as plain JSON. It
	// takes a secret reference (${file:/abs/path}, ${env:NAME},
	// ${keyring:NAME}) or a literal standard-base64 32-byte key; the
	// MCPPROXY_OAUTH_TOKEN_ENCRYPTION_KEY[_FILE] variables override it. The key
	// is resolved only where config.db is opened (ResolveOAuthTokenKey), never
	// stored on Config, and is restart-gated, so every save writes the field
	// as configured.
	OAuthTokenEncryptionKey string `json:"oauth_token_encryption_key,omitempty" mapstructure:"oauth_token_encryption_key"`
	// MCPRejectQueryAPIKey makes every MCP endpoint (/mcp*) refuse a request that
	// carries a ?apikey= query parameter, with a 401, instead of honouring it. A credential in a URL ends up in access logs,
	// proxy logs and browser history; MCP clients can send Authorization:
	// Bearer or X-API-Key instead. Default false (the query form keeps
	// working, for clients that can only configure a URL). It covers only the
	// MCP endpoints: the Web UI and its SSE stream (/events) still use the
	// query form. Live, no restart needed.
	MCPRejectQueryAPIKey bool `json:"mcp_reject_query_apikey,omitempty" mapstructure:"mcp-reject-query-apikey"`
	// MCPOAuthEnabled turns on browser login (OAuth 2.1 + PKCE) for MCP
	// clients on the loopback listener (Spec 132). Experimental, default false:
	// with it off nothing changes. Env override MCPPROXY_MCP_OAUTH_ENABLED is
	// process-only and never persisted. Live, no restart needed.
	MCPOAuthEnabled bool `json:"mcp_oauth_enabled,omitempty" mapstructure:"mcp-oauth-enabled"`
	// RemoteOAuth is Spec 145 remote mode: browser login through a tunnel the
	// user runs, on the existing listener. Off by default; requires
	// MCPOAuthEnabled; personal edition only. Live, no restart needed.
	RemoteOAuth *RemoteOAuthConfig `json:"remote_oauth,omitempty" mapstructure:"remote-oauth"`
	// TrustedHosts lists non-loopback Host header values accepted on loopback
	// listeners (GH #898). DNS-rebinding protection rejects requests whose Host
	// header is not a loopback address when mcpproxy listens on loopback; a
	// reverse proxy (nginx → 127.0.0.1) forwarding the public domain in Host
	// trips it. Entries are hostnames, case-insensitive; an entry without a
	// port matches any port, with a port it must match exactly; a leading dot
	// (".example.com") is a subdomain wildcard. The single entry "*" disables
	// Host and Origin validation entirely. The same list also validates the
	// Origin header when present (MCP spec DNS-rebinding defense). Empty
	// (default) keeps full protection. Env override: MCPPROXY_TRUSTED_HOSTS
	// (comma-separated).
	TrustedHosts []string `json:"trusted_hosts,omitempty" mapstructure:"trusted-hosts"`
	// TrustedProxies lists the CIDRs or IP addresses whose X-Forwarded-For /
	// X-Real-IP / X-Forwarded-Proto / X-Forwarded-Host headers are believed
	// (Spec 107 FR-027). Empty (default) trusts nobody. Edition-neutral, live
	// (hot-reloadable). Env override: MCPPROXY_TRUSTED_PROXIES (comma-separated).
	// The one reader is ForwardedHeaders; validation is validateTrustedProxies.
	TrustedProxies []string `json:"trusted_proxies,omitempty" mapstructure:"trusted-proxies"`

	// ForwardClientHeaders is the global switch for client header forwarding
	// (Spec 112): copying allowlisted headers from the inbound /mcp request into
	// the upstream tools/call request. nil (absent) means enabled; because every
	// per-server forward_headers allowlist is empty by default, the default
	// forwards nothing. false disables forwarding for every server. Read via
	// IsClientHeaderForwardingEnabled(); MCPPROXY_FORWARD_CLIENT_HEADERS
	// overrides it for the process. Distinct from ForwardedHeaders/trusted_proxies
	// (Spec 107), which trusts inbound X-Forwarded-*.
	ForwardClientHeaders *bool `json:"forward_client_headers,omitempty" mapstructure:"forward-client-headers"`
	// AuditLog configures the Spec 107 edition-neutral audit sink
	// (internal/audit). nil means "use the per-edition/per-transport
	// default" (EffectiveAuditLog); restart-pinned (bound at sink
	// construction). See audit_log.go.
	AuditLog          *AuditLogConfig `json:"audit_log,omitempty" mapstructure:"audit-log"`
	ReadOnlyMode      bool            `json:"read_only_mode" mapstructure:"read-only-mode"`           // Prevent all configuration changes
	DisableManagement bool            `json:"disable_management" mapstructure:"disable-management"`   // Disable server management operations (restart, enable, disable)
	AllowServerAdd    bool            `json:"allow_server_add" mapstructure:"allow-server-add"`       // Allow adding servers through the API and tools
	AllowServerRemove bool            `json:"allow_server_remove" mapstructure:"allow-server-remove"` // Allow removing servers through the API and tools

	// Internal field to track if API key was explicitly set in config
	apiKeyExplicitlySet bool `json:"-"`

	// profileWarnings holds non-fatal Spec 057 profile diagnostics (unknown /
	// empty servers) captured during Validate(), for the boot path to log.
	profileWarnings []string `json:"-"`

	// loadDiagnostics holds the non-fatal Spec 107 findings the server-build
	// loader recorded while normalising the raw document (removed keys /
	// modes dropped, deprecated keys retained), for LogLoadDiagnostics to
	// emit once a logger exists. See load_diagnostics.go.
	loadDiagnostics []LoadDiagnostic `json:"-"`

	// Prompts settings
	EnablePrompts bool `json:"enable_prompts" mapstructure:"enable-prompts"` // Enable the built-in prompts and advertise the MCP prompts capability

	// AggregateUpstreamPrompts, when true, aggregates every connected upstream
	// server's advertised MCP prompts into mcpproxy's own prompts/list
	// (exposed as "<server>__<prompt>"). OFF by default: users are safe by
	// default and opt in deliberately. EnablePrompts still governs the built-in
	// prompts + the prompts capability; this flag gates ONLY the upstream
	// aggregation performed by RefreshPrompts. Hot-reloadable.
	AggregateUpstreamPrompts bool `json:"aggregate_upstream_prompts" mapstructure:"aggregate-upstream-prompts"`

	// AggregateUpstreamResources, when true, aggregates every eligible upstream
	// server's MCP resources and resource templates into mcpproxy's own
	// resources/list and resources/templates/list under
	// "mcpproxy://upstream/<server>/<uri>" addresses, and proxies
	// resources/read (Spec 139). OFF by default. Hot-reloadable.
	AggregateUpstreamResources bool `json:"aggregate_upstream_resources" mapstructure:"aggregate-upstream-resources"`

	// EnableSkills, when true, makes mcpproxy read the skills that upstream
	// servers expose through the MCP skills extension and offer the approved
	// ones to agents. ON by default (a config that omits the key has it on);
	// false turns it off. Unlike EnablePrompts this is hot-reloadable. No CLI
	// flag, no environment variable.
	EnableSkills bool `json:"enable_skills" mapstructure:"enable-skills"`

	// EnableClientFeatures is the kill switch for the per-server
	// client_features (#1964-#1966). nil (default) leaves them in effect; false
	// declares none of them to any upstream. Read when an upstream connects, so
	// a change needs a restart. Resolved by ClientFeaturesFor.
	EnableClientFeatures *bool `json:"enable_client_features,omitempty" mapstructure:"enable-client-features"`

	// Repository detection settings
	CheckServerRepo bool `json:"check_server_repo" mapstructure:"check-server-repo"` // Detect each server's package repository to show install commands

	// Docker isolation settings
	DockerIsolation *DockerIsolationConfig `json:"docker_isolation,omitempty" mapstructure:"docker-isolation"`

	// Docker recovery settings
	DockerRecovery *DockerRecoveryConfig `json:"docker_recovery,omitempty" mapstructure:"docker-recovery"`

	// Registries configuration for MCP server discovery
	Registries []RegistryEntry `json:"registries,omitempty" mapstructure:"registries"`

	// RegistriesLocked is an enterprise stub knob (MCP-866): when true, runtime
	// additions of custom registries (e.g. `registry add-source`, the REST/MCP
	// add-source surface) are rejected so an administrator can pin the discovery
	// sources. Built-in defaults are unaffected. Documented but otherwise inert
	// beyond the add-source rejection.
	RegistriesLocked bool `json:"registries_locked,omitempty" mapstructure:"registries-locked"`

	// AllowPrivateRegistryFetch opts out of the registry SSRF guard (MCP-1076,
	// CWE-918). By default (false) registry fetches refuse any host that is — or
	// resolves to — a non-routable address (loopback, RFC1918/CGNAT private,
	// link-local incl. the 169.254.169.254 cloud-metadata endpoint), so a
	// malicious or typo'd registry source cannot turn the daemon into a
	// request-forgery vector against internal services.
	//
	// This opt-out is BLANKET (all-or-nothing): setting it true disables the
	// guard for EVERY non-routable range at once — loopback, RFC1918/CGNAT
	// private, link-local AND the 169.254.169.254 cloud-metadata endpoint. There
	// is no way to allow only loopback; enabling it for a localhost dev registry
	// also re-opens the cloud-metadata SSRF vector. Set true ONLY when you
	// intentionally run a trusted registry mirror on an internal/private address,
	// ideally on a host with no cloud-metadata exposure. The change takes effect
	// only on daemon (re)start or config reload.
	AllowPrivateRegistryFetch bool `json:"allow_private_registry_fetch,omitempty" mapstructure:"allow-private-registry-fetch"`

	// Deprecated: Features flags are unused and have no runtime effect. Kept for backward compatibility.
	Features *FeatureFlags `json:"features,omitempty" mapstructure:"features"`

	// TLS configuration
	TLS *TLSConfig `json:"tls,omitempty" mapstructure:"tls"`

	// Tokenizer configuration for token counting
	Tokenizer *TokenizerConfig `json:"tokenizer,omitempty" mapstructure:"tokenizer"`

	// Code execution settings
	EnableCodeExecution       bool `json:"enable_code_execution" mapstructure:"enable-code-execution"`                           // Enable JavaScript code execution tool (default: true since v0.66.0)
	CodeExecutionTimeoutMs    int  `json:"code_execution_timeout_ms,omitempty" mapstructure:"code-execution-timeout-ms"`         // Timeout in milliseconds (default: 120000, max: 600000)
	CodeExecutionMaxToolCalls int  `json:"code_execution_max_tool_calls,omitempty" mapstructure:"code-execution-max-tool-calls"` // Max tool calls per execution (0 = unlimited, default: 0)
	CodeExecutionPoolSize     int  `json:"code_execution_pool_size,omitempty" mapstructure:"code-execution-pool-size"`           // JavaScript runtime pool size (default: 10)
	CodeExecutionMaxParallel  int  `json:"code_execution_max_parallel,omitempty" mapstructure:"code-execution-max-parallel"`     // Default concurrency for call_tools() batches (1-32, default: 8)

	// ToolResponseSessionRiskWarning controls whether the prose `warning` field
	// is included in the `session_risk` object returned by `retrieve_tools`.
	// The structured fields (level, lethal_trifecta, has_open_world_tools, etc.)
	// are always included. Default: false (quiet for LLM clients) — see issue #406.
	// Most tools lack annotations, so the MCP-spec defaults treat them as fully
	// permissive across all three risk axes, which makes the prose warning fire
	// on almost every call and wastes tokens.
	ToolResponseSessionRiskWarning bool `json:"tool_response_session_risk_warning,omitempty" mapstructure:"tool-response-session-risk-warning"`

	// Health status settings
	OAuthExpiryWarningHours float64 `json:"oauth_expiry_warning_hours,omitempty" mapstructure:"oauth-expiry-warning-hours"` // Hours before token expiry to show degraded status (default: 1.0)

	// Activity logging settings (RFC-003)
	ActivityRetentionDays int `json:"activity_retention_days,omitempty" mapstructure:"activity-retention-days"` // Max age before pruning (default: 90)
	ActivityMaxRecords    int `json:"activity_max_records,omitempty" mapstructure:"activity-max-records"`       // Max records before pruning (default: 400000)
	// SessionRetentionDays is how long a work session is listed and kept whole
	// in the activity log (Spec 124, default 7). Read at start.
	SessionRetentionDays int `json:"session_retention_days,omitempty" mapstructure:"session-retention-days"`
	// ActivityMaxSizeMB caps the total activity-log size in MB before the
	// oldest records are pruned. Omit the key for the 256MB default; set it to
	// 0 to disable the size cap.
	ActivityMaxSizeMB          *int `json:"activity_max_size_mb,omitempty" mapstructure:"activity-max-size-mb"`
	ActivityMaxResponseSize    int  `json:"activity_max_response_size,omitempty" mapstructure:"activity-max-response-size"`       // Response truncation limit in bytes (default: 65536)
	ActivityCleanupIntervalMin int  `json:"activity_cleanup_interval_min,omitempty" mapstructure:"activity-cleanup-interval-min"` // Background cleanup interval in minutes (default: 60)

	// Bounds for the per-server tool-call history behind GET /api/v1/tool-calls
	// (#1176). It is a recent-debugging window, not an audit log — the activity
	// log is the durable record — and it kept every upstream response whole,
	// per server, forever. A non-positive value means "use the default", not
	// "disable": this store must never be unbounded again, so there is
	// deliberately no off switch.
	ToolCallMaxResponseSize     int `json:"tool_call_max_response_size,omitempty" mapstructure:"tool-call-max-response-size"`           // Cap on a stored response, in bytes (default: 65536)
	ToolCallMaxRecordsPerServer int `json:"tool_call_max_records_per_server,omitempty" mapstructure:"tool-call-max-records-per-server"` // Calls retained per server (default: 1000)

	// Intent declaration settings (Spec 018)
	IntentDeclaration *IntentDeclarationConfig `json:"intent_declaration,omitempty" mapstructure:"intent-declaration"`

	// Sensitive data detection settings (Spec 026)
	SensitiveDataDetection *SensitiveDataDetectionConfig `json:"sensitive_data_detection,omitempty" mapstructure:"sensitive-data-detection"`

	// Output-schema validation settings (Spec 056)
	OutputValidation *OutputValidationConfig `json:"output_validation,omitempty" mapstructure:"output-validation"`

	// Output sanitisation settings (Spec 054 Track B)
	OutputSanitisation *OutputSanitisationConfig `json:"output_sanitisation,omitempty" mapstructure:"output-sanitisation"`

	// Telemetry settings (Spec 036)
	Telemetry *TelemetryConfig `json:"telemetry,omitempty" mapstructure:"telemetry"`

	// Observability settings (Spec 069): usage aggregate cache/persistence cadence.
	Observability *ObservabilityConfig `json:"observability,omitempty" mapstructure:"observability"`

	// Update-check settings (Spec 079 FR-012): config-file control of the
	// background upgrade-awareness checker (internal/updatecheck). nil =
	// enabled on the stable channel (existing default behavior). The existing
	// environment switches keep working and WIN over these keys (FR-014):
	// MCPPROXY_DISABLE_AUTO_UPDATE=true force-disables even when
	// enabled=true, and MCPPROXY_ALLOW_PRERELEASE_UPDATES=true force-selects
	// the rc channel even when channel=stable.
	UpdateCheck *UpdateCheckConfig `json:"update_check,omitempty" mapstructure:"update-check"`

	// Routing mode (Spec 031): how MCP tools are exposed to clients
	// Valid values: "retrieve_tools" (default), "direct", "code_execution"
	RoutingMode string `json:"routing_mode,omitempty" mapstructure:"routing-mode"`

	// Tool response mode (Spec 085): how retrieve_tools serializes results.
	// Valid values: "" (= full), "full" (default: today's schema-bearing
	// entries), "compact" (signature + first-sentence entries). Orthogonal to
	// routing_mode — routing_mode selects the tool SURFACE, this selects the
	// SERIALIZATION within the retrieve_tools surface. Serialization-only: it
	// never affects the query, ranking, or result set. Hot-reloadable.
	ToolResponseMode string `json:"tool_response_mode,omitempty" mapstructure:"tool-response-mode"`

	// DirectToolResponseMode selects the serialization of the DIRECT
	// enumeration surface (Spec 102). Valid values: "" (= full), "full"
	// (default: today's schema-bearing entries), "deferred" (description +
	// compact signature, with a minimal permissive input schema; upstream
	// inputSchema and outputSchema are stripped and recovered on demand via
	// describe_tool).
	//
	// Deliberately NOT an extension of tool_response_mode: reusing that axis
	// would silently change /mcp/all output for every deployment already
	// running compact, which FR-015 forbids. Serialization-only — it never
	// changes WHICH tools are listed, only how (FR-008). Hot-reloadable.
	DirectToolResponseMode string `json:"direct_tool_response_mode,omitempty" mapstructure:"direct-tool-response-mode"`

	// Instructions text returned in the MCP initialize response to guide AI agents.
	// When empty, a built-in default is used that explains retrieve_tools workflow.
	Instructions string `json:"instructions,omitempty" mapstructure:"instructions"`

	// AdvertiseUpstreamServers controls whether MCP clients are told the
	// names of the upstream servers they can reach — in the initialize
	// instructions and the retrieve_tools description — so agents use the
	// proxied tools instead of falling back to shell CLIs. Names are always
	// filtered to the caller's profile and agent-token scope. Default true;
	// set false to keep server names out of client context. Read live.
	AdvertiseUpstreamServers *bool `json:"advertise_upstream_servers,omitempty" mapstructure:"advertise-upstream-servers"`

	// QuarantineEnabled controls whether quarantine is active. It gates two
	// things together:
	//   1. Server-level auto-quarantine for newly added servers (issue #370).
	//      When true, servers added via the upstream_servers MCP tool or the
	//      REST API default to quarantined=true; when false, they default to
	//      quarantined=false. Explicit per-request values always win.
	//   2. Tool-level quarantine (Spec 032): per-tool SHA-256 approval of
	//      tool descriptions/schemas.
	// When nil (default), quarantine is enabled (secure by default). Set to
	// explicit false to opt out of both. Per-server SkipQuarantine still
	// applies for the tool-level check on individual servers.
	QuarantineEnabled *bool `json:"quarantine_enabled,omitempty" mapstructure:"quarantine-enabled"`

	// Security scanner settings (Spec 039)
	Security *SecurityConfig `json:"security,omitempty" mapstructure:"security"`

	// RevealSecretHeaders, when true, disables the redaction of the
	// secret-bearing server fields — sensitive header values (Authorization,
	// X-API-Key, Cookie, …), env-var secrets, and URL query credentials — in
	// responses from the `upstream_servers` MCP tool, the `/api/v1/servers`
	// REST API, and the SSE event stream. It also lets URL secrets echoed
	// into last_error / health.detail through unscrubbed.
	//
	// Default false — sensitive values are surfaced masked as
	// `••••<last2> (<N> chars)` (error strings use `***REDACTED***`) so an
	// MCP agent cannot read Bearer tokens / API keys / URL secrets out of
	// another upstream's config (PR #425, issue #872). ${env:…}/${keyring:…}
	// references are labels, not secrets, and pass through unchanged.
	//
	// The Web UI / macOS tray edit forms work without seeing the real
	// values: PATCH /api/v1/servers/{id} deep-merges (omitted keys are
	// preserved, see `headers_remove` / `env_remove` for explicit
	// deletes), so clients compute a diff and only send the keys that
	// actually changed. Redacted-but-unchanged values never round-trip
	// — the backend keeps the real string. Set this to true if a
	// downstream tool genuinely needs raw values in the response.
	RevealSecretHeaders bool `json:"reveal_secret_headers,omitempty" mapstructure:"reveal-secret-headers"`

	// Server edition multi-user configuration (only meaningful with -tags server).
	// Renamed from the legacy "teams" key (MCP-1086); an existing config that
	// still uses "teams" is normalized onto this field on load (see loader.go).
	ServerEdition *ServerEditionConfig `json:"server_edition,omitempty" mapstructure:"server_edition" swaggerignore:"true"`
}

// TLSConfig represents TLS configuration
type TLSConfig struct {
	Enabled           bool   `json:"enabled" mapstructure:"enabled"`                         // Enable HTTPS
	RequireClientCert bool   `json:"require_client_cert" mapstructure:"require_client_cert"` // Enable mTLS
	CertsDir          string `json:"certs_dir,omitempty" mapstructure:"certs_dir"`           // Directory for certificates
	HSTS              bool   `json:"hsts" mapstructure:"hsts"`                               // Enable HTTP Strict Transport Security

	// ExtraSANs are DNS names and IP addresses added to the generated server
	// certificate, which is signed by the same local CA. Not used with CertFile.
	ExtraSANs []string `json:"extra_sans,omitempty" mapstructure:"extra_sans"`
	// CertFile is the absolute path of an operator-provided server certificate
	// (PEM, leaf first), served instead of a generated one. Needs KeyFile.
	CertFile string `json:"cert_file,omitempty" mapstructure:"cert_file"`
	// KeyFile is the absolute path of the private key for CertFile (PEM).
	KeyFile string `json:"key_file,omitempty" mapstructure:"key_file"`
}

// TokenizerConfig represents tokenizer configuration for token counting
type TokenizerConfig struct {
	Enabled      bool   `json:"enabled" mapstructure:"enabled"`             // Enable token counting
	DefaultModel string `json:"default_model" mapstructure:"default_model"` // Default model for tokenization (e.g., "gpt-4")
	Encoding     string `json:"encoding" mapstructure:"encoding"`           // Default encoding (e.g., "cl100k_base")
}

// LogConfig represents logging configuration
type LogConfig struct {
	Level         string `json:"level" mapstructure:"level"`
	EnableFile    bool   `json:"enable_file" mapstructure:"enable-file"`
	EnableConsole bool   `json:"enable_console" mapstructure:"enable-console"`
	Filename      string `json:"filename" mapstructure:"filename"`
	LogDir        string `json:"log_dir,omitempty" mapstructure:"log-dir"` // Custom log directory
	MaxSize       int    `json:"max_size" mapstructure:"max-size"`         // MB
	MaxBackups    int    `json:"max_backups" mapstructure:"max-backups"`   // number of backup files
	MaxAge        int    `json:"max_age" mapstructure:"max-age"`           // days
	Compress      bool   `json:"compress" mapstructure:"compress"`
	JSONFormat    bool   `json:"json_format" mapstructure:"json-format"`
}

// TrustMode is a per-server trust tier that governs how tool changes and
// additions are approved (spec 086). It supersedes the legacy skip_quarantine
// and auto_approve_tool_changes flags:
//
//   - TrustModeAuto   — auto-approve all changes/additions (today's
//     skip_quarantine / auto_approve_tool_changes:true behavior).
//   - TrustModeScan   — auto-approve a change ONLY when a synchronous, offline
//     TPA scan of the changed tool returns a green (clean) verdict; otherwise
//     the record is held for human review (fail closed).
//   - TrustModeManual — never auto-approve; every change/addition is held.
//
// Spec 119: an UNSET trust_mode resolves to scan (DefaultTrustMode); under
// scan a CHANGED contract that scans clean is auto-approved too (reason
// scan_approved) — the 2026-10-11 RT-02 "never approve a changed contract"
// rule now applies to manual only. An unrecognized value still fails closed to
// manual.
type TrustMode string

const (
	TrustModeAuto   TrustMode = "auto"
	TrustModeScan   TrustMode = "scan"
	TrustModeManual TrustMode = "manual"
)

// ServerConfig represents upstream MCP server configuration
type ServerConfig struct {
	Name        string            `json:"name,omitempty" mapstructure:"name"`               // Unique server name; its tools are addressed as <name>:<tool>
	URL         string            `json:"url,omitempty" mapstructure:"url"`                 // Endpoint of a remote (HTTP or SSE) server
	Protocol    string            `json:"protocol,omitempty" mapstructure:"protocol"`       // stdio, http, sse, streamable-http, auto
	Command     string            `json:"command,omitempty" mapstructure:"command"`         // Program that starts a stdio server
	Args        []string          `json:"args,omitempty" mapstructure:"args"`               // Arguments for command
	WorkingDir  string            `json:"working_dir,omitempty" mapstructure:"working_dir"` // Working directory for stdio servers
	Env         map[string]string `json:"env,omitempty" mapstructure:"env"`                 // Environment for a stdio server; values may be ${env:NAME} or ${keyring:NAME} references
	Headers     map[string]string `json:"headers,omitempty" mapstructure:"headers"`         // For HTTP servers
	OAuth       *OAuthConfig      `json:"oauth,omitempty" mapstructure:"oauth"`             // OAuth configuration (an empty block is kept: it signals that OAuth is required)
	Enabled     bool              `json:"enabled" mapstructure:"enabled"`                   // Whether mcpproxy connects to the server
	Quarantined bool              `json:"quarantined" mapstructure:"quarantined"`           // Security quarantine status
	// quarantineExplicitlySet records whether the decoded JSON actually carried a
	// "quarantined" key (issue #937). Quarantined is a plain bool, so an ABSENT
	// key and an explicit `false` are otherwise indistinguishable — which is what
	// let a hand-written mcp_config.json entry bypass the trust-mode admission
	// gate that every add path applies. Set only by UnmarshalJSON; read via
	// QuarantineExplicitlySet().
	quarantineExplicitlySet bool
	// oauthRemoved marks a partial update that deletes the oauth block (a
	// PATCH with `"oauth": null`), which a nil OAuth ("leave unchanged")
	// cannot say. Never decoded or persisted.
	oauthRemoved bool
	// SkipQuarantine is DEPRECATED (MCP-2930): use AutoApproveToolChanges instead.
	// Kept for back-compat parsing; on config load a legacy skip_quarantine:true is
	// migrated to auto_approve_tool_changes:true only when the new field is unset
	// (see normalizeServerQuarantineFlags).
	SkipQuarantine bool `json:"skip_quarantine,omitempty" mapstructure:"skip-quarantine"` // Deprecated: use auto_approve_tool_changes
	// AutoApproveToolChanges is the per-server intent to auto-approve tool
	// changes/additions (disabling per-server rug-pull protection). Supersedes
	// skip_quarantine. MCP-2930 only ACCEPTS, persists, and migrates this flag — it
	// is NOT yet consulted at runtime; auto-approval is still governed by
	// SkipQuarantine until the trust-baseline behavior change (MCP-2931) migrates the
	// runtime consumers onto it.
	// Tri-state pointer (mirrors QuarantineEnabled): nil = unset (inherit/migrate
	// from legacy skip_quarantine), explicit true/false = honored as-is so an
	// explicit auto_approve_tool_changes:false overrides a legacy skip_quarantine:true.
	// Read via IsAutoApproveToolChanges().
	AutoApproveToolChanges *bool `json:"auto_approve_tool_changes,omitempty" mapstructure:"auto-approve-tool-changes"` // Per-server intent to auto-approve tool changes/additions. Accepted/persisted by MCP-2930; runtime enforcement lands in MCP-2931 (until then SkipQuarantine governs behavior)
	// TrustMode is the per-server trust tier: auto|scan|manual. Supersedes
	// auto_approve_tool_changes (spec 086). An empty value is derived from the
	// legacy fields at load via normalizeServerQuarantineFlags; the single
	// resolution point is EffectiveTrustMode(), which treats an empty value as
	// scan (DefaultTrustMode, spec 119) and an unrecognized value as manual
	// (fail closed). Read via
	// EffectiveTrustMode(), never the raw string.
	TrustMode string `json:"trust_mode,omitempty" mapstructure:"trust-mode"` // Per-server trust tier: auto|scan|manual. Supersedes auto_approve_tool_changes (086)
	// ToolArgumentErrorMode stores the per-upstream argument-error policy.
	// Empty and detailed retain detailed errors; redacted opts into redaction.
	// Updates omit/keep an empty value; detailed explicitly resets the policy.
	ToolArgumentErrorMode string           `json:"tool_argument_error_mode,omitempty" mapstructure:"tool_argument_error_mode"`
	Shared                bool             `json:"shared,omitempty" mapstructure:"shared"`       // Server edition: shared with all users
	Created               time.Time        `json:"created,omitzero" mapstructure:"created"`      // When the server was added (written by mcpproxy)
	Updated               time.Time        `json:"updated,omitzero" mapstructure:"updated"`      // When the server was last changed (written by mcpproxy)
	Isolation             *IsolationConfig `json:"isolation,omitempty" mapstructure:"isolation"` // Per-server isolation settings
	// ReconnectOnUse is required for idle-sleep wake-on-call. A JSON document
	// that OMITS the key gets true (default-on sleep); an explicit false is
	// preserved and vetoes both the wake and the sleep decision. Structs built
	// in Go keep their literal bool value — programmatic add paths stay opt-in.
	ReconnectOnUse bool `json:"reconnect_on_use,omitempty" mapstructure:"reconnect-on-use"`

	// ExposePrompts overrides whether this server's advertised MCP prompts are
	// aggregated into mcpproxy's prompts/list. nil (default) inherits the
	// default-aggregate behavior (included if the server advertises
	// Capabilities.Prompts); false excludes it regardless of capability.
	ExposePrompts *bool `json:"expose_prompts,omitempty" mapstructure:"expose-prompts"`

	// ExposeResources overrides whether this server's MCP resources and
	// resource templates are aggregated when Config.AggregateUpstreamResources
	// is on (Spec 139). nil (default) includes them when the server advertises
	// Capabilities.Resources; false excludes the server.
	ExposeResources *bool `json:"expose_resources,omitempty" mapstructure:"expose-resources"`

	// ExposeSkills overrides whether this server's skills (MCP skills
	// extension) are read when Config.EnableSkills is on. nil (default)
	// inherits (included if the server supports skills); false excludes it.
	ExposeSkills *bool `json:"expose_skills,omitempty" mapstructure:"expose-skills"`

	// UpstreamInstructions controls this server's initialize instructions
	// (Spec 146 FR-016): "review" (default, also "") captures them for review
	// and serves the approved copy; "off" stops capture and forwarding and
	// leaves any record dormant.
	UpstreamInstructions string `json:"upstream_instructions,omitempty" mapstructure:"upstream-instructions"`

	// ClientFeatures lists what this server may use of the calling MCP client:
	// "elicitation", "sampling", "roots" (ClientFeatureNames). Unset or empty
	// (default) is none of them. A change reconnects the server
	// (ConnectionEquivalent).
	ClientFeatures []string `json:"client_features,omitempty" mapstructure:"client-features"`

	// ForwardHeaders lists inbound MCP-client header NAMES (never values) that
	// are copied into this server's upstream tools/call requests (Spec 112).
	// Exact names, case-insensitive, at most 32, no wildcards. Empty forwards
	// nothing. Only HTTP-based transports (http, streamable-http) forward; the
	// deny list (Authorization, Host, hop-by-hop, ...) is enforced at runtime
	// regardless of what is configured here.
	ForwardHeaders []string `json:"forward_headers,omitempty" mapstructure:"forward_headers"`

	// DependsOn names the services (config "services") this server needs. It
	// connects only once all of them are ready and disconnects when one stops.
	// A name no service has keeps the server waiting. A change reconnects the
	// server (ConnectionEquivalent), so the wait applies at once.
	DependsOn []string `json:"depends_on,omitempty" mapstructure:"depends_on"`

	// LauncherWaitTimeout caps how long mcpproxy will wait for a locally-launched
	// HTTP/SSE upstream's URL to become reachable after Spawn(). Only consulted
	// when the server is configured with both Command and an HTTP/SSE URL — i.e.,
	// mcpproxy starts the process AND connects via network. Stdio servers ignore
	// this field. Zero or unset → 30s (DefaultLauncherWaitTimeout). The connect
	// deadline of such a server is init_timeout plus this wait.
	LauncherWaitTimeout Duration `json:"launcher_wait_timeout,omitempty" mapstructure:"launcher_wait_timeout" swaggertype:"string"`

	// Per-server discovery & health-check overrides (spec 074). Same *Duration
	// tri-state as the global keys: nil = inherit the global value (or default),
	// pointer to 0s = disabled for this server, positive = that interval.
	// HealthCheckInterval is fully wired into the per-server health loop;
	// ToolDiscoveryInterval is accepted/validated and round-trips for
	// forward-compat, but the periodic index sweep is governed by the global
	// cadence in this iteration (see spec 074 plan §C).
	HealthCheckInterval   *Duration `json:"health_check_interval,omitempty" mapstructure:"health_check_interval" swaggertype:"string"`
	ToolDiscoveryInterval *Duration `json:"tool_discovery_interval,omitempty" mapstructure:"tool_discovery_interval" swaggertype:"string"`

	// InitTimeout overrides the global init_timeout for this server's MCP
	// `initialize` handshake deadline (MCP-3322 / GH #760). *Duration tri-state:
	// nil = inherit the global value (or 30s default), positive = that deadline.
	// Resolved by Config.ResolveInitTimeout; validated to {0} ∪ [1s, 30m]. Raise
	// this for upstreams that do legitimate first-run warmup (e.g. caching many
	// channels/users) before responding to `initialize`.
	InitTimeout *Duration `json:"init_timeout,omitempty" mapstructure:"init_timeout" swaggertype:"string"`

	// WakeTimeout overrides the global wake budget for this server's first
	// call after sleep. Same tri-state as InitTimeout: nil inherits, 0s uses the
	// 60s default, positive sets the budget. Validated to [1s, 5m].
	WakeTimeout *Duration `json:"wake_timeout,omitempty" mapstructure:"wake_timeout" swaggertype:"string"`

	// Per-server idle-sleep overrides (issue #2098). Same JSON keys
	// as the global settings, snake_case mapstructure names as for the other
	// per-server fields. nil = inherit the global/resolved value; a pointer to
	// 0 disables that timer for this server; an explicit IdleSleepTimeout also
	// forces fixed mode regardless of the configured IdleSleepMode.
	IdleSleepTimeout     *Duration        `json:"idle_sleep_timeout,omitempty" mapstructure:"idle_sleep_timeout" swaggertype:"string"`
	MaxLifetime          *Duration        `json:"max_lifetime,omitempty" mapstructure:"max_lifetime" swaggertype:"string"`
	IdleSleepMode        string           `json:"idle_sleep_mode,omitempty" mapstructure:"idle_sleep_mode"`
	IdleSleepMin         *Duration        `json:"idle_sleep_min,omitempty" mapstructure:"idle_sleep_min" swaggertype:"string"`
	IdleSleepMax         *Duration        `json:"idle_sleep_max,omitempty" mapstructure:"idle_sleep_max" swaggertype:"string"`
	IdleSleepWarmWindows []IdleWarmWindow `json:"idle_sleep_warm_windows,omitempty" mapstructure:"idle_sleep_warm_windows"`

	// Per-server concurrency overrides — scope (c) of FR-020 (spec 093, #955).
	// Tri-state per setting, exactly like HealthCheckInterval: absent = inherit
	// the per-server default set (server_concurrency_defaults), explicit 0 =
	// disable that setting for this server (0 max = no per-server limiter at
	// all; 0 queue_size = no pending capacity, shed immediately at the cap),
	// positive = override. The global aggregate limiter is never inherited from
	// here — it applies on top, so effective concurrency is min(per-server,
	// global). Resolved by Config.ResolveServerConcurrency.
	MaxConcurrentRequests *int      `json:"max_concurrent_requests,omitempty" mapstructure:"max_concurrent_requests"`
	QueueSize             *int      `json:"queue_size,omitempty" mapstructure:"queue_size"` // How many calls may wait for this server's slot; omit to inherit
	QueueTimeout          *Duration `json:"queue_timeout,omitempty" mapstructure:"queue_timeout" swaggertype:"string"`

	// ToonOutput overrides the global toon_output mode for this server's
	// tools (spec 084, FR-001). Plain string, not a pointer: ""/absent =
	// inherit the global value; "off"|"adaptive"|"always" = override ("off"
	// is the explicit force-off). Resolved by Config.ResolveToonOutput.
	ToonOutput string `json:"toon_output,omitempty" mapstructure:"toon_output"`

	EnabledTools  []string `json:"enabled_tools,omitempty" mapstructure:"enabled_tools"`   // Allowlist: only these tools are exposed; mutually exclusive with disabled_tools
	DisabledTools []string `json:"disabled_tools,omitempty" mapstructure:"disabled_tools"` // Denylist: these tools are hidden; mutually exclusive with enabled_tools

	// SourceRegistryID records which registry this server was added from (empty
	// for manually-configured servers). MCP-866: surfaced in the approval /
	// quarantine view so a reviewer can see a server's origin.
	SourceRegistryID string `json:"source_registry_id,omitempty" mapstructure:"source_registry_id"`
	// SourceRegistryProvenance records the source registry's provenance at add
	// time (RegistryProvenanceOfficial / RegistryProvenanceCustom). It is purely
	// informational (MCP-1072) — surfaced so a reviewer can see a server's origin
	// — and no longer gates quarantine or skip_quarantine.
	SourceRegistryProvenance string `json:"source_registry_provenance,omitempty" mapstructure:"source_registry_provenance"`

	// AuthBroker holds the per-upstream `oauth_connect` credential-connect
	// block (spec 074, server edition only). When set, a user can complete a
	// per-user consent flow and have their credential STORED encrypted for this
	// upstream — nothing injects it into the outbound request (Spec 107
	// FR-034); the call path keeps using the server's own headers/oauth
	// settings. The concrete type is build-tagged: a validated struct in the
	// server edition, an opaque json.RawMessage carrier in the personal
	// edition (preserved verbatim through load → save → PATCH, FR-040), so
	// personal-edition behavior is unaffected. swaggerignore mirrors ServerEdition.
	AuthBroker *AuthBrokerConfig `json:"auth_broker,omitempty" mapstructure:"auth_broker" swaggerignore:"true"`
}

// OAuthConfig represents OAuth configuration for a server
type OAuthConfig struct {
	ClientID             string   `json:"client_id,omitempty" mapstructure:"client_id"`
	ClientSecret         string   `json:"client_secret,omitempty" mapstructure:"client_secret"`
	RedirectURI          string   `json:"redirect_uri,omitempty" mapstructure:"redirect_uri"`
	CallbackBaseURL      string   `json:"callback_base_url,omitempty" mapstructure:"callback_base_url"`
	Scopes               []string `json:"scopes,omitempty" mapstructure:"scopes"`
	PKCEEnabled          bool     `json:"pkce_enabled,omitempty" mapstructure:"pkce_enabled"`
	RefreshReplayEnabled *bool    `json:"refresh_replay_enabled,omitempty" mapstructure:"refresh_replay_enabled"` // Opt in only when token_endpoint supports idempotent refresh replay for at least 30 seconds.
	// SkipIssuerValidation (Spec 135 FR-014) accepts an authorization
	// response whose RFC 9207 iss is wrong or missing, with a WARN, for a
	// provider known to misreport it. Such a login is not mix-up protected.
	// The strict callback parse is never skipped. Request policy, not
	// credential identity: toggling it never clears a grant.
	SkipIssuerValidation *bool             `json:"skip_issuer_validation,omitempty" mapstructure:"skip_issuer_validation"`
	ExtraParams          map[string]string `json:"extra_params,omitempty" mapstructure:"extra_params"` // Additional OAuth parameters (e.g., RFC 8707 resource)

	// Spec 113-b: optional per-server discovery overrides. Each is an absolute
	// https URL (http only on a loopback host) with no query, fragment or
	// userinfo; validated at write time only (ValidateOAuthEndpointOverrides).
	// The endpoint overrides rewrite the matching fields of the authorization
	// server metadata mcp-go reads; AuthServerMetadataURL replaces discovery.
	AuthorizationEndpoint string `json:"authorization_endpoint,omitempty" mapstructure:"authorization_endpoint"`
	TokenEndpoint         string `json:"token_endpoint,omitempty" mapstructure:"token_endpoint"`
	RegistrationEndpoint  string `json:"registration_endpoint,omitempty" mapstructure:"registration_endpoint"`
	AuthServerMetadataURL string `json:"auth_server_metadata_url,omitempty" mapstructure:"auth_server_metadata_url"`
}

// IsolationMode selects how an stdio MCP server's process is isolated (MCP-34.2).
//
//   - "docker"  — run the server inside a Docker container (the original behavior).
//   - "sandbox" — run under a native OS sandbox (Landlock LSM + rlimits on Linux;
//     see MCP-34). No daemon required.
//   - "none"    — no isolation; the server process runs directly on the host.
//
// The empty string means "unset": back-compat code falls back to the legacy
// boolean Enabled flag (enabled:true ⇒ docker, enabled:false ⇒ none).
type IsolationMode string

const (
	// IsolationModeDocker runs the server inside a Docker container.
	IsolationModeDocker IsolationMode = "docker"
	// IsolationModeSandbox runs the server under a native OS sandbox (Landlock/rlimits).
	IsolationModeSandbox IsolationMode = "sandbox"
	// IsolationModeNone disables isolation; the process runs directly.
	IsolationModeNone IsolationMode = "none"
)

// IsValid reports whether the mode is a recognized value. The empty string
// ("unset") is treated as valid because the global config falls back to the
// legacy Enabled bool; callers that require an explicit mode should check for
// emptiness separately.
func (m IsolationMode) IsValid() bool {
	switch m {
	case IsolationModeDocker, IsolationModeSandbox, IsolationModeNone, "":
		return true
	default:
		return false
	}
}

// DockerIsolationConfig represents global Docker isolation settings
type DockerIsolationConfig struct {
	Enabled           bool              `json:"enabled" mapstructure:"enabled"`                                // Global enable/disable for Docker isolation (legacy; superseded by Mode)
	Mode              IsolationMode     `json:"mode,omitempty" mapstructure:"mode"`                            // Isolation mode: "docker" | "sandbox" | "none". Empty falls back to Enabled (MCP-34.2)
	EnableCacheVolume bool              `json:"enable_cache_volume" mapstructure:"enable_cache_volume"`        // Mount shared cache volumes for faster restarts (default: true)
	DefaultImages     map[string]string `json:"default_images" mapstructure:"default_images"`                  // Map of runtime type to Docker image
	Registry          string            `json:"registry,omitempty" mapstructure:"registry"`                    // Custom registry (defaults to docker.io)
	NetworkMode       string            `json:"network_mode,omitempty" mapstructure:"network_mode"`            // Docker network mode (default: bridge)
	MemoryLimit       string            `json:"memory_limit,omitempty" mapstructure:"memory_limit"`            // Memory limit for containers
	CPULimit          string            `json:"cpu_limit,omitempty" mapstructure:"cpu_limit"`                  // CPU limit for containers
	Timeout           Duration          `json:"timeout,omitempty" mapstructure:"timeout" swaggertype:"string"` // Container startup timeout
	ExtraArgs         []string          `json:"extra_args,omitempty" mapstructure:"extra_args"`                // Additional docker run arguments
	LogDriver         string            `json:"log_driver,omitempty" mapstructure:"log_driver"`                // Docker log driver (default: json-file)
	LogMaxSize        string            `json:"log_max_size,omitempty" mapstructure:"log_max_size"`            // Maximum size of log files (default: 100m)
	LogMaxFiles       string            `json:"log_max_files,omitempty" mapstructure:"log_max_files"`          // Maximum number of log files (default: 3)
}

// IsolationConfig represents per-server isolation settings
type IsolationConfig struct {
	Enabled     *bool          `json:"enabled,omitempty" mapstructure:"enabled"`             // Enable Docker isolation for this server (nil = inherit global; legacy, superseded by Mode)
	Mode        *IsolationMode `json:"mode,omitempty" mapstructure:"mode"`                   // Isolation mode: "docker" | "sandbox" | "none" (MCP-34.2). Unset per-server inherits the global mode; unset globally falls back to the legacy "enabled" flag (true ⇒ docker, false ⇒ none)
	Image       string         `json:"image,omitempty" mapstructure:"image"`                 // Custom Docker image (overrides default)
	NetworkMode string         `json:"network_mode,omitempty" mapstructure:"network_mode"`   // Custom network mode for this server
	ExtraArgs   []string       `json:"extra_args,omitempty" mapstructure:"extra_args"`       // Additional docker run arguments for this server
	WorkingDir  string         `json:"working_dir,omitempty" mapstructure:"working_dir"`     // Custom working directory in container
	LogDriver   string         `json:"log_driver,omitempty" mapstructure:"log_driver"`       // Docker log driver override for this server
	LogMaxSize  string         `json:"log_max_size,omitempty" mapstructure:"log_max_size"`   // Maximum size of log files override
	LogMaxFiles string         `json:"log_max_files,omitempty" mapstructure:"log_max_files"` // Maximum number of log files override
}

// ResolvedMode returns the effective global isolation mode, applying back-compat
// mapping from the legacy Enabled bool (MCP-34.2):
//
//   - an explicit Mode always wins;
//   - otherwise enabled:true ⇒ docker, enabled:false ⇒ none;
//   - a nil config resolves to none.
func (dic *DockerIsolationConfig) ResolvedMode() IsolationMode {
	if dic == nil {
		return IsolationModeNone
	}
	if dic.Mode != "" {
		return dic.Mode
	}
	if dic.Enabled {
		return IsolationModeDocker
	}
	return IsolationModeNone
}

// HasEnabledOverride reports whether this server sets the legacy `enabled`
// bool at all. False means "inherit the global isolation setting" (GH #1142).
func (ic *IsolationConfig) HasEnabledOverride() bool {
	return ic != nil && ic.Enabled != nil
}

// HasModeOverride reports whether this server sets a per-server
// `isolation.mode` override. A nil pointer AND a pointer to the empty string
// both mean "unset" — the empty string is documented as the unset mode, and
// treating it as an override resolved servers to a mode the spawn path does not
// implement while reporting them isolated (GH #1142).
func (ic *IsolationConfig) HasModeOverride() bool {
	return ic != nil && ic.Mode != nil && *ic.Mode != ""
}

// IsExplicitlyEnabled reports whether this server opts IN to isolation via the
// legacy `enabled` bool. A nil Enabled is "inherit", never an opt-in.
//
// This is NOT the answer to "is this server isolated" — that question has
// exactly one answer, upstream/core.IsolationManager.ResolveIsolation, which
// also accounts for the global mode and the structural gates.
func (ic *IsolationConfig) IsExplicitlyEnabled() bool {
	return ic != nil && ic.Enabled != nil && *ic.Enabled
}

// IsExplicitlyDisabled reports whether this server opts OUT of isolation via
// the legacy `enabled` bool. A nil Enabled is "inherit", never an opt-out.
func (ic *IsolationConfig) IsExplicitlyDisabled() bool {
	return ic != nil && ic.Enabled != nil && !*ic.Enabled
}

// BoolPtr returns a pointer to the given bool value.
// Useful for setting *bool fields in struct literals.
func BoolPtr(b bool) *bool {
	return &b
}

// DockerRecoveryConfig represents Docker recovery settings for the tray application
type DockerRecoveryConfig struct {
	Enabled         bool       `json:"enabled" mapstructure:"enabled"`                                          // Enable Docker recovery monitoring (default: true)
	CheckIntervals  []Duration `json:"check_intervals,omitempty" mapstructure:"intervals" swaggerignore:"true"` // Custom health check intervals (exponential backoff)
	MaxRetries      int        `json:"max_retries,omitempty" mapstructure:"max_retries"`                        // Maximum retry attempts (0 = unlimited)
	NotifyOnStart   bool       `json:"notify_on_start" mapstructure:"notify_on_start"`                          // Show notification when recovery starts (default: true)
	NotifyOnSuccess bool       `json:"notify_on_success" mapstructure:"notify_on_success"`                      // Show notification on successful recovery (default: true)
	NotifyOnFailure bool       `json:"notify_on_failure" mapstructure:"notify_on_failure"`                      // Show notification on recovery failure (default: true)
	NotifyOnRetry   bool       `json:"notify_on_retry" mapstructure:"notify_on_retry"`                          // Show notification on each retry (default: false)
	PersistentState bool       `json:"persistent_state" mapstructure:"persistent_state"`                        // Save recovery state across restarts (default: true)
}

// DefaultCheckIntervals returns the default Docker recovery check intervals
func DefaultCheckIntervals() []time.Duration {
	return []time.Duration{
		2 * time.Second,  // Immediate retry (Docker just paused)
		5 * time.Second,  // Quick retry
		10 * time.Second, // Normal retry
		30 * time.Second, // Slow retry
		60 * time.Second, // Very slow retry (max backoff)
	}
}

// GetCheckIntervals returns the configured check intervals as time.Duration slice, or defaults if not set
func (d *DockerRecoveryConfig) GetCheckIntervals() []time.Duration {
	if d == nil || len(d.CheckIntervals) == 0 {
		return DefaultCheckIntervals()
	}

	intervals := make([]time.Duration, len(d.CheckIntervals))
	for i, dur := range d.CheckIntervals {
		intervals[i] = dur.Duration()
	}
	return intervals
}

// IsEnabled returns whether Docker recovery is enabled (default: true)
func (d *DockerRecoveryConfig) IsEnabled() bool {
	if d == nil {
		return true // Enabled by default
	}
	return d.Enabled
}

// ShouldNotifyOnStart returns whether to notify when recovery starts (default: true)
func (d *DockerRecoveryConfig) ShouldNotifyOnStart() bool {
	if d == nil {
		return true
	}
	return d.NotifyOnStart
}

// ShouldNotifyOnSuccess returns whether to notify on successful recovery (default: true)
func (d *DockerRecoveryConfig) ShouldNotifyOnSuccess() bool {
	if d == nil {
		return true
	}
	return d.NotifyOnSuccess
}

// ShouldNotifyOnFailure returns whether to notify on recovery failure (default: true)
func (d *DockerRecoveryConfig) ShouldNotifyOnFailure() bool {
	if d == nil {
		return true
	}
	return d.NotifyOnFailure
}

// ShouldNotifyOnRetry returns whether to notify on each retry (default: false)
func (d *DockerRecoveryConfig) ShouldNotifyOnRetry() bool {
	if d == nil {
		return false
	}
	return d.NotifyOnRetry
}

// ShouldPersistState returns whether to persist recovery state across restarts (default: true)
func (d *DockerRecoveryConfig) ShouldPersistState() bool {
	if d == nil {
		return true
	}
	return d.PersistentState
}

// GetMaxRetries returns the maximum number of retries (0 = unlimited)
func (d *DockerRecoveryConfig) GetMaxRetries() int {
	if d == nil {
		return 0 // Unlimited by default
	}
	return d.MaxRetries
}

// SensitiveDataDetectionConfig represents sensitive data detection settings (Spec 026)
type SensitiveDataDetectionConfig struct {
	Enabled           bool            `json:"enabled" mapstructure:"enabled"`                                 // Enable sensitive data detection (default: true)
	ScanRequests      bool            `json:"scan_requests" mapstructure:"scan-requests"`                     // Scan tool call arguments (default: true)
	ScanResponses     bool            `json:"scan_responses" mapstructure:"scan-responses"`                   // Scan tool responses (default: true)
	MaxPayloadSizeKB  int             `json:"max_payload_size_kb" mapstructure:"max-payload-size-kb"`         // Max size to scan before truncating (default: 1024)
	EntropyThreshold  float64         `json:"entropy_threshold" mapstructure:"entropy-threshold"`             // Shannon entropy threshold for high-entropy detection (default: 4.5)
	Categories        map[string]bool `json:"categories,omitempty" mapstructure:"categories"`                 // Enable/disable specific detection categories
	CustomPatterns    []CustomPattern `json:"custom_patterns,omitempty" mapstructure:"custom-patterns"`       // User-defined detection patterns
	SensitiveKeywords []string        `json:"sensitive_keywords,omitempty" mapstructure:"sensitive-keywords"` // Keywords to flag
}

// CustomPattern represents a user-defined detection pattern
type CustomPattern struct {
	Name     string   `json:"name" mapstructure:"name"`                   // Unique identifier for this pattern
	Regex    string   `json:"regex,omitempty" mapstructure:"regex"`       // Regex pattern (mutually exclusive with Keywords)
	Keywords []string `json:"keywords,omitempty" mapstructure:"keywords"` // Keywords to match (mutually exclusive with Regex)
	Severity string   `json:"severity" mapstructure:"severity"`           // Risk level: critical, high, medium, low
	Category string   `json:"category,omitempty" mapstructure:"category"` // Category (defaults to "custom")
}

// DefaultSensitiveDataDetectionConfig returns the default configuration for sensitive data detection
func DefaultSensitiveDataDetectionConfig() *SensitiveDataDetectionConfig {
	return &SensitiveDataDetectionConfig{
		Enabled:          true,
		ScanRequests:     true,
		ScanResponses:    true,
		MaxPayloadSizeKB: 1024,
		EntropyThreshold: 4.5,
		Categories: map[string]bool{
			"cloud_credentials":   true,
			"private_key":         true,
			"api_token":           true,
			"auth_token":          true,
			"sensitive_file":      true,
			"database_credential": true,
			"high_entropy":        true,
			"credit_card":         true,
		},
	}
}

// IsEnabled returns true if sensitive data detection is enabled (default: true)
func (c *SensitiveDataDetectionConfig) IsEnabled() bool {
	if c == nil {
		return true // Enabled by default
	}
	return c.Enabled
}

// IsCategoryEnabled returns true if the specified category is enabled
func (c *SensitiveDataDetectionConfig) IsCategoryEnabled(category string) bool {
	if c == nil || c.Categories == nil {
		return true // All categories enabled by default
	}
	enabled, exists := c.Categories[category]
	if !exists {
		return true // Categories not in the map are enabled by default
	}
	return enabled
}

// GetMaxPayloadSize returns the max payload size in bytes
func (c *SensitiveDataDetectionConfig) GetMaxPayloadSize() int {
	if c == nil || c.MaxPayloadSizeKB <= 0 {
		return 1024 * 1024 // 1MB default
	}
	return c.MaxPayloadSizeKB * 1024
}

// GetEntropyThreshold returns the entropy threshold (default: 4.5)
func (c *SensitiveDataDetectionConfig) GetEntropyThreshold() float64 {
	if c == nil || c.EntropyThreshold <= 0 {
		return 4.5
	}
	return c.EntropyThreshold
}

// OutputValidationConfig controls output-schema validation behaviour (Spec 056).
type OutputValidationConfig struct {
	Mode                     string `json:"mode,omitempty" mapstructure:"mode"`                                             // "off" | "warn" | "strict"; default "warn"
	MaxBytes                 int    `json:"max_bytes,omitempty" mapstructure:"max-bytes"`                                   // structured payload byte cap; default 5<<20
	MaxDepth                 int    `json:"max_depth,omitempty" mapstructure:"max-depth"`                                   // nesting depth cap; default 64
	MissingStructuredContent string `json:"missing_structured_content,omitempty" mapstructure:"missing-structured-content"` // "allow" | "block"; default "allow"
}

// DefaultOutputValidationConfig returns the default configuration for output-schema validation.
func DefaultOutputValidationConfig() *OutputValidationConfig {
	return &OutputValidationConfig{
		Mode:                     "warn",
		MaxBytes:                 5 << 20,
		MaxDepth:                 64,
		MissingStructuredContent: "allow",
	}
}

// IsEnabled returns true unless Mode is "off". A nil receiver defaults to true (warn).
func (c *OutputValidationConfig) IsEnabled() bool {
	if c == nil {
		return true
	}
	return c.Mode != "off"
}

// IsStrict returns true when Mode is "strict". A nil receiver returns false.
func (c *OutputValidationConfig) IsStrict() bool {
	if c == nil {
		return false
	}
	return c.Mode == "strict"
}

// IsWarn returns true when validation is enabled but not strict (i.e. warn mode).
// A nil receiver returns true (default is warn).
func (c *OutputValidationConfig) IsWarn() bool {
	return c.IsEnabled() && !c.IsStrict()
}

// EffectiveMaxBytes returns MaxBytes, falling back to 5<<20 when zero or nil.
func (c *OutputValidationConfig) EffectiveMaxBytes() int {
	if c == nil || c.MaxBytes <= 0 {
		return 5 << 20
	}
	return c.MaxBytes
}

// EffectiveMaxDepth returns MaxDepth, falling back to 64 when zero or nil.
func (c *OutputValidationConfig) EffectiveMaxDepth() int {
	if c == nil || c.MaxDepth <= 0 {
		return 64
	}
	return c.MaxDepth
}

// BlockOnMissingStructured returns true when MissingStructuredContent is "block".
// A nil receiver returns false (default is "allow").
func (c *OutputValidationConfig) BlockOnMissingStructured() bool {
	if c == nil {
		return false
	}
	return c.MissingStructuredContent == "block"
}

// OutputSanitisationConfig controls output sanitisation behaviour for proxied
// tool responses (Spec 054 Track B).
type OutputSanitisationConfig struct {
	SpotlightUntrusted bool     `json:"spotlight_untrusted,omitempty" mapstructure:"spotlight-untrusted"` // wrap untrusted output in spotlight markers; default true
	ResponseAction     string   `json:"response_action,omitempty" mapstructure:"response-action"`         // "spotlight" | "redact" | "block"; default "spotlight"
	StripControlChars  bool     `json:"strip_control_chars,omitempty" mapstructure:"strip-control-chars"` // strip control-character classes; default false
	StripClasses       []string `json:"strip_classes,omitempty" mapstructure:"strip-classes"`             // classes to strip: ansi/c0c1/bidi/zero_width
	MaxRedactions      int      `json:"max_redactions,omitempty" mapstructure:"max-redactions"`           // cap on redactions per response; default 100
}

// DefaultOutputSanitisationConfig returns the default configuration for output sanitisation.
func DefaultOutputSanitisationConfig() *OutputSanitisationConfig {
	return &OutputSanitisationConfig{
		SpotlightUntrusted: false,
		ResponseAction:     "spotlight",
		StripControlChars:  false,
		StripClasses:       []string{"ansi", "c0c1", "bidi", "zero_width"},
		MaxRedactions:      100,
	}
}

// IsEnabled returns true unless the whole config is explicitly disabled.
// A nil receiver defaults to true.
func (c *OutputSanitisationConfig) IsEnabled() bool {
	if c == nil {
		return true
	}
	return c.ResponseAction != "off"
}

// IsSpotlightEnabled returns SpotlightUntrusted. Track B is fully opt-in: a nil
// receiver (no output_sanitisation block configured) means spotlighting is off.
func (c *OutputSanitisationConfig) IsSpotlightEnabled() bool {
	if c == nil {
		return false
	}
	return c.SpotlightUntrusted
}

// IsRedact returns true when ResponseAction is "redact". A nil receiver returns false.
func (c *OutputSanitisationConfig) IsRedact() bool {
	if c == nil {
		return false
	}
	return c.ResponseAction == "redact"
}

// IsBlock returns true when ResponseAction is "block". A nil receiver returns false.
func (c *OutputSanitisationConfig) IsBlock() bool {
	if c == nil {
		return false
	}
	return c.ResponseAction == "block"
}

// IsStripEnabled returns StripControlChars. A nil receiver returns false.
func (c *OutputSanitisationConfig) IsStripEnabled() bool {
	if c == nil {
		return false
	}
	return c.StripControlChars
}

// EnabledStripClasses returns the set of strip classes that are active. When
// stripping is disabled the returned map is empty. Only the valid keys
// (ansi/c0c1/zero_width/bidi) are included, lowercased.
func (c *OutputSanitisationConfig) EnabledStripClasses() map[string]bool {
	set := make(map[string]bool)
	if !c.IsStripEnabled() {
		return set
	}
	valid := map[string]bool{"ansi": true, "c0c1": true, "zero_width": true, "bidi": true}
	for _, class := range c.StripClasses {
		key := strings.ToLower(class)
		if valid[key] {
			set[key] = true
		}
	}
	return set
}

// WouldMutate reports whether sanitisation would alter the response for the
// given trust level. Redact and block always mutate; spotlight/strip only
// mutate untrusted output.
func (c *OutputSanitisationConfig) WouldMutate(trust string) bool {
	if c.IsRedact() || c.IsBlock() {
		return true
	}
	return trust == "untrusted" && (c.IsStripEnabled() || c.IsSpotlightEnabled())
}

// Registry provenance tags (MCP-866). Trust is derived, not user-asserted: a
// registry is "trusted" only when it is one of the shipped built-in defaults.
// Anything a user adds at runtime (e.g. via `registry add-source`) is "custom".
// Provenance is purely informational now (MCP-1072): it no longer forces
// quarantine — servers added from any registry follow the global quarantine
// default. It still drives the derived "trusted" flag a few surfaces show.
const (
	// RegistryProvenanceOfficial marks a built-in, shipped-by-default registry.
	RegistryProvenanceOfficial = "official"
	// RegistryProvenanceCustom marks a user-added registry.
	RegistryProvenanceCustom = "custom"
)

// NormalizeRegistryProvenance maps legacy provenance strings persisted by
// earlier builds (MCP-866's "official/trusted" / "custom/unverified") onto the
// current two-value vocabulary ("official" / "custom"). Already-current and
// empty values pass through unchanged, so the mapping is idempotent. This lets
// an existing config.db converge without breaking on read (MCP-1072).
func NormalizeRegistryProvenance(p string) string {
	switch p {
	case "official/trusted", RegistryProvenanceOfficial:
		return RegistryProvenanceOfficial
	case "custom/unverified", RegistryProvenanceCustom:
		return RegistryProvenanceCustom
	default:
		return p
	}
}

// normalizeRegistryProvenanceValues rewrites legacy provenance strings on a
// loaded config in place — both registry entries and the per-server source
// provenance tag — so existing installs converge to the two-value vocabulary
// (MCP-1072). Idempotent and nil-safe.
func normalizeRegistryProvenanceValues(cfg *Config) {
	if cfg == nil {
		return
	}
	for i := range cfg.Registries {
		cfg.Registries[i].Provenance = NormalizeRegistryProvenance(cfg.Registries[i].Provenance)
	}
	for _, s := range cfg.Servers {
		if s != nil {
			s.SourceRegistryProvenance = NormalizeRegistryProvenance(s.SourceRegistryProvenance)
		}
	}
}

// normalizeServerQuarantineFlags migrates the deprecated per-server
// skip_quarantine flag onto its successor auto_approve_tool_changes (MCP-2930).
// A legacy skip_quarantine:true is mapped to auto_approve_tool_changes:true only
// when the new field is unset (nil), so an explicit new-field value — including an
// explicit false — always wins over the legacy flag. The legacy field is left
// untouched for back-compat. Idempotent and nil-safe; runs on every load/hot-reload
// via initializeRegistries.
func normalizeServerQuarantineFlags(cfg *Config) {
	if cfg == nil {
		return
	}
	for _, s := range cfg.Servers {
		if s == nil {
			continue
		}
		// Pass 1 (MCP-2930): legacy skip_quarantine -> auto_approve_tool_changes,
		// only when the successor field is unset so an explicit value wins.
		if s.SkipQuarantine && s.AutoApproveToolChanges == nil {
			migrated := true
			s.AutoApproveToolChanges = &migrated
		}
		// Pass 2 (spec 086): map auto_approve_tool_changes onto trust_mode when
		// trust_mode is unset. Layering skip->auto->trust means a legacy
		// skip_quarantine:true converges to trust_mode auto, while an explicit
		// auto_approve_tool_changes:false converges to manual. An explicit
		// trust_mode is never touched (guard on empty). AutoApproveToolChanges is
		// left UNTOUCHED here — only trust_mode is written — so the explicit-false
		// invariant is preserved. A nil AutoApproveToolChanges leaves trust_mode
		// empty; EffectiveTrustMode() resolves empty -> scan (DefaultTrustMode).
		if s.TrustMode == "" && s.AutoApproveToolChanges != nil {
			if *s.AutoApproveToolChanges {
				s.TrustMode = string(TrustModeAuto)
			} else {
				s.TrustMode = string(TrustModeManual)
			}
		}
	}
}

// RegistryEntry represents a registry in the configuration
type RegistryEntry struct {
	ID          string      `json:"id"`
	Name        string      `json:"name"`
	Description string      `json:"description"`
	URL         string      `json:"url"`
	ServersURL  string      `json:"servers_url,omitempty"`
	Tags        []string    `json:"tags,omitempty"`
	Protocol    string      `json:"protocol,omitempty"`
	Count       interface{} `json:"count,omitempty" swaggertype:"primitive,string"` // number or string
	// RequiresKey marks a registry that needs an API key to be queried. When
	// true and no key is configured, the registry is skipped/marked unavailable
	// rather than failing the whole search (FR-008).
	RequiresKey bool `json:"requires_key,omitempty"`
	// Provenance is the trust tag for this registry (MCP-866):
	// RegistryProvenanceOfficial for built-in defaults, RegistryProvenanceCustom
	// for user-added registries. It is authoritatively (re)computed by the
	// registries merge from whether the ID is a shipped default — a user cannot
	// claim "official" by writing it into their config.
	Provenance string `json:"provenance,omitempty" mapstructure:"provenance"`
}

// IsTrusted reports whether the registry is an official, shipped-by-default
// source. Trust is never granted by omission — an absent provenance tag is
// untrusted.
func (r *RegistryEntry) IsTrusted() bool {
	return r != nil && r.Provenance == RegistryProvenanceOfficial
}

// CursorMCPConfig represents the structure for Cursor IDE MCP configuration
type CursorMCPConfig struct {
	MCPServers map[string]CursorServerConfig `json:"mcpServers"`
}

// CursorServerConfig represents a single server configuration in Cursor format
type CursorServerConfig struct {
	Command string            `json:"command,omitempty"`
	Args    []string          `json:"args,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
	URL     string            `json:"url,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`
}

// ConvertFromCursorFormat converts Cursor IDE format to our internal format
func ConvertFromCursorFormat(cursorConfig *CursorMCPConfig) []*ServerConfig {
	var servers []*ServerConfig

	for name, serverConfig := range cursorConfig.MCPServers {
		server := &ServerConfig{
			Name:    name,
			Enabled: true,
			Created: time.Now(),
		}

		if serverConfig.Command != "" {
			server.Command = serverConfig.Command
			server.Args = serverConfig.Args
			server.Env = serverConfig.Env
			server.Protocol = "stdio"
		} else if serverConfig.URL != "" {
			server.URL = serverConfig.URL
			server.Headers = serverConfig.Headers
			server.Protocol = "http"
		}

		servers = append(servers, server)
	}

	return servers
}

// ToolMetadata represents tool information stored in the index
type ToolMetadata struct {
	// Name is the tool's display/lookup name. Discovery stores the RAW upstream
	// name here (no server prefix); index reads return the canonical
	// "<server>:<raw>" id (#871). Consumers that need the exact upstream name
	// must go through RawToolName, never strip a prefix by hand (Spec 105 FR-009).
	Name       string `json:"name"`
	ServerName string `json:"server_name"`
	// RawName is the exact upstream-reported tool name, stamped at discovery
	// (Spec 105 FR-009). It is the identity every producer keys on — approval
	// records, index docIDs — so "ns:erase" never collapses to "erase". Empty
	// on metadata built outside discovery; RawToolName derives it from Name.
	RawName          string           `json:"raw_name,omitempty"`
	Description      string           `json:"description"`
	ParamsJSON       string           `json:"params_json"`
	OutputSchemaJSON string           `json:"output_schema_json,omitempty"` // declared output schema, raw JSON bytes (Spec 056)
	Hash             string           `json:"hash"`
	Created          time.Time        `json:"created"`
	Updated          time.Time        `json:"updated"`
	Annotations      *ToolAnnotations `json:"annotations,omitempty"`
	// Listing holds the listing fields beyond the contract (Spec 137):
	// validated top-level title, icons, _meta, defer_loading and
	// execution.taskSupport, plus their drop diagnostics. nil when the tool
	// carries none. Never part of Hash or the approval hash (FR-006, FR-011).
	Listing *ToolListingExtras `json:"listing,omitempty"`
	// ListingDigest is toollisting.ListingDigest(Listing): every stored extra
	// except titles, for index change detection only (FR-006a).
	ListingDigest string `json:"listing_digest,omitempty"`
}

// ToolListingExtras is the captured, validated listing extras (Spec 137).
type ToolListingExtras = toollisting.Extras

// ToolAnnotations represents MCP tool behavior hints
type ToolAnnotations struct {
	Title           string `json:"title,omitempty"`
	ReadOnlyHint    *bool  `json:"readOnlyHint,omitempty"`
	DestructiveHint *bool  `json:"destructiveHint,omitempty"`
	IdempotentHint  *bool  `json:"idempotentHint,omitempty"`
	OpenWorldHint   *bool  `json:"openWorldHint,omitempty"`
}

// IntentDeclarationConfig controls intent validation behavior for tool calls
type IntentDeclarationConfig struct {
	// StrictServerValidation controls whether server annotation mismatches
	// cause rejection (true) or just warnings (false).
	// Default: true (reject mismatches)
	StrictServerValidation bool `json:"strict_server_validation" mapstructure:"strict-server-validation"`
}

// DefaultIntentDeclarationConfig returns the default intent declaration configuration
func DefaultIntentDeclarationConfig() *IntentDeclarationConfig {
	return &IntentDeclarationConfig{
		StrictServerValidation: true, // Security by default
	}
}

// IsStrictServerValidation returns whether strict server validation is enabled
func (c *IntentDeclarationConfig) IsStrictServerValidation() bool {
	if c == nil {
		return true // Default to strict for security
	}
	return c.StrictServerValidation
}

// Update-check release channels (Spec 079 FR-013). "stable" follows GitHub
// releases/latest and never offers prereleases; "rc" additionally offers
// prerelease tags (v*-rc.*, v*-next.*) published to the GitHub pre-release
// channel — the config-file equivalent of MCPPROXY_ALLOW_PRERELEASE_UPDATES.
const (
	UpdateChannelStable = "stable"
	UpdateChannelRC     = "rc"
)

// UpdateCheckConfig is the `update_check` config block (Spec 079 FR-012).
// It gates the background update poll and the manual re-check
// (/api/v1/info?refresh=true) and selects the release channel. Hot-reloadable:
// the runtime re-applies it to the running checker on config reload.
type UpdateCheckConfig struct {
	// Enabled gates all update checking. Tri-state: nil/absent = enabled
	// (default true, matching pre-079 behavior). When false, no network
	// check is performed and no upgrade nudge appears on any surface
	// (FR-015) — /api/v1/info omits the update object entirely.
	Enabled *bool `json:"enabled,omitempty" mapstructure:"enabled"`

	// Channel selects which releases are offered as updates: "stable"
	// (default; prereleases never offered) or "rc" (prereleases included).
	// Empty resolves to stable. Validated in ValidateDetailed.
	//
	// NOTE: for a RELEASED build the running binary's own version is
	// authoritative and overrides this field — a stable build is never
	// offered an RC (even with channel=rc), and an RC build always tracks the
	// rc channel. This field only takes effect on dev/unstamped builds. See
	// internal/updatecheck.Checker.IncludePrereleases.
	Channel string `json:"channel,omitempty" mapstructure:"channel"`
}

// IsEnabled reports whether update checking is enabled by config. Nil-safe:
// a missing block or missing key defaults to enabled (Spec 079 FR-012).
func (u *UpdateCheckConfig) IsEnabled() bool {
	if u == nil || u.Enabled == nil {
		return true
	}
	return *u.Enabled
}

// ResolvedChannel returns the effective release channel, defaulting empty to
// stable. Nil-safe.
func (u *UpdateCheckConfig) ResolvedChannel() string {
	if u == nil || u.Channel == "" {
		return UpdateChannelStable
	}
	return u.Channel
}

// IncludePrereleases reports whether the configured channel offers
// prereleases (channel=rc). Nil-safe.
func (u *UpdateCheckConfig) IncludePrereleases() bool {
	return u.ResolvedChannel() == UpdateChannelRC
}

// ObservabilityConfig controls the Spec 069 usage aggregate cadence plus the
// MCP-32 metrics/tracing exporters.
type ObservabilityConfig struct {
	// UsageCacheTTL bounds the freshness of the usage endpoint's read cache for
	// wide windows (FR-005). Default 5s.
	UsageCacheTTL Duration `json:"usage_cache_ttl,omitempty" mapstructure:"usage-cache-ttl" swaggertype:"string"`
	// UsagePersistInterval is how often the actor-owned usage aggregate snapshot
	// is flushed to storage. Default 30s.
	UsagePersistInterval Duration `json:"usage_persist_interval,omitempty" mapstructure:"usage-persist-interval" swaggertype:"string"`

	// Metrics gates the Prometheus /metrics scrape endpoint (MCP-32). Disabled
	// by default — operators opt in for k8s/enterprise deployments.
	Metrics *MetricsExporterConfig `json:"metrics,omitempty" mapstructure:"metrics"`
	// Tracing gates the OpenTelemetry OTLP trace exporter (MCP-32). Disabled by
	// default.
	Tracing *TracingExporterConfig `json:"tracing,omitempty" mapstructure:"tracing"`
}

// MetricsExporterConfig controls the Prometheus /metrics endpoint (MCP-32).
type MetricsExporterConfig struct {
	// Enabled exposes /metrics on the existing HTTP listener when true.
	// The endpoint is admin-authenticated (SEC-07): scrapers must present the
	// global API key, via X-API-Key or an Authorization: Bearer header.
	Enabled bool `json:"enabled" mapstructure:"enabled"`
}

// TracingExporterConfig controls the OpenTelemetry OTLP trace exporter (MCP-32).
type TracingExporterConfig struct {
	// Enabled turns on OTLP trace export for tool calls and upstream hops.
	Enabled bool `json:"enabled" mapstructure:"enabled"`
	// Protocol selects the OTLP transport: "http" or "grpc".
	Protocol string `json:"protocol,omitempty" mapstructure:"protocol"`
	// Endpoint is the collector address as host:port (no scheme), e.g.
	// "localhost:4318" for http or "localhost:4317" for grpc.
	Endpoint string `json:"endpoint,omitempty" mapstructure:"endpoint"`
	// SampleRate is the head-based trace sampling ratio in [0,1]. Default 0.1.
	// Omit the key for the 0.1 default; set it to 0 to sample nothing.
	SampleRate *float64 `json:"sample_rate,omitempty" mapstructure:"sample-rate"`
}

// Default OTLP transport values shared by defaults and validation repair.
const (
	defaultTracingProtocol   = "http"
	defaultTracingHTTPEnd    = "localhost:4318"
	defaultTracingGRPCEnd    = "localhost:4317"
	defaultTracingSampleRate = 0.1
)

// DefaultMetricsExporterConfig returns the default (disabled) metrics exporter.
func DefaultMetricsExporterConfig() *MetricsExporterConfig {
	return &MetricsExporterConfig{Enabled: false}
}

// DefaultTracingExporterConfig returns the default (disabled) tracing exporter
// with sane transport defaults pre-filled.
func DefaultTracingExporterConfig() *TracingExporterConfig {
	return &TracingExporterConfig{
		Enabled:  false,
		Protocol: defaultTracingProtocol,
		Endpoint: defaultTracingHTTPEnd,
	}
}

// DefaultObservabilityConfig returns the default observability configuration.
func DefaultObservabilityConfig() *ObservabilityConfig {
	return &ObservabilityConfig{
		UsageCacheTTL:        Duration(5 * time.Second),
		UsagePersistInterval: Duration(30 * time.Second),
		Metrics:              DefaultMetricsExporterConfig(),
		Tracing:              DefaultTracingExporterConfig(),
	}
}

// ToolRegistration represents a tool registration
type ToolRegistration struct {
	Name         string                 `json:"name"`
	Description  string                 `json:"description"`
	InputSchema  map[string]interface{} `json:"input_schema"`
	ServerName   string                 `json:"server_name"`
	OriginalName string                 `json:"original_name"`
}

// SearchResult represents a search result with score
type SearchResult struct {
	Tool  *ToolMetadata `json:"tool"`
	Score float64       `json:"score"`
}

// ToolStats represents tool statistics
type ToolStats struct {
	TotalTools int             `json:"total_tools"`
	TopTools   []ToolStatEntry `json:"top_tools"`
}

// ToolStatEntry represents a single tool stat entry
type ToolStatEntry struct {
	ToolName string `json:"tool_name"`
	Count    uint64 `json:"count"`
}

// DefaultDockerIsolationConfig returns default Docker isolation configuration
func DefaultDockerIsolationConfig() *DockerIsolationConfig {
	return &DockerIsolationConfig{
		Enabled:           false, // Disabled by default for backward compatibility
		EnableCacheVolume: true,  // Cache volumes speed up container restarts dramatically
		DefaultImages: map[string]string{
			// Python environments - single uv image for all Python commands (includes python, pip, uvx)
			"python":  "ghcr.io/astral-sh/uv:python3.13-bookworm-slim",
			"python3": "ghcr.io/astral-sh/uv:python3.13-bookworm-slim",
			"uvx":     "ghcr.io/astral-sh/uv:python3.13-bookworm-slim",
			"pip":     "ghcr.io/astral-sh/uv:python3.13-bookworm-slim",
			"pipx":    "ghcr.io/astral-sh/uv:python3.13-bookworm-slim",

			// NOTE: no GitCapableImageKey ("uvx-git") entry. The slim image
			// above has no git, so a server installed from a git URL
			// (`uvx --from …git+https://…`) cannot resolve at all, and
			// mcpproxy substitutes a git-capable image per-server — but that
			// substitution is decided in code (core.resolveDefaultImage), not
			// by seeding a value here. Seeding it would write a public ghcr.io
			// URL into every operator's config file on the next save and make
			// the key's presence unable to mean "the operator chose this".
			// See internal/config/isolation_git.go (#1143).

			// Node.js environments - full image for git deps and native modules (LTS until Apr 2028)
			"node": "node:22",
			"npm":  "node:22",
			"npx":  "node:22",
			"yarn": "node:22",

			// Go binaries
			"go": "golang:1.21-alpine",

			// Rust binaries
			"cargo": "rust:1.75-slim",
			"rustc": "rust:1.75-slim",

			// Generic binary execution
			"binary": "alpine:3.18",

			// Shell/script execution
			"sh":   "alpine:3.18",
			"bash": "alpine:3.18",

			// Ruby
			"ruby": "ruby:3.2-alpine",
			"gem":  "ruby:3.2-alpine",

			// PHP
			"php":      "php:8.2-cli-alpine",
			"composer": "php:8.2-cli-alpine",
		},
		Registry:    "docker.io",                // Default Docker Hub registry
		NetworkMode: "bridge",                   // Default Docker network mode
		MemoryLimit: "512m",                     // Default memory limit
		CPULimit:    "1.0",                      // Default CPU limit (1 core)
		Timeout:     Duration(30 * time.Second), // 30 second startup timeout
		ExtraArgs:   []string{},                 // No extra args by default
		LogDriver:   "",                         // Use Docker system default (empty = no override)
		LogMaxSize:  "100m",                     // Default maximum log file size (only used if json-file driver is set)
		LogMaxFiles: "3",                        // Default maximum number of log files (only used if json-file driver is set)
	}
}

// DefaultRegistries returns the built-in MCP server discovery registries. It is
// the single source of truth for the shipped defaults: DefaultConfig() seeds
// them into a fresh config, and the registries package merges them with any
// user-defined entries so a custom registry never drops the defaults (FR-006).
func DefaultRegistries() []RegistryEntry {
	return []RegistryEntry{
		{
			ID:          "official",
			Name:        "Official MCP Registry",
			Description: "The official Model Context Protocol server registry (zero-config, no key required)",
			URL:         "https://registry.modelcontextprotocol.io/",
			ServersURL:  "https://registry.modelcontextprotocol.io/v0.1/servers",
			Tags:        []string{"verified", "official"},
			Protocol:    "modelcontextprotocol/registry",
			Provenance:  RegistryProvenanceOfficial,
		},
		{
			ID:          "reference",
			Name:        "Reference Servers",
			Description: "Curated servers shipped built-in for offline discovery: the @modelcontextprotocol reference servers, and recipes that bring the services they need",
			URL:         "https://github.com/modelcontextprotocol/servers",
			ServersURL:  "builtin://reference",
			Tags:        []string{"verified", "official", "reference"},
			Protocol:    "builtin/reference",
			Provenance:  RegistryProvenanceOfficial,
		},
		{
			ID:          "docker-mcp-catalog",
			Name:        "Docker MCP Catalog",
			Description: "A collection of secure, high-quality MCP servers as docker images",
			URL:         "https://hub.docker.com/catalogs/mcp",
			ServersURL:  "https://hub.docker.com/v2/repositories/mcp/",
			Tags:        []string{"verified"},
			Protocol:    "custom/docker",
			Provenance:  RegistryProvenanceOfficial,
		},
	}
}

// deprecatedDefaultRegistryIDs are registry ids that were SHIPPED as built-in
// defaults in earlier versions and have since been removed from
// DefaultRegistries(). Because the registries merge (registry_data.go) keys by id
// and never prunes, a former default persisted in a user's config would otherwise
// resurface forever. They are pruned from the persisted config on load
// (PruneDeprecatedRegistries) and skipped by the merge so the running app
// converges to the trimmed default set (MCP-1049). Genuinely user-added custom
// registries are never in this set, so they are always preserved.
var deprecatedDefaultRegistryIDs = map[string]bool{
	"pulse":              true,
	"smithery":           true,
	"fleur":              true,
	"azure-mcp-demo":     true,
	"remote-mcp-servers": true,
}

// IsDeprecatedDefaultRegistry reports whether id is a known former-default
// registry that was removed from the shipped set and must not be resurrected.
func IsDeprecatedDefaultRegistry(id string) bool {
	return deprecatedDefaultRegistryIDs[id]
}

// PruneDeprecatedRegistries removes deprecated former-default registries
// (IsDeprecatedDefaultRegistry) from cfg.Registries in place and returns the
// number removed. It is idempotent and matches by the known former-default id set
// ONLY, so a genuinely user-added custom registry is never dropped.
func PruneDeprecatedRegistries(cfg *Config) int {
	if cfg == nil || len(cfg.Registries) == 0 {
		return 0
	}
	kept := make([]RegistryEntry, 0, len(cfg.Registries))
	removed := 0
	for _, r := range cfg.Registries {
		if IsDeprecatedDefaultRegistry(r.ID) {
			removed++
			continue
		}
		kept = append(kept, r)
	}
	if removed > 0 {
		cfg.Registries = kept
	}
	return removed
}

// DefaultConfig returns a default configuration
func DefaultConfig() *Config {
	return &Config{
		Listen:            defaultPort,
		EnableSocket:      true, // Enable Unix socket/named pipe by default for local IPC
		DataDir:           "",   // Will be set to ~/.mcpproxy by loader
		DebugSearch:       false,
		Servers:           []*ServerConfig{},
		ToolsLimit:        15,
		ToolResponseLimit: 20000,                     // Default 20000 characters
		CallToolTimeout:   Duration(2 * time.Minute), // Default 2 minutes for tool calls

		// TOON output (spec 084): off by default — responses byte-identical
		// to pre-feature behavior (FR-002).
		ToonOutput:        "off",
		ToonMinSavingsPct: 15,

		// The routing mode an unset routing_mode means (Validate fills the
		// same), so a save does not write it into a file that leaves it out.
		RoutingMode: RoutingModeRetrieveTools,

		// Default secure environment configuration
		Environment: secureenv.DefaultEnvConfig(),

		// Default logging configuration
		Logging: &LogConfig{
			Level:         "info",
			EnableFile:    false, // Changed: Console by default
			EnableConsole: true,
			Filename:      "main.log",
			MaxSize:       10, // 10MB
			MaxBackups:    5,  // 5 backup files
			MaxAge:        30, // 30 days
			Compress:      true,
			JSONFormat:    false, // Use console format for readability
		},

		// Security defaults - permissive by default for compatibility
		RequireMCPAuth:    false, // MCP endpoint is unprotected by default for backward compatibility
		ReadOnlyMode:      false,
		DisableManagement: false,
		AllowServerAdd:    true,
		AllowServerRemove: true,

		// Prompts enabled by default (built-in prompts + capability)
		EnablePrompts: true,

		// Upstream prompt aggregation OFF by default (opt-in) — see field doc.
		AggregateUpstreamPrompts: false,

		// Upstream skills ON by default; "enable_skills": false turns them off.
		EnableSkills: true,

		// Repository detection enabled by default
		CheckServerRepo: true,

		// Default Docker isolation settings
		DockerIsolation: DefaultDockerIsolationConfig(),

		// Default sensitive data detection settings (enabled by default for security)
		SensitiveDataDetection: DefaultSensitiveDataDetectionConfig(),

		// Default output-schema validation settings (Spec 056)
		OutputValidation: DefaultOutputValidationConfig(),

		// Default output sanitisation settings (Spec 054 Track B)
		OutputSanitisation: DefaultOutputSanitisationConfig(),

		// Default registries for MCP server discovery. Sourced from
		// DefaultRegistries() so the built-in list has a single definition that
		// the registries-package merge (FR-006) can reuse.
		Registries: DefaultRegistries(),

		// Default feature flags
		Features: func() *FeatureFlags {
			flags := DefaultFeatureFlags()
			return &flags
		}(),

		// Default TLS configuration - disabled by default for easier setup
		TLS: &TLSConfig{
			Enabled:           false, // HTTPS disabled by default, can be enabled via config or env var
			RequireClientCert: false, // mTLS disabled by default
			CertsDir:          "",    // Will default to ${data_dir}/certs
			HSTS:              true,  // HSTS enabled by default
		},

		// Default tokenizer configuration
		Tokenizer: &TokenizerConfig{
			Enabled:      true,          // Token counting enabled by default
			DefaultModel: "gpt-4",       // Default to GPT-4 tokenization
			Encoding:     "cl100k_base", // Default encoding (GPT-4, GPT-3.5)
		},

		// Code execution defaults - the sandboxed JS tool ships on (v0.66.0+)
		EnableCodeExecution:       true,   // On by default since v0.66.0; an explicit false in the config file still wins
		CodeExecutionTimeoutMs:    120000, // 2 minutes (120,000ms)
		CodeExecutionMaxToolCalls: 0,      // Unlimited by default (0 = no limit)
		CodeExecutionPoolSize:     10,     // 10 JavaScript runtime instances
		CodeExecutionMaxParallel:  8,      // 8 concurrent upstream calls per call_tools() batch

		// Session risk warning prose disabled by default to reduce token overhead
		// and LLM distraction in trusted setups (issue #406). Structured risk
		// fields are still emitted; only the prose `warning` is gated.
		ToolResponseSessionRiskWarning: false,

		// Activity logging defaults (RFC-003)
		ActivityRetentionDays:   90,     // 90 days retention
		ActivityMaxRecords:      400000, // 400K records max (Spec 124)
		SessionRetentionDays:    7,      // work sessions kept whole for a week
		ActivityMaxResponseSize: 65536,  // 64KB response truncation

		ToolCallMaxResponseSize:     65536, // 64KB per stored tool-call response
		ToolCallMaxRecordsPerServer: 1000,  // recent-history window per server

		ActivityCleanupIntervalMin: 60, // 1 hour cleanup interval

		// Intent declaration defaults (Spec 018) - strict validation by default for security
		IntentDeclaration: DefaultIntentDeclarationConfig(),

		// Observability defaults (Spec 069)
		Observability: DefaultObservabilityConfig(),
	}
}

// generateAPIKey creates a cryptographically secure random API key: 32 random
// bytes (256 bits), hex-encoded to 64 characters.
//
// crypto/rand.Read is documented since Go 1.24 as never returning an error and
// always filling b entirely; on a failure of the system source it terminates
// the process (runtime fatal, not a recoverable panic). The former
// time-based fallback branch here was therefore unreachable, and is gone —
// nothing can observe a predictable key from this function.
func generateAPIKey() string {
	bytes := make([]byte, 32) // 32 bytes = 256 bits
	_, _ = rand.Read(bytes)   // documented never to fail; see above
	return hex.EncodeToString(bytes)
}

// APIKeySource represents where the API key came from
type APIKeySource int

const (
	APIKeySourceEnvironment APIKeySource = iota
	APIKeySourceConfig
	APIKeySourceGenerated
	APIKeySourceEnvironmentFile
)

// String returns a human-readable representation of the API key source
func (s APIKeySource) String() string {
	switch s {
	case APIKeySourceEnvironment:
		return "environment variable"
	case APIKeySourceConfig:
		return "configuration file"
	case APIKeySourceGenerated:
		return "auto-generated"
	case APIKeySourceEnvironmentFile:
		return "file named by " + EnvAPIKeyFile
	default:
		return "unknown"
	}
}

// IsQuarantineEnabled returns whether quarantine (both server-level
// auto-quarantine and tool-level approval) is enabled. Defaults to true
// (secure by default) when not explicitly set.
func (c *Config) IsQuarantineEnabled() bool {
	if c.QuarantineEnabled == nil {
		return true
	}
	return *c.QuarantineEnabled
}

// DefaultQuarantineForNewServer returns the default value for the
// Quarantined field when a new server is added via an API that does not
// explicitly specify it (MCP upstream_servers tool, REST /api/v1/servers).
// Secure by default: true unless the operator has disabled quarantine
// globally via quarantine_enabled=false.
func (c *Config) DefaultQuarantineForNewServer() bool {
	return c.IsQuarantineEnabled()
}

// UnmarshalJSON decodes a ServerConfig and additionally records whether the
// "quarantined" key was present at all (issue #937). For reconnect_on_use the
// presence check is local: absent or null materializes true, an explicit false
// stays false, and MarshalJSON always writes the key so the choice survives a
// save/reload (default-on wake path).
//
// A JSON `null` does NOT count as a statement. Everywhere else in mcpproxy null
// means "unset" (RFC 7396 merge-patch semantics — see the env_json handling in
// internal/server/mcp.go), and a templating tool or serializer that emits null
// for an unset field must not be able to silently admit a first-seen server.
//
// Note this only fires for JSON decoding. Structs built in Go (REST handlers,
// the add paths, tests) leave the bit false — i.e. "unstated" — which is the
// safe default: the gate can only ever ADD quarantine, never remove it.
//
// WARNING — do not EMBED ServerConfig (by pointer or value) in another struct
// that adds JSON fields of its own. Go promotes these methods to the outer
// type, so encoding/json treats the wrapper as a Marshaler/Unmarshaler and
// delegates the whole value here: the wrapper's own fields are silently dropped
// on encode, and decode fails with "json: Unmarshal(nil *config.Alias)" while
// the embedded pointer is still nil. A wrapper that needs to embed this must
// declare its own MarshalJSON/UnmarshalJSON — see
// internal/serveredition/api.ServerResponse.
func (sc *ServerConfig) UnmarshalJSON(data []byte) error {
	type Alias ServerConfig
	if err := json.Unmarshal(data, (*Alias)(sc)); err != nil {
		return err
	}

	var probe map[string]json.RawMessage
	if err := json.Unmarshal(data, &probe); err != nil {
		// A non-object payload cannot carry the key; the decode above would
		// already have failed on anything we care about.
		return nil //nolint:nilerr // presence detection is best-effort
	}
	raw, present := probe["quarantined"]
	sc.quarantineExplicitlySet = present && !isJSONNull(raw)
	raw, present = probe["reconnect_on_use"]
	if !present || isJSONNull(raw) {
		// Default-on: the user never opted out of wake-on-use, so idle
		// sleep may fire. An explicit false above stays false.
		sc.ReconnectOnUse = true
	}
	return nil
}

// isJSONNull reports whether a raw JSON value is the literal `null`.
func isJSONNull(raw json.RawMessage) bool {
	return string(bytes.TrimSpace(raw)) == "null"
}

// MarshalJSON writes a ServerConfig, omitting "quarantined" when the value is
// false AND no configuration document ever stated it (issue #937, review P1).
//
// Without this, mcpproxy's own SaveConfig fabricated an operator statement:
// `Quarantined` is a plain bool with no omitempty, so every save stamped
// `"quarantined": false` onto servers that had never mentioned the key. Reading
// that back set the presence bit, and the config-load admission gate then
// skipped the server permanently — including servers the gate had itself just
// quarantined, whose config.db record the next start would overwrite with
// false. One API-triggered save disarmed the gate for good.
//
// A true value is ALWAYS written: a gate decision persisted to disk must be
// readable back, and quarantine is never expressed by absence.
func (sc *ServerConfig) MarshalJSON() ([]byte, error) {
	type Alias ServerConfig

	// The shallower field dominates the embedded alias's "quarantined" tag
	// (encoding/json resolves name conflicts by depth), so a nil pointer here
	// drops the key entirely instead of emitting it twice.
	aux := struct {
		Quarantined *bool `json:"quarantined,omitempty"`
		*Alias
		// Declared after the embedded alias on purpose: the key is always
		// written, and trailing it keeps a new server's block opening with
		// "name" (the in-place config patch writes blocks in this order).
		ReconnectOnUse *bool `json:"reconnect_on_use,omitempty"`
	}{Alias: (*Alias)(sc)}

	if sc.Quarantined || sc.quarantineExplicitlySet {
		v := sc.Quarantined
		aux.Quarantined = &v
	}
	// Always write the key: an explicit false (including one set by a REST
	// add path on a Go-built struct) must survive save/reload instead of
	// silently flipping to the default true.
	v := sc.ReconnectOnUse
	aux.ReconnectOnUse = &v

	return json.Marshal(aux)
}

// QuarantineExplicitlySet reports whether the parsed configuration document
// stated a "quarantined" value for this server. False means the key was absent
// (or the struct was built in Go rather than decoded), which the config-load
// admission gate treats as "never been through admission".
func (sc *ServerConfig) QuarantineExplicitlySet() bool {
	return sc != nil && sc.quarantineExplicitlySet
}

// MarkQuarantineExplicitlySet stamps the presence bit on a struct that did not
// come from JSON. Used by copy helpers so the bit survives a config round-trip.
func (sc *ServerConfig) MarkQuarantineExplicitlySet(explicit bool) {
	if sc != nil {
		sc.quarantineExplicitlySet = explicit
	}
}

// MarkOAuthRemoved marks a partial update that deletes the oauth block.
func (sc *ServerConfig) MarkOAuthRemoved() {
	if sc != nil {
		sc.oauthRemoved = true
	}
}

// OAuthRemoved reports whether a partial update deletes the oauth block.
func (sc *ServerConfig) OAuthRemoved() bool {
	return sc != nil && sc.oauthRemoved
}

// QuarantineDefaultForServer resolves the add-time Quarantined default for a
// specific new server from its trust_mode (spec 086 stage 3, FR-011). Secure by
// default: a server is admitted UNQUARANTINED only under trust_mode auto; scan
// and manual are quarantined on add (scan is later auto-unquarantined once its
// baseline scan settles green — see the EventTypeSecurityScanSettled handler).
//
// The global quarantine_enabled=false escape hatch (#370) still wins: when
// quarantine is disabled globally, every new server is admitted unquarantined
// regardless of its trust_mode, preserving DefaultQuarantineForNewServer's
// semantics. A nil server config fails closed to quarantine.
//
// CN-002: the mode is read from the server's config/registry-derived trust_mode,
// never from a request-driven admission override.
func (c *Config) QuarantineDefaultForServer(sc *ServerConfig) bool {
	if !c.IsQuarantineEnabled() {
		return false
	}
	if sc == nil {
		return true
	}
	return sc.EffectiveTrustMode() != TrustModeAuto
}

// ValidTrustModes returns the accepted trust_mode values in their canonical
// order. It is the single source of truth for the operator-facing error text
// produced by config validation and by the REST layer (GH #938).
func ValidTrustModes() []string {
	return []string{string(TrustModeAuto), string(TrustModeScan), string(TrustModeManual)}
}

// IsValidTrustMode reports whether s is an acceptable trust_mode value. The
// empty string is valid and means "inherit" (resolved by EffectiveTrustMode to
// manual, or derived from the legacy fields by the load-time migration).
//
// Matching is exact and case-SENSITIVE on purpose: EffectiveTrustMode fails
// closed to manual on an unrecognized value, so silently accepting "Scan" would
// leave an operator believing scanning is on while the runtime holds everything
// for manual review (GH #938 finding 1).
func IsValidTrustMode(s string) bool {
	switch TrustMode(s) {
	case "", TrustModeAuto, TrustModeScan, TrustModeManual:
		return true
	default:
		return false
	}
}

// EnvTPABundlePath is the environment override for the offline TPA
// signature-bundle location (spec 086 FR-019). It outranks
// security.tpa_bundle_path on EVERY path that resolves the corpus — the loader,
// /api/v1/config/apply, hot-reload, and stdio startup — because the precedence
// is enforced in SecurityConfig.EffectiveTPABundlePath rather than only in the
// loader's env pass.
const EnvTPABundlePath = "MCPPROXY_TPA_BUNDLE_PATH"

// EnvTPAFetchEnabled is the environment override for the optional TPA bundle
// network fetch (`security.tpa_fetch_enabled`, Spec 087 FR-016 / Spec 101 US3
// B2). It is read inside SecurityConfig.IsTPAFetchEnabled, bidirectional
// ("true"/"1" force on, "false"/"0" force off), and is never persisted. It
// enables only the config-resident URL, verified against config-resident keys,
// so the environment cannot redirect the fetch.
const EnvTPAFetchEnabled = "MCPPROXY_TPA_FETCH_ENABLED"

// EnvAutoBaselineScan is the environment kill-switch for the automatic,
// informational Pass-1 baseline scan (`security.auto_baseline_scan`). Like the
// bundle path, precedence is enforced in the accessor
// (SecurityConfig.IsAutoBaselineScanEnabled) rather than only in the loader, so
// a config posted to /api/v1/config/apply cannot defeat the operator's env
// setting. Accepts "true"/"1" and "false"/"0"; any other value is ignored.
const EnvAutoBaselineScan = "MCPPROXY_AUTO_BASELINE_SCAN"

// EnvAutoRescanOnChange is the environment switch for the automatic,
// informational rescan that follows a tool-definition hash change
// (`security.auto_rescan_on_change`). Same precedence and vocabulary as
// EnvAutoBaselineScan: resolved in SecurityConfig.IsAutoRescanOnChangeEnabled so
// /api/v1/config/apply cannot defeat it; "true"/"1"/"false"/"0", anything else
// is ignored.
const EnvAutoRescanOnChange = "MCPPROXY_AUTO_RESCAN_ON_CHANGE"

// TrustModeNormalization records one per-server trust_mode value that the load
// path rewrote because it was not in the accepted vocabulary.
type TrustModeNormalization struct {
	// Server is the upstream server whose trust_mode was rewritten.
	Server string
	// Original is the unrecognized value that was found in the config.
	Original string
}

// NormalizeTrustModes rewrites every unrecognized per-server trust_mode to the
// fail-closed tier (manual) and reports what it changed.
//
// Rejecting a bogus trust_mode is right at the WRITE seams — REST
// POST/PATCH /api/v1/servers, the upstream_servers tool, `--trust-mode` — where
// an operator is handed the error immediately and nothing has been persisted.
// It is WRONG on the LOAD path: a config carrying the bogus value that a
// previous release persisted through the supported REST API would make
// LoadFromFile fail, so `mcpproxy serve` refused to start and every subsequent
// hot-reload was blocked until someone hand-edited the file. GH #938 asked for
// "reject with 400, OR normalize and warn"; the load path normalizes.
//
// The rewrite is to manual, which is exactly the behavior EffectiveTrustMode()
// already produced for the bad value — so nothing about the RUNTIME decision
// changes, only the lie the read surfaces used to echo back. Nil-safe and
// idempotent.
func NormalizeTrustModes(c *Config) []TrustModeNormalization {
	if c == nil {
		return nil
	}
	var changed []TrustModeNormalization
	for _, server := range c.Servers {
		if server == nil || IsValidTrustMode(server.TrustMode) {
			continue
		}
		changed = append(changed, TrustModeNormalization{Server: server.Name, Original: server.TrustMode})
		server.TrustMode = string(TrustModeManual)
	}
	return changed
}

// EffectiveTrustMode is the single resolution point for a server's trust tier
// (spec 086). It returns one of TrustModeAuto/Scan/Manual: an EMPTY trust_mode
// with no legacy flags is the default tier, scan (DefaultTrustMode, spec 119);
// an unrecognized value fails closed to manual (FR-009 — a typo like "Scan" or
// "off" never widens trust).
//
// Because normalizeServerQuarantineFlags populates TrustMode at config load,
// the legacy-field fallback here only matters for in-memory structs that
// bypassed the loader (tests, REST-constructed configs): an explicit
// auto_approve_tool_changes maps true->auto / false->manual, else a legacy
// skip_quarantine:true maps to auto, else the default. This keeps the accessor
// correct even when the migration has not run.
// TrustModeDefaulted reports whether the server's trust mode is the DEFAULT
// (scan) by omission: no trust_mode and no legacy flag that resolves one.
// Spec 120 FR-011/FR-012 name such servers at startup and in `mcpproxy doctor`,
// because the default moved from manual to scan in spec 119.
func (sc *ServerConfig) TrustModeDefaulted() bool {
	return sc != nil && sc.TrustMode == "" && sc.AutoApproveToolChanges == nil && !sc.SkipQuarantine
}

// AdmitsOnCleanScan reports whether a clean admission scan may release this
// server from quarantine (spec 086 FR-011). Only an EXPLICIT trust_mode: scan
// opts in. The default tier resolves to scan for tool changes (spec 119) but
// server admission stays with a person: a server with no trust_mode stays
// quarantined until someone approves it.
// ScanAutoApprovedBy is the approver recorded when a clean admission scan
// releases an explicit trust_mode: scan server. The approval commit re-checks
// AdmitsOnCleanScan for it under the commit lock.
const ScanAutoApprovedBy = "scan-auto"

func (sc *ServerConfig) AdmitsOnCleanScan() bool {
	return sc != nil && TrustMode(sc.TrustMode) == TrustModeScan
}

// UpstreamInstructionsOff reports whether upstream_instructions is "off".
func (sc *ServerConfig) UpstreamInstructionsOff() bool {
	return sc != nil && strings.EqualFold(strings.TrimSpace(sc.UpstreamInstructions), UpstreamInstructionsOff)
}

// Values of ServerConfig.UpstreamInstructions (Spec 146 FR-016).
const (
	UpstreamInstructionsReview = "review"
	UpstreamInstructionsOff    = "off"
)

// EffectiveTrustMode resolves the server's trust tier (see TrustMode).
func (sc *ServerConfig) EffectiveTrustMode() TrustMode {
	switch TrustMode(sc.TrustMode) {
	case TrustModeAuto, TrustModeScan, TrustModeManual:
		return TrustMode(sc.TrustMode)
	}
	// A NON-EMPTY but unrecognized trust_mode (e.g. the typo "Scan" or a bogus
	// "off") must fail closed to manual and must NOT consult the legacy fields —
	// otherwise a typo'd mode combined with a migrated auto_approve_tool_changes:true
	// or skip_quarantine:true would silently resolve to auto and disable quarantine
	// (FR-009, fail closed). Only a genuinely EMPTY mode falls through to the
	// legacy-field compatibility path below.
	if sc.TrustMode != "" {
		return TrustModeManual
	}
	if sc.AutoApproveToolChanges != nil {
		if *sc.AutoApproveToolChanges {
			return TrustModeAuto
		}
		return TrustModeManual
	}
	if sc.SkipQuarantine {
		return TrustModeAuto
	}
	// Spec 119: an unset trust_mode with no legacy flags is the DEFAULT tier,
	// scan — tool changes approved on a clean verdict and held on findings.
	// Server admission is NOT part of the default: only an explicit
	// trust_mode: scan releases a quarantined server on a clean verdict
	// (AdmitsOnCleanScan). Operators who
	// want every change reviewed by a person set trust_mode: manual explicitly.
	return TrustModeScan
}

// DefaultTrustMode is the tier an unset trust_mode resolves to (spec 119):
// scan. It is the single source of truth for every surface that names the
// default (CLI help, MCP tool schema, Web UI, docs examples).
const DefaultTrustMode = TrustModeScan

// IsQuarantineSkipped returns whether this server should skip tool-level
// quarantine. Thin wrapper over EffectiveTrustMode(): only trust_mode auto
// skips quarantine; scan and manual do not (spec 086).
func (sc *ServerConfig) IsQuarantineSkipped() bool {
	return sc.EffectiveTrustMode() == TrustModeAuto
}

// ServerContributesTools reports whether a server's tools count as AVAILABLE to
// an agent. A quarantined server's tools are refused by every dispatch path
// (the SECURITY BLOCK in internal/server/mcp.go) and are withheld from the
// search index (#1061), so it contributes zero — the same answer the index
// writer's serverEligibleForIndexing and preflight.ClassifyTool already give.
// Takes plain bools because most callers hold a stateview server status rather
// than a *ServerConfig. Issue #1064.
func ServerContributesTools(enabled, quarantined bool) bool {
	return enabled && !quarantined
}

// ContributesTools is the *ServerConfig form of ServerContributesTools. A nil
// receiver contributes nothing.
func (sc *ServerConfig) ContributesTools() bool {
	return sc != nil && ServerContributesTools(sc.Enabled, sc.Quarantined)
}

// IsAutoApproveToolChanges reports the configured per-server intent to auto-approve
// tool changes/additions (disabling per-server rug-pull protection). It is provided
// for the runtime consumers that adopt it in MCP-2931 and is NOT yet consulted at
// runtime — SkipQuarantine / IsQuarantineSkipped still governs behavior until then.
// Mirrors IsQuarantineEnabled's *bool handling: an unset field (nil) is false; the
// legacy skip_quarantine is migrated into this field at config load
// (see normalizeServerQuarantineFlags) only when it is unset, so an explicit value
// always wins. MCP-2930.
func (sc *ServerConfig) IsAutoApproveToolChanges() bool {
	return sc.EffectiveTrustMode() == TrustModeAuto
}

// HasStaticAuthorizationHeader reports whether the server is configured to
// authenticate with a static credential in the `Authorization` header (name
// matched case-insensitively, value non-blank).
//
// OAuth and a static Authorization header are mutually exclusive on the wire:
// the OAuth transport populates that very header, and the headers-auth
// strategy runs before OAuth is ever attempted. A config that declares one
// has therefore stopped using the other, which lets the server projection
// ignore an OAuth token record left behind by a previous OAuth login
// (GH #1172) without a heuristic on other header names. A nil receiver has no
// headers.
func (sc *ServerConfig) HasStaticAuthorizationHeader() bool {
	if sc == nil {
		return false
	}
	for name, value := range sc.Headers {
		if strings.EqualFold(name, "Authorization") && strings.TrimSpace(value) != "" {
			return true
		}
	}
	return false
}

// IsToolAllowedByConfig reports whether toolName passes the server's static
// enabled_tools / disabled_tools filter. Returns true when neither list is set.
func (sc *ServerConfig) IsToolAllowedByConfig(toolName string) bool {
	if len(sc.EnabledTools) > 0 {
		for _, t := range sc.EnabledTools {
			if t == toolName {
				return true
			}
		}
		return false
	}
	for _, t := range sc.DisabledTools {
		if t == toolName {
			return false
		}
	}
	return true
}

// EnsureAPIKey ensures the API key is set, generating one if needed
// Returns the API key, whether it was auto-generated, and the source
// SECURITY: Empty API keys are never allowed - always auto-generates if empty or missing
//
// The error is non-nil only when MCPPROXY_API_KEY and MCPPROXY_API_KEY_FILE are
// both set (ErrAPIKeyBothSet), or MCPPROXY_API_KEY_FILE names a file that cannot
// be used. The caller must stop in that case: no key is generated and nothing
// is saved, so a typo in a secret path can never replace the key the operator
// meant to run with.
func (c *Config) EnsureAPIKey() (apiKey string, wasGenerated bool, source APIKeySource, err error) {
	// The environment (MCPPROXY_API_KEY_FILE or MCPPROXY_API_KEY, never both)
	// overrides the config file. Use the result's Set/Key to distinguish
	// "not set" from "set to empty string".
	envKey, err := ResolveEnvAPIKey()
	if err != nil {
		return "", false, APIKeySourceEnvironment, err
	}
	if envKey.Set && envKey.Key != "" {
		// A process-only override of whatever the file holds: no save path
		// may replace the file's key with it (see process_overrides.go).
		// Already equal means Validate recorded it (or the file literally
		// holds the env key); re-recording would lose the file value.
		if c.APIKey != envKey.Key {
			OverrideForProcess(c, FieldAPIKey, OverrideSourceEnv, envKey.Key)
		}
		if envKey.FromFile {
			return c.APIKey, false, APIKeySourceEnvironmentFile, nil
		}
		return c.APIKey, false, APIKeySourceEnvironment, nil
	}

	// If API key was explicitly set in config and is non-empty, use it
	if c.apiKeyExplicitlySet && c.APIKey != "" {
		return c.APIKey, false, APIKeySourceConfig, nil
	}

	// Generate a new API key if missing or empty (never allow empty for security)
	c.APIKey = generateAPIKey()
	c.apiKeyExplicitlySet = true
	return c.APIKey, true, APIKeySourceGenerated, nil
}

// ValidationError represents a configuration validation error
type ValidationError struct {
	Field   string `json:"field"`
	Message string `json:"message"`
}

// Error implements the error interface
func (v ValidationError) Error() string {
	return fmt.Sprintf("%s: %s", v.Field, v.Message)
}

// ValidateDetailed performs detailed validation and returns all errors.
//
// It is the shared gate for every *write* surface: the REST config API
// (POST /api/v1/config/validate, POST /api/v1/config/apply, PATCH /api/v1/config
// all funnel through Runtime.ValidateConfig / Runtime.ApplyConfig) and the MCP
// `upstream_servers` tool. Anything appended here is therefore rejected before
// it is persisted.
//
// The boot path is deliberately NOT this function — see Validate(), which runs
// validateDetailedCore() so that a pre-existing bad value on disk cannot brick
// a load that has nothing to do with the offending server.
//
// Spec 108 FR-007: profiles are validated here (never inside
// validateDetailedCore, which the boot path also runs) via the SAME
// ValidateProfiles the boot path calls, so a write surface can never persist
// a profile the boot path would then refuse to load. It stays out of
// validateDetailedCore for two reasons: Validate() already calls
// ValidateProfiles separately (to capture its warnings into
// c.profileWarnings), so folding it into validateDetailedCore would run it
// twice on every boot/reload; and wrapping its raw, exact-text error in a
// ValidationError{Field:"profiles"} would prefix "profiles: " onto a message
// that already starts with "profiles[%d]: ", changing the boot path's error
// text for every existing Spec 057 profile validation failure, not only the
// new v3 ones.
func (c *Config) ValidateDetailed() []ValidationError {
	errors := append(c.validateDetailedCore(), c.oauthRedirectURIErrors()...)
	errors = append(errors, c.forwardHeadersErrors()...)
	errors = append(errors, c.clientFeaturesErrors()...)
	errors = append(errors, c.oauthEndpointOverrideErrors()...)
	errors = append(errors, c.oauthRefreshReplayErrors()...)
	errors = append(errors, c.tpaTrustRootErrors()...)
	errors = append(errors, c.tpaRefreshErrors()...)
	if err := checkOAuthTokenKeySyntax(c.OAuthTokenEncryptionKey); err != nil {
		errors = append(errors, ValidationError{Field: OAuthTokenKeyField, Message: msgOAuthTokenKeyBadReference})
	}
	if _, err := ValidateProfiles(c); err != nil {
		errors = append(errors, ValidationError{Field: "profiles", Message: err.Error()})
	}
	return errors
}

// tpaOperatorSignerKeyLen is the raw length of an Ed25519 public key. The config
// package checks only the shape of tpa_operator_signers; key-id derivation and
// signature verification live in internal/security/bundlesig, which config must
// not import.
const tpaOperatorSignerKeyLen = 32

// tpaTrustRootErrors validates the Spec 101 trust-root keys under `security`:
// tpa_active_root must be "", "publisher" or "operator"; every
// tpa_operator_signers entry must be the canonical standard base64 of exactly
// 32 bytes and unique; an "operator" root needs at least one signer.
//
// Write-time only, like oauthRedirectURIErrors: a hand-edited bad value must
// not brick boot. Load drops unusable signers (with a log) and the scanner
// treats an unusable operator root as having no operator authority, so a bad
// key can never widen what is trusted. Messages never echo the offending value.
func (c *Config) tpaTrustRootErrors() []ValidationError {
	sc := c.Security
	if sc == nil {
		return nil
	}
	var errors []ValidationError
	switch sc.TPAActiveRoot {
	case "", TPARootPublisher, TPARootOperator:
	default:
		errors = append(errors, ValidationError{
			Field:   "security.tpa_active_root",
			Message: fmt.Sprintf("must be %q or %q", TPARootPublisher, TPARootOperator),
		})
	}

	seen := make(map[string]struct{}, len(sc.TPAOperatorSigners))
	for i, signer := range sc.TPAOperatorSigners {
		field := fmt.Sprintf("security.tpa_operator_signers[%d]", i)
		raw, err := base64.StdEncoding.Strict().DecodeString(signer)
		if err != nil || base64.StdEncoding.EncodeToString(raw) != signer {
			errors = append(errors, ValidationError{Field: field, Message: "must be canonical standard base64 (with padding)"})
			continue
		}
		if len(raw) != tpaOperatorSignerKeyLen {
			errors = append(errors, ValidationError{
				Field:   field,
				Message: fmt.Sprintf("must decode to exactly %d bytes (an Ed25519 public key)", tpaOperatorSignerKeyLen),
			})
			continue
		}
		if _, dup := seen[string(raw)]; dup {
			errors = append(errors, ValidationError{Field: field, Message: "duplicate signer"})
			continue
		}
		seen[string(raw)] = struct{}{}
	}

	if sc.TPAActiveRoot == TPARootOperator && len(sc.TPAOperatorSigners) == 0 {
		errors = append(errors, ValidationError{
			Field:   "security.tpa_active_root",
			Message: "operator root declared but no tpa_operator_signers",
		})
	}
	return errors
}

// tpaRefreshErrors validates the Spec 087 / Spec 101 US3 refresh keys under
// `security` (tpa_refresh_interval, tpa_fetch_enabled, tpa_fetch_url,
// tpa_stale_after_days). Write-time only, like tpaTrustRootErrors: it is
// appended to ValidateDetailed and never reached from the boot-fatal
// validateDetailedCore, so a hand-edited bad value on disk cannot brick a load;
// the runtime treats it as "fetch off". Messages never echo the URL.
//
// The publisher-root-with-empty-built-in-set case cannot be seen here
// (internal/config must not import the scanner); the runtime reports it as
// no_trusted_signer and doctor surfaces it.
func (c *Config) tpaRefreshErrors() []ValidationError {
	sc := c.Security
	if sc == nil {
		return nil
	}
	var errors []ValidationError

	if sc.TPARefreshInterval != 0 && sc.TPARefreshInterval.Duration() < MinTPARefreshInterval {
		errors = append(errors, ValidationError{
			Field:   "security.tpa_refresh_interval",
			Message: fmt.Sprintf("must be at least %s (leave unset for the %s default)", MinTPARefreshInterval, DefaultTPARefreshInterval),
		})
	}

	if msg := tpaFetchURLProblem(sc.TPAFetchURL); msg != "" {
		errors = append(errors, ValidationError{Field: "security.tpa_fetch_url", Message: msg})
	}

	if sc.TPAFetchEnabled {
		if sc.TPAFetchURL == "" {
			errors = append(errors, ValidationError{
				Field:   "security.tpa_fetch_url",
				Message: "tpa_fetch_enabled requires a tpa_fetch_url (there is no built-in default URL)",
			})
		}
		if sc.TPAActiveRoot == TPARootOperator && len(sc.TPAOperatorSigners) == 0 {
			errors = append(errors, ValidationError{
				Field:   "security.tpa_fetch_enabled",
				Message: "tpa_fetch_enabled with the operator root requires tpa_operator_signers",
			})
		}
	}

	if sc.TPAStaleAfterDays != nil && *sc.TPAStaleAfterDays < 0 {
		errors = append(errors, ValidationError{
			Field:   "security.tpa_stale_after_days",
			Message: "must not be negative (0 disables the stale flag)",
		})
	}
	return errors
}

// tpaFetchURLProblem returns a fixed, value-free description of what is wrong
// with a configured fetch URL, or "" when it is acceptable (including empty,
// which means "no URL"). https is required; http is allowed only for a
// loopback literal or "localhost" (test rigs and LAN-local mirrors behind a
// loopback forwarder). Userinfo, query and fragment are refused: the URL is
// logged by host only and a credential in it would be one typo from a leak.
func tpaFetchURLProblem(raw string) string {
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.Hostname() == "" {
		return "must be an absolute https URL"
	}
	host := u.Hostname()
	switch strings.ToLower(u.Scheme) {
	case "https":
	case "http":
		if !tpaLoopbackHost(host) {
			return "must use https (http is allowed only for localhost or a loopback address)"
		}
	default:
		return "must use https (http is allowed only for localhost or a loopback address)"
	}
	switch {
	case u.User != nil:
		return "must not contain credentials"
	case u.RawQuery != "" || u.ForceQuery || strings.Contains(raw, "?"):
		return "must not contain a query string"
	case u.Fragment != "" || strings.Contains(raw, "#"):
		return "must not contain a fragment"
	}
	return ""
}

// tpaLoopbackHost reports whether host is "localhost" or a loopback IP literal.
func tpaLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// ValidateServerForLoad runs the per-server checks config.Load applies at boot
// (the stdio command-required check, url-required for HTTP protocols, protocol
// and name validity, ...) against a single server and returns only the errors
// attributable to it. Write surfaces that persist a server built outside the
// config loader (e.g. imports) use it so they can never save an entry the next
// startup would refuse to load.
func ValidateServerForLoad(server *ServerConfig) []ValidationError {
	cfg := DefaultConfig()
	cfg.Servers = []*ServerConfig{server}
	const prefix = "mcpServers[0]"
	var out []ValidationError
	for _, e := range cfg.validateDetailedCore() {
		if strings.HasPrefix(e.Field, prefix) {
			out = append(out, e)
		}
	}
	return out
}

// oauthRedirectURIErrors reports every per-server `oauth.redirect_uri` that the
// loopback callback listener cannot honor.
//
// Kept separate from validateDetailedCore because the two callers want opposite
// behavior: a write surface must reject the value (it is a permanent connect
// failure otherwise, with an error that never names redirect_uri), while
// config.Load must tolerate one already on disk and let it fail loudly at
// connect time instead.
func (c *Config) oauthRedirectURIErrors() []ValidationError {
	var errors []ValidationError
	for i, server := range c.Servers {
		if server == nil || server.OAuth == nil {
			continue
		}
		if err := ValidateOAuthCallbackBaseURL(server.OAuth.CallbackBaseURL); err != nil {
			errors = append(errors, ValidationError{
				Field: fmt.Sprintf("mcpServers[%d].oauth.callback_base_url", i), Message: err.Error(),
			})
		}
		if strings.TrimSpace(server.OAuth.RedirectURI) == "" {
			continue
		}
		if _, _, _, err := ParseLoopbackRedirectURI(server.OAuth.RedirectURI); err != nil {
			errors = append(errors, ValidationError{
				Field:   fmt.Sprintf("mcpServers[%d].oauth.redirect_uri", i),
				Message: err.Error(),
			})
		}
	}
	return errors
}

// forwardHeadersErrors reports every per-server `forward_headers` problem
// (Spec 112 FR-005a): an invalid token, wildcard, denied name, duplicate, more
// than 32 entries, or a collision with the same server's static headers.
//
// Write-time only, like oauthRedirectURIErrors: a hand-edited bad entry must
// not brick boot. Load drops such entries via NormalizeForwardHeaders and the
// runtime filter in internal/headerfwd stays the authoritative boundary.
// Messages name headers only, never values.
func (c *Config) forwardHeadersErrors() []ValidationError {
	var errors []ValidationError
	for i, server := range c.Servers {
		if server == nil {
			continue
		}
		errors = append(errors, ForwardHeadersValidationErrors(fmt.Sprintf("mcpServers[%d].forward_headers", i), server.ForwardHeaders, server.Headers)...)
	}
	return errors
}

// ForwardHeadersValidationErrors validates one server's forward_headers
// allowlist against its static headers (Spec 112 FR-005a). It is the shared
// write-time check for ValidateDetailed and the REST/MCP single-server write
// paths. field is the reported ValidationError.Field.
func ForwardHeadersValidationErrors(field string, names []string, static map[string]string) []ValidationError {
	if len(names) == 0 {
		return nil
	}
	var errors []ValidationError
	for _, err := range headerfwd.ValidateNames(names, static) {
		errors = append(errors, ValidationError{Field: field, Message: err.Error()})
	}
	return errors
}

// ForwardHeaderNormalization records one dropped forward_headers entry.
type ForwardHeaderNormalization struct {
	Server  string
	Dropped []string
}

// NormalizeForwardHeaders is the lenient load-time counterpart of
// forwardHeadersErrors (Spec 112 FR-005b): it rewrites each server's allowlist
// in place to the usable canonical names, dropping invalid, denied, duplicate
// and over-cap entries plus names colliding with the server's static headers,
// and reports what it dropped (names only). It never fails. Idempotent and
// nil-safe.
func NormalizeForwardHeaders(cfg *Config) []ForwardHeaderNormalization {
	if cfg == nil {
		return nil
	}
	var out []ForwardHeaderNormalization
	for _, s := range cfg.Servers {
		if s == nil || len(s.ForwardHeaders) == 0 {
			continue
		}
		kept, dropped := headerfwd.NormalizeNames(s.ForwardHeaders)
		var final []string
		for _, n := range kept {
			collides := false
			for k := range s.Headers {
				if strings.EqualFold(k, n) {
					collides = true
					break
				}
			}
			if collides {
				dropped = append(dropped, n)
				continue
			}
			final = append(final, n)
		}
		if len(dropped) > 0 {
			out = append(out, ForwardHeaderNormalization{Server: s.Name, Dropped: dropped})
		}
		s.ForwardHeaders = final
	}
	return out
}

// EnvMCPOAuthEnabled is the process-only environment override for
// Config.MCPOAuthEnabled (Spec 132). Accepts true|1 / false|0; anything else
// is ignored. Never persisted.
const EnvMCPOAuthEnabled = "MCPPROXY_MCP_OAUTH_ENABLED"

// EnvForwardClientHeaders is the environment kill switch for client header
// forwarding (Spec 112 FR-003): false|0|off disables it for the process.
const EnvForwardClientHeaders = "MCPPROXY_FORWARD_CLIENT_HEADERS"

// IsClientHeaderForwardingEnabled reports the resolved global switch: nil means
// enabled, an explicit value wins, and MCPPROXY_FORWARD_CLIENT_HEADERS
// (false|0|off) outranks both on every path (loader, hot reload,
// /config/apply) because the precedence is resolved here.
func (c *Config) IsClientHeaderForwardingEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(EnvForwardClientHeaders))) {
	case "false", "0", "off":
		return false
	}
	if c == nil || c.ForwardClientHeaders == nil {
		return true
	}
	return *c.ForwardClientHeaders
}

func (c *Config) validateDetailedCore() []ValidationError {
	var errors []ValidationError

	// Spec 145 FR-002: remote mode refuses to start (or a reload is rejected)
	// rather than serve a partial surface.
	errors = append(errors, c.remoteOAuthErrors()...)

	// Validate listen address format
	if c.Listen != "" {
		// Check for valid format (host:port or :port)
		if !isValidListenAddr(c.Listen) {
			errors = append(errors, ValidationError{
				Field:   "listen",
				Message: "invalid listen address format (expected host:port or :port)",
			})
		}
	}

	// Validate ToolsLimit range
	if c.ToolsLimit < 1 || c.ToolsLimit > 1000 {
		errors = append(errors, ValidationError{
			Field:   "tools_limit",
			Message: "must be between 1 and 1000",
		})
	}

	// Validate ToolResponseLimit
	if c.ToolResponseLimit < 0 {
		errors = append(errors, ValidationError{
			Field:   "tool_response_limit",
			Message: "cannot be negative",
		})
	}

	// Validate timeout
	if c.CallToolTimeout.Duration() <= 0 {
		errors = append(errors, ValidationError{
			Field:   "call_tool_timeout",
			Message: "must be a positive duration",
		})
	}

	// Validate global discovery/health-check intervals (spec 074, FR-008).
	if e := validateIntervalBound("init_timeout", c.InitTimeout, time.Second, 30*time.Minute); e != nil {
		errors = append(errors, *e)
	}
	if e := validateWakeTimeout("wake_timeout", c.WakeTimeout); e != nil {
		errors = append(errors, *e)
	}
	if e := validateIntervalBound("health_check_interval", c.HealthCheckInterval, 5*time.Second, time.Hour); e != nil {
		errors = append(errors, *e)
	}
	if e := validateIntervalBound("tool_discovery_interval", c.ToolDiscoveryInterval, 30*time.Second, 24*time.Hour); e != nil {
		errors = append(errors, *e)
	}

	// Idle sleep: the same {0} ∪ [1m, 24h] contract applies
	// to all four global duration keys, plus mode and warm-window syntax.
	errors = append(errors, validateIdleSleepFields("",
		c.IdleSleepTimeout, c.MaxLifetime, c.IdleSleepMode,
		c.IdleSleepMin, c.IdleSleepMax, c.IdleSleepWarmWindows)...)

	// HTTP server request deadlines (GH #965). {0} ∪ [1s, 24h]; 0 means
	// "no deadline", which validateIntervalBound already accepts.
	if e := validateIntervalBound("http_read_timeout", c.HTTPReadTimeout, time.Second, 24*time.Hour); e != nil {
		errors = append(errors, *e)
	}
	if e := validateIntervalBound("http_write_timeout", c.HTTPWriteTimeout, time.Second, 24*time.Hour); e != nil {
		errors = append(errors, *e)
	}
	if e := validateIntervalBound("http_idle_timeout", c.HTTPIdleTimeout, time.Second, 24*time.Hour); e != nil {
		errors = append(errors, *e)
	}

	// Concurrency limits, all three scopes after resolution (spec 093, FR-023).
	errors = append(errors, c.validateConcurrency()...)

	// Per-agent-token call budget (issue #1699).
	errors = append(errors, c.AgentTokenRateLimit.validate("agent_token_rate_limit")...)

	// Validate code execution configuration (0 means use default)
	if c.CodeExecutionTimeoutMs != 0 && (c.CodeExecutionTimeoutMs < 1 || c.CodeExecutionTimeoutMs > 600000) {
		errors = append(errors, ValidationError{
			Field:   "code_execution_timeout_ms",
			Message: "must be between 1 and 600000 milliseconds (or 0 for default)",
		})
	}

	if c.CodeExecutionMaxToolCalls < 0 {
		errors = append(errors, ValidationError{
			Field:   "code_execution_max_tool_calls",
			Message: "cannot be negative (0 means unlimited)",
		})
	}

	if c.CodeExecutionPoolSize != 0 && (c.CodeExecutionPoolSize < 1 || c.CodeExecutionPoolSize > 100) {
		errors = append(errors, ValidationError{
			Field:   "code_execution_pool_size",
			Message: "must be between 1 and 100 (or 0 for default)",
		})
	}

	if c.CodeExecutionMaxParallel != 0 && (c.CodeExecutionMaxParallel < 1 || c.CodeExecutionMaxParallel > 32) {
		errors = append(errors, ValidationError{
			Field:   "code_execution_max_parallel",
			Message: "must be between 1 and 32 (or 0 for default)",
		})
	}

	// Validate routing mode (Spec 031)
	if c.RoutingMode != "" {
		validRoutingModes := map[string]bool{
			RoutingModeRetrieveTools: true,
			RoutingModeDirect:        true,
			RoutingModeCodeExecution: true,
		}
		if !validRoutingModes[c.RoutingMode] {
			msg := fmt.Sprintf("invalid routing mode: %s (must be retrieve_tools, direct, or code_execution)", c.RoutingMode)
			// Spec 102 FR-002: "schema_deferred" is the config shape proposed in
			// issue #971. It is not a routing mode here — the same capability is
			// a composition of an existing mode and the new serialization axis.
			// Say so, rather than making the user infer it from a list of three.
			if c.RoutingMode == "schema_deferred" {
				msg += `; "schema_deferred" is not a routing mode — use routing_mode: "direct" with direct_tool_response_mode: "deferred"`
			}
			errors = append(errors, ValidationError{
				Field:   "routing_mode",
				Message: msg,
			})
		}
	}

	// Validate TOON output mode + threshold (spec 084, FR-001). Empty is
	// allowed at the top level (treated as "off"); 0/unset threshold resolves
	// to the default 15.
	if !isValidToonOutput(c.ToonOutput) {
		errors = append(errors, ValidationError{
			Field:   "toon_output",
			Message: fmt.Sprintf("invalid toon_output: %s (must be off, adaptive, or always)", c.ToonOutput),
		})
	}
	if c.ToonMinSavingsPct != 0 && (c.ToonMinSavingsPct < 1 || c.ToonMinSavingsPct > 90) {
		errors = append(errors, ValidationError{
			Field:   "toon_min_savings_pct",
			Message: "must be between 1 and 90 (or 0 for the default 15)",
		})
	}

	// Validate tool response mode (Spec 085). Empty is allowed (= full).
	if c.ToolResponseMode != "" &&
		c.ToolResponseMode != ToolResponseModeFull && c.ToolResponseMode != ToolResponseModeCompact {
		errors = append(errors, ValidationError{
			Field:   "tool_response_mode",
			Message: fmt.Sprintf("invalid tool response mode: %s (must be full or compact)", c.ToolResponseMode),
		})
	}

	// Validate direct-surface response mode (Spec 102 FR-001). Empty is allowed
	// (= full). "compact" is called out because it is the likeliest wrong value:
	// it is legal on the OTHER axis, so an operator who knows tool_response_mode
	// will reach for it here.
	if c.DirectToolResponseMode != "" &&
		c.DirectToolResponseMode != DirectToolResponseModeFull &&
		c.DirectToolResponseMode != DirectToolResponseModeDeferred {
		errors = append(errors, ValidationError{
			Field: "direct_tool_response_mode",
			Message: fmt.Sprintf("invalid direct tool response mode: %s (must be %q or %q)",
				c.DirectToolResponseMode, DirectToolResponseModeFull, DirectToolResponseModeDeferred),
		})
	}

	// Validate update-check channel (Spec 079 FR-012/FR-013). Empty is allowed
	// (resolves to stable); only a non-empty unknown value is invalid.
	if c.UpdateCheck != nil && c.UpdateCheck.Channel != "" &&
		c.UpdateCheck.Channel != UpdateChannelStable && c.UpdateCheck.Channel != UpdateChannelRC {
		errors = append(errors, ValidationError{
			Field:   "update_check.channel",
			Message: fmt.Sprintf("invalid channel: %s (must be %q or %q)", c.UpdateCheck.Channel, UpdateChannelStable, UpdateChannelRC),
		})
	}

	// Validate global isolation mode (MCP-34.2). Empty is allowed (back-compat
	// fallback to the Enabled bool); only a non-empty unknown value is invalid.
	if c.DockerIsolation != nil && !c.DockerIsolation.Mode.IsValid() {
		errors = append(errors, ValidationError{
			Field:   "docker_isolation.mode",
			Message: fmt.Sprintf("invalid isolation mode: %s (must be docker, sandbox, or none)", c.DockerIsolation.Mode),
		})
	}

	// Validate server configurations
	serverNames := make(map[string]bool)
	for i, server := range c.Servers {
		fieldPrefix := fmt.Sprintf("mcpServers[%d]", i)
		if err := ValidateToolArgumentErrorMode(server.ToolArgumentErrorMode); err != nil {
			errors = append(errors, ValidationError{Field: fieldPrefix + ".tool_argument_error_mode", Message: err.Error()})
		}

		// Validate per-server isolation mode override (MCP-34.2).
		if server.Isolation != nil && server.Isolation.Mode != nil && !server.Isolation.Mode.IsValid() {
			errors = append(errors, ValidationError{
				Field:   fmt.Sprintf("%s.isolation.mode", fieldPrefix),
				Message: fmt.Sprintf("invalid isolation mode: %s (must be docker, sandbox, or none)", *server.Isolation.Mode),
			})
		}

		// Validate server name
		if server.Name == "" {
			errors = append(errors, ValidationError{
				Field:   fieldPrefix + ".name",
				Message: "server name is required",
			})
		} else if serverNames[server.Name] {
			errors = append(errors, ValidationError{
				Field:   fieldPrefix + ".name",
				Message: fmt.Sprintf("duplicate server name: %s", server.Name),
			})
		} else if strings.Contains(server.Name, ":") {
			// F6: ':' is the qualified-name separator for prompt aggregation
			// ("server:prompt", manager_prompts.go) and tool routing (CallTool's
			// SplitN ":"). A name containing it makes the first-separator split
			// route to the wrong server, so such a server's prompts/tools can never
			// be reached correctly. Reject it — no working config uses ':' since it
			// has never routed. ('__', the direct-mode display separator, is NOT
			// hard-rejected here for back-compat: it works in retrieve_tools mode
			// and any residual display collision is logged + handled deterministically
			// in buildAggregatedServerPrompts / buildDirectModeTools.)
			errors = append(errors, ValidationError{
				Field:   fieldPrefix + ".name",
				Message: fmt.Sprintf("server name %q must not contain ':' (reserved as the server:tool / server:prompt routing separator)", server.Name),
			})
		} else {
			serverNames[server.Name] = true
		}

		// Validate protocol
		validProtocols := map[string]bool{"stdio": true, "http": true, "sse": true, "streamable-http": true, "auto": true}
		if server.Protocol != "" && !validProtocols[server.Protocol] {
			errors = append(errors, ValidationError{
				Field:   fieldPrefix + ".protocol",
				Message: fmt.Sprintf("invalid protocol: %s (must be stdio, http, sse, streamable-http, or auto)", server.Protocol),
			})
		}

		// Validate stdio server requirements
		if server.Protocol == "stdio" || (server.Protocol == "" && server.Command != "") {
			if server.Command == "" {
				errors = append(errors, ValidationError{
					Field:   fieldPrefix + ".command",
					Message: "command is required for stdio protocol",
				})
			}
			// Validate working directory exists if specified
			if server.WorkingDir != "" {
				if _, err := os.Stat(server.WorkingDir); os.IsNotExist(err) {
					errors = append(errors, ValidationError{
						Field:   fieldPrefix + ".working_dir",
						Message: fmt.Sprintf("directory does not exist: %s", server.WorkingDir),
					})
				}
			}
		}

		// Validate HTTP server requirements
		if server.Protocol == "http" || server.Protocol == "sse" || server.Protocol == "streamable-http" {
			if server.URL == "" {
				errors = append(errors, ValidationError{
					Field:   fieldPrefix + ".url",
					Message: fmt.Sprintf("url is required for %s protocol", server.Protocol),
				})
			}
		}

		// Note: OAuth configuration is optional. client_id is optional (uses Dynamic Client Registration RFC 7591 if empty).
		// ClientSecret can be a secret reference, so we don't validate it as empty.

		// enabled_tools and disabled_tools are mutually exclusive
		if len(server.EnabledTools) > 0 && len(server.DisabledTools) > 0 {
			errors = append(errors, ValidationError{
				Field:   fieldPrefix + ".enabled_tools",
				Message: "enabled_tools and disabled_tools are mutually exclusive; use one or the other",
			})
		}
		// Spec 084: per-server toon_output override. Empty = inherit global.
		if !isValidToonOutput(server.ToonOutput) {
			errors = append(errors, ValidationError{
				Field:   fieldPrefix + ".toon_output",
				Message: fmt.Sprintf("invalid toon_output: %s (must be off, adaptive, or always — or empty to inherit)", server.ToonOutput),
			})
		}

		// Spec 086 / GH #938: per-server trust_mode. EffectiveTrustMode() fails
		// closed to manual on an unrecognized value, so a hand-edited config
		// carrying a typo ("Scan", "yolo") would otherwise behave as manual while
		// every read surface echoed the typo back as if it were a real mode.
		// Surface it as a validation error instead. Empty = inherit (valid).
		if !IsValidTrustMode(server.TrustMode) {
			errors = append(errors, ValidationError{
				Field: fieldPrefix + ".trust_mode",
				Message: fmt.Sprintf("invalid trust_mode: %q (must be one of: %s — or empty to inherit the default)",
					server.TrustMode, strings.Join(ValidTrustModes(), ", ")),
			})
		}

		// Spec 074: per-upstream auth_broker validation + default application.
		// No-op in the personal edition (stub); enforced in the server edition.
		errors = append(errors, validateServerAuthBroker(server, fieldPrefix)...)

		// Spec 074: per-server discovery/health-check interval overrides.
		if e := validateIntervalBound(fieldPrefix+".health_check_interval", server.HealthCheckInterval, 5*time.Second, time.Hour); e != nil {
			errors = append(errors, *e)
		}
		if e := validateIntervalBound(fieldPrefix+".tool_discovery_interval", server.ToolDiscoveryInterval, 30*time.Second, 24*time.Hour); e != nil {
			errors = append(errors, *e)
		}
		// MCP-3322: per-server MCP `initialize` handshake deadline override.
		if e := validateIntervalBound(fieldPrefix+".init_timeout", server.InitTimeout, time.Second, 30*time.Minute); e != nil {
			errors = append(errors, *e)
		}
		if e := validateWakeTimeout(fieldPrefix+".wake_timeout", server.WakeTimeout); e != nil {
			errors = append(errors, *e)
		}
		// Idle sleep: every per-server override is validated with
		// the same rules as its global counterpart.
		errors = append(errors, validateIdleSleepFields(fieldPrefix+".",
			server.IdleSleepTimeout, server.MaxLifetime, server.IdleSleepMode,
			server.IdleSleepMin, server.IdleSleepMax, server.IdleSleepWarmWindows)...)
	}

	// Validate DataDir exists (if specified and not empty).
	// Skip validation if the path still contains unresolved ${...} refs —
	// it will be resolved at a later point or the user will fix the env var.
	if c.DataDir != "" && !strings.Contains(c.DataDir, "${") {
		if _, err := os.Stat(c.DataDir); os.IsNotExist(err) {
			errors = append(errors, ValidationError{
				Field:   "data_dir",
				Message: fmt.Sprintf("directory does not exist: %s", c.DataDir),
			})
		}
	}

	// Validate TLS configuration
	if c.TLS != nil && c.TLS.Enabled {
		if c.TLS.CertsDir != "" {
			if _, err := os.Stat(c.TLS.CertsDir); os.IsNotExist(err) {
				errors = append(errors, ValidationError{
					Field:   "tls.certs_dir",
					Message: fmt.Sprintf("directory does not exist: %s", c.TLS.CertsDir),
				})
			}
		}
		errors = append(errors, validateTLSCertSettings(c.TLS)...)
	}

	// Validate logging configuration
	if c.Logging != nil {
		validLevels := map[string]bool{"trace": true, "debug": true, "info": true, "warn": true, "error": true}
		if c.Logging.Level != "" && !validLevels[c.Logging.Level] {
			errors = append(errors, ValidationError{
				Field:   "logging.level",
				Message: fmt.Sprintf("invalid log level: %s (must be trace, debug, info, warn, or error)", c.Logging.Level),
			})
		}
	}

	// Spec 107 FR-027/FR-039: every trusted_proxies entry must parse as a
	// CIDR or IP on every door (boot, PATCH, /config/apply).
	errors = append(errors, validateTrustedProxies(c)...)
	errors = append(errors, validateSecretFileDirs(c)...)

	// Spec 107 FR-039: the server_edition block is validated (never mutated)
	// on every door — boot, PATCH and /config/apply. No-op in the personal
	// edition (stub); enforced in the server edition.
	errors = append(errors, validateServerEditionConfig(c)...)

	// Spec 107 FR-014/FR-019: audit_log validated (never mutated) on every
	// door - boot, PATCH and /config/apply.
	errors = append(errors, validateAuditLog(c)...)

	errors = append(errors, c.ValidateServices()...)

	// NOTE: profiles (Spec 108 FR-007) are deliberately NOT validated here —
	// see ValidateDetailed's doc comment for why folding it into this
	// function would run ValidateProfiles twice on every boot/reload and
	// change the boot path's error text.

	return errors
}

// validateIntervalBound enforces the tri-state interval contract (spec 074,
// FR-008): nil is fine (inherit), 0s is fine (disabled), and any other value
// must fall within [min, max]. Returns nil when valid, or a ValidationError
// with a human-readable, actionable message.
func validateIntervalBound(field string, d *Duration, minVal, maxVal time.Duration) *ValidationError {
	if d == nil {
		return nil
	}
	v := d.Duration()
	if v == 0 {
		return nil // explicit "disabled"
	}
	if v < minVal || v > maxVal {
		return &ValidationError{
			Field:   field,
			Message: fmt.Sprintf("must be 0s (disabled) or between %s and %s, got %s", minVal, maxVal, v),
		}
	}
	return nil
}

// validateWakeTimeout enforces the wake-budget contract: nil inherits, 0s is
// the default (not "disabled"), and any other value must fall in [1s, 5m].
// The message says what 0 means so a typo reads as a fix, not a new feature.
func validateWakeTimeout(field string, d *Duration) *ValidationError {
	if d == nil {
		return nil
	}
	v := d.Duration()
	if v == 0 {
		return nil // resolves to the 60s default
	}
	if v < minWakeTimeout || v > maxWakeTimeout {
		return &ValidationError{
			Field:   field,
			Message: fmt.Sprintf("must be 0s (use default) or between %s and %s, got %s", minWakeTimeout, maxWakeTimeout, v),
		}
	}
	return nil
}

// validateIdleSleepFields validates one config level's idle-sleep keys. prefix
// is "" for global fields and "mcpServers[i]." for per-server fields, so every
// reported Field names the JSON key the user must edit.
func validateIdleSleepFields(prefix string, timeout, lifetime *Duration, mode string, minVal, maxVal *Duration, windows []IdleWarmWindow) []ValidationError {
	var errs []ValidationError
	for _, key := range []struct {
		name  string
		value *Duration
	}{
		{"idle_sleep_timeout", timeout},
		{"max_lifetime", lifetime},
		{"idle_sleep_min", minVal},
		{"idle_sleep_max", maxVal},
	} {
		if e := validateIntervalBound(prefix+key.name, key.value, minIdleSleepInterval, maxIdleSleepInterval); e != nil {
			errs = append(errs, *e)
		}
	}
	if e := validateIdleSleepMode(prefix+"idle_sleep_mode", mode); e != nil {
		errs = append(errs, *e)
	}
	return append(errs, validateIdleWarmWindows(prefix+"idle_sleep_warm_windows", windows)...)
}

func validateIdleSleepMode(field, mode string) *ValidationError {
	switch mode {
	case "", idleSleepModeFixed, idleSleepModeAdaptive:
		return nil
	}
	return &ValidationError{
		Field:   field,
		Message: fmt.Sprintf("must be %q or %q (or empty to inherit)", idleSleepModeFixed, idleSleepModeAdaptive),
	}
}

func validateIdleWarmWindows(field string, windows []IdleWarmWindow) []ValidationError {
	var errs []ValidationError
	if len(windows) > maxIdleWarmWindows {
		errs = append(errs, ValidationError{
			Field:   field,
			Message: fmt.Sprintf("must contain at most %d windows, got %d", maxIdleWarmWindows, len(windows)),
		})
	}
	for i, w := range windows {
		entry := fmt.Sprintf("%s[%d]", field, i)
		startOK := validIdleSleepClock(w.Start)
		endOK := validIdleSleepClock(w.End)
		if !startOK {
			errs = append(errs, ValidationError{
				Field: entry + ".start", Message: `must be "HH:MM" in 24-hour form`,
			})
		}
		if !endOK {
			errs = append(errs, ValidationError{
				Field: entry + ".end", Message: `must be "HH:MM" in 24-hour form`,
			})
		}
		if startOK && endOK && w.End <= w.Start {
			errs = append(errs, ValidationError{
				Field: entry + ".end", Message: "must be later than start (overnight windows are not supported)",
			})
		}
		if _, err := time.LoadLocation(w.Timezone); err != nil {
			errs = append(errs, ValidationError{
				Field: entry + ".timezone", Message: "must be a valid IANA timezone",
			})
		}
	}
	return errs
}

// validIdleSleepClock accepts exactly "HH:MM" with hour 00-23 and minute 00-59.
func validIdleSleepClock(s string) bool {
	if len(s) != 5 || s[2] != ':' {
		return false
	}
	for _, i := range []int{0, 1, 3, 4} {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return (int(s[0]-'0')*10+int(s[1]-'0')) < 24 && (int(s[3]-'0')*10+int(s[4]-'0')) < 60
}

// isValidListenAddr checks if the listen address format is valid
func isValidListenAddr(addr string) bool {
	// Allow :port format
	if addr != "" && addr[0] == ':' {
		return true
	}
	// Allow host:port format (simple check)
	return addr != "" && (addr[0] != ':' || len(addr) > 1)
}

// Validate validates the configuration (backward compatible)
func (c *Config) Validate() error {
	// Apply defaults FIRST (non-validation logic)
	if c.Listen == "" {
		c.Listen = defaultPort
	}
	if c.ToolsLimit <= 0 {
		c.ToolsLimit = 15
	}
	if c.ToolResponseLimit < 0 {
		c.ToolResponseLimit = 0 // 0 means disabled
	}
	if c.CallToolTimeout.Duration() <= 0 {
		c.CallToolTimeout = Duration(2 * time.Minute) // Default to 2 minutes
	}
	// Apply code execution defaults
	if c.CodeExecutionTimeoutMs <= 0 {
		c.CodeExecutionTimeoutMs = 120000 // 2 minutes (120,000ms)
	}
	if c.CodeExecutionPoolSize <= 0 {
		c.CodeExecutionPoolSize = 10 // 10 JavaScript runtime instances
	}
	if c.CodeExecutionMaxParallel <= 0 {
		c.CodeExecutionMaxParallel = 8 // 8 concurrent upstream calls per call_tools() batch
	}
	// CodeExecutionMaxToolCalls defaults to 0 (unlimited), which is valid

	// Apply routing mode default (Spec 031)
	if c.RoutingMode == "" {
		c.RoutingMode = RoutingModeRetrieveTools
	}

	// Then perform detailed validation.
	//
	// validateDetailedCore(), NOT ValidateDetailed(): a malformed per-server
	// `oauth.redirect_uri` must not brick the boot. Failing the load would take
	// every other server down with it over a field only one server uses, and the
	// value is already surfaced loudly at connect time (internal/oauth returns an
	// explicit "invalid oauth.redirect_uri for server X" error). The write
	// surfaces reject it via ValidateDetailed() instead — that is where the
	// operator is actually typing it.
	errors := c.validateDetailedCore()
	if len(errors) > 0 {
		// Return first error for backward compatibility
		return fmt.Errorf("%s", errors[0].Error())
	}

	// Validate profiles (Spec 057): fatal rules (invalid/reserved/duplicate slug)
	// fail the load; soft rules (unknown/empty servers) are stashed as warnings
	// for the boot path to log via its logger (see ProfileWarnings).
	profileWarnings, profileErr := ValidateProfiles(c)
	if profileErr != nil {
		return profileErr
	}
	c.profileWarnings = profileWarnings

	// Spec 123 FR-020/FR-022: oauth_token_encryption_key is checked for its
	// syntax only. Nothing is read here: the key is resolved where config.db
	// is opened, so commands that never open it and every hot reload keep
	// working while the referenced file is not readable from this process.
	if err := checkOAuthTokenKeySyntax(c.OAuthTokenEncryptionKey); err != nil {
		return err
	}

	// Both key variables set is an error whether or not the config file
	// carries an api_key: one rule, checked on every load.
	if err := checkEnvAPIKeyConflict(); err != nil {
		return err
	}

	if path := os.Getenv(EnvAPIKeyFile); path != "" {
		if err := validateAdminAPIKeyFilePath(c, c.loadConfigPath, path); err != nil {
			return err
		}
	}

	// api_key may itself be a secret reference (api_key: "${file:/run/secrets/k}"),
	// so the key can come from a Docker/Kubernetes secret or a systemd credential
	// without being written into this file.
	if err := resolveAPIKeyRef(c); err != nil {
		return err
	}

	// Handle API key generation if not configured
	// Empty string means authentication disabled, nil means auto-generate
	if c.APIKey == "" {
		// Check the environment for an API key (MCPPROXY_API_KEY_FILE or
		// MCPPROXY_API_KEY; both set is an error). A file that is named but
		// unusable fails the load:
		// continuing would auto-generate a key and save it.
		envKey, err := ResolveEnvAPIKey()
		if err != nil {
			return err
		}
		if envKey.Set {
			// Allow empty string to explicitly disable authentication. A
			// process-only override: no save path may write it into api_key
			// (see process_overrides.go).
			OverrideForProcess(c, FieldAPIKey, OverrideSourceEnv, envKey.Key)
		}
	}

	// Ensure Environment config is not nil
	if c.Environment == nil {
		c.Environment = secureenv.DefaultEnvConfig()
	}

	// Ensure DockerIsolation config is not nil
	if c.DockerIsolation == nil {
		c.DockerIsolation = DefaultDockerIsolationConfig()
	}

	// Ensure TLS config is not nil
	if c.TLS == nil {
		c.TLS = &TLSConfig{
			Enabled:           false, // HTTPS disabled by default, can be enabled via config or env var
			RequireClientCert: false, // mTLS disabled by default
			CertsDir:          "",    // Will default to ${data_dir}/certs
			HSTS:              true,  // HSTS enabled by default
		}
	}

	// Ensure Tokenizer config is not nil
	if c.Tokenizer == nil {
		c.Tokenizer = &TokenizerConfig{
			Enabled:      true,          // Token counting enabled by default
			DefaultModel: "gpt-4",       // Default to GPT-4 tokenization
			Encoding:     "cl100k_base", // Default encoding (GPT-4, GPT-3.5)
		}
	}

	// Ensure IntentDeclaration config is not nil
	if c.IntentDeclaration == nil {
		c.IntentDeclaration = DefaultIntentDeclarationConfig()
	}

	// Ensure Observability config is not nil and has sane cadence defaults
	// (Spec 069). The hot-reload path re-runs Validate, so zeroed fields are
	// repaired rather than disabling persistence/caching entirely.
	if c.Observability == nil {
		c.Observability = DefaultObservabilityConfig()
	}
	if c.Observability.UsageCacheTTL.Duration() <= 0 {
		c.Observability.UsageCacheTTL = Duration(5 * time.Second)
	}
	if c.Observability.UsagePersistInterval.Duration() <= 0 {
		c.Observability.UsagePersistInterval = Duration(30 * time.Second)
	}
	// MCP-32 exporters: fill missing sub-configs (disabled) and repair invalid
	// tracing transport so the OTLP exporter can always construct when enabled.
	if c.Observability.Metrics == nil {
		c.Observability.Metrics = DefaultMetricsExporterConfig()
	}
	if c.Observability.Tracing == nil {
		c.Observability.Tracing = DefaultTracingExporterConfig()
	}
	tr := c.Observability.Tracing
	if tr.Protocol != defaultTracingProtocol && tr.Protocol != "grpc" {
		tr.Protocol = defaultTracingProtocol
	}
	if tr.Endpoint == "" {
		if tr.Protocol == "grpc" {
			tr.Endpoint = defaultTracingGRPCEnd
		} else {
			tr.Endpoint = defaultTracingHTTPEnd
		}
	}
	// Only repair a value the operator actually wrote. Leaving it nil keeps
	// "absent" distinct from "explicitly 0" (#1175); materialising the default
	// here would write the key into every config that never mentioned it.
	if tr.SampleRate != nil && (*tr.SampleRate < 0 || *tr.SampleRate > 1) {
		repaired := defaultTracingSampleRate
		tr.SampleRate = &repaired
	}

	return nil
}

// MarshalJSON implements json.Marshaler interface
func (c *Config) MarshalJSON() ([]byte, error) {
	type Alias Config
	return json.Marshal((*Alias)(c))
}

// UnmarshalJSON implements json.Unmarshaler interface
func (c *Config) UnmarshalJSON(data []byte) error {
	type Alias Config
	aux := &struct {
		*Alias
	}{
		Alias: (*Alias)(c),
	}
	return json.Unmarshal(data, aux)
}

// OAuthConfigChanged checks if OAuth configuration has changed between two configs.
// Returns true if any OAuth field differs (ClientID, Scopes, ExtraParams, etc.)
// oauthBlockIsPolicyOnly reports whether o sets nothing but request-policy
// fields (RefreshReplayEnabled, SkipIssuerValidation): such a block names the
// same credentials as no oauth block at all.
// A block that sets no policy field either (`"oauth": {}`) is not policy-only:
// adding or removing it stays an identity change, as before.
// OAuthBlockOnlySkipsIssuerValidation reports whether o sets nothing but
// skip_issuer_validation (Spec 135 FR-015). Such a block is request policy
// and must not change a server's identity: callers that hash a server treat
// it as no block. Blocks that also set refresh_replay_enabled keep their
// existing identity, so no server's stored history moves.
func OAuthBlockOnlySkipsIssuerValidation(o *OAuthConfig) bool {
	return o != nil && o.SkipIssuerValidation != nil && o.RefreshReplayEnabled == nil && oauthBlockIsPolicyOnly(o)
}

func oauthBlockIsPolicyOnly(o *OAuthConfig) bool {
	if o.RefreshReplayEnabled == nil && o.SkipIssuerValidation == nil {
		return false
	}
	c := *o
	c.RefreshReplayEnabled = nil
	c.SkipIssuerValidation = nil
	// An empty list or map is no setting, as the field compare below treats it.
	if len(c.Scopes) == 0 {
		c.Scopes = nil
	}
	if len(c.ExtraParams) == 0 {
		c.ExtraParams = nil
	}
	return reflect.ValueOf(c).IsZero()
}

func OAuthConfigChanged(old, new *OAuthConfig) bool {
	// Both nil - no change
	if old == nil && new == nil {
		return false
	}

	// One nil, one not - changed, unless the present block holds only
	// policy fields.
	if (old == nil) != (new == nil) {
		present := old
		if present == nil {
			present = new
		}
		return !oauthBlockIsPolicyOnly(present)
	}

	// RefreshReplayEnabled and SkipIssuerValidation are request policy, not
	// credential identity. Changing them replaces the connection
	// (ConnectionEquivalent) without clearing a grant. An oauth block that
	// holds only policy fields is therefore the same identity as no block.
	// Compare the credential/discovery fields below.
	if old.ClientID != new.ClientID ||
		old.ClientSecret != new.ClientSecret ||
		old.RedirectURI != new.RedirectURI ||
		old.CallbackBaseURL != new.CallbackBaseURL ||
		old.PKCEEnabled != new.PKCEEnabled ||
		old.AuthorizationEndpoint != new.AuthorizationEndpoint ||
		old.TokenEndpoint != new.TokenEndpoint ||
		old.RegistrationEndpoint != new.RegistrationEndpoint ||
		old.AuthServerMetadataURL != new.AuthServerMetadataURL {
		return true
	}

	// Compare scopes (order matters for OAuth)
	if len(old.Scopes) != len(new.Scopes) {
		return true
	}
	for i := range old.Scopes {
		if old.Scopes[i] != new.Scopes[i] {
			return true
		}
	}

	// Compare extra params
	if len(old.ExtraParams) != len(new.ExtraParams) {
		return true
	}
	for key, oldVal := range old.ExtraParams {
		newVal, exists := new.ExtraParams[key]
		if !exists || oldVal != newVal {
			return true
		}
	}

	return false
}

// TelemetryConfig controls anonymous usage telemetry (Spec 036, extended in Spec 042).
type TelemetryConfig struct {
	Enabled     *bool  `json:"enabled,omitempty" mapstructure:"enabled"`           // Default: true (opt-out)
	AnonymousID string `json:"anonymous_id,omitempty" mapstructure:"anonymous-id"` // Auto-generated UUIDv4
	Endpoint    string `json:"endpoint,omitempty" mapstructure:"endpoint"`         // Override for testing

	// Spec 042 (Tier 2) additions — all default-zero, all backwards-compatible.
	AnonymousIDCreatedAt string `json:"anonymous_id_created_at,omitempty" mapstructure:"anonymous-id-created-at"` // RFC3339; for annual rotation
	LastReportedVersion  string `json:"last_reported_version,omitempty" mapstructure:"last-reported-version"`     // Upgrade funnel
	LastStartupOutcome   string `json:"last_startup_outcome,omitempty" mapstructure:"last-startup-outcome"`       // success|port_conflict|db_locked|...
	NoticeShown          bool   `json:"notice_shown,omitempty" mapstructure:"notice-shown"`                       // First-run notice flag
}

// IsTelemetryEnabled returns whether telemetry is enabled.
// Respects MCPPROXY_TELEMETRY=false env var override and defaults to true.
func (c *Config) IsTelemetryEnabled() bool {
	if os.Getenv("MCPPROXY_TELEMETRY") == "false" {
		return false
	}
	if c.Telemetry == nil {
		return true // default enabled
	}
	if c.Telemetry.Enabled == nil {
		return true
	}
	return *c.Telemetry.Enabled
}

// GetTelemetryEndpoint returns the telemetry endpoint URL.
func (c *Config) GetTelemetryEndpoint() string {
	if c.Telemetry != nil && c.Telemetry.Endpoint != "" {
		return c.Telemetry.Endpoint
	}
	return "https://telemetry.mcpproxy.app/v1"
}

// GetAnonymousID returns the anonymous telemetry ID if set.
func (c *Config) GetAnonymousID() string {
	if c.Telemetry != nil && c.Telemetry.AnonymousID != "" {
		return c.Telemetry.AnonymousID
	}
	return ""
}

// SecurityConfig represents security scanner configuration (Spec 039)
type SecurityConfig struct {
	ScanTimeoutDefault      Duration `json:"scan_timeout_default,omitempty" mapstructure:"scan-timeout-default" swaggertype:"string"`
	IntegrityCheckInterval  Duration `json:"integrity_check_interval,omitempty" mapstructure:"integrity-check-interval" swaggertype:"string"`
	IntegrityCheckOnRestart bool     `json:"integrity_check_on_restart" mapstructure:"integrity-check-on-restart"`
	ScannerRegistryURL      string   `json:"scanner_registry_url,omitempty" mapstructure:"scanner-registry-url"`
	RuntimeReadOnly         bool     `json:"runtime_read_only" mapstructure:"runtime-read-only"`
	RuntimeTmpfsSize        string   `json:"runtime_tmpfs_size,omitempty" mapstructure:"runtime-tmpfs-size"`

	// Deprecated (Spec 077 US3): migrated on load into DeepScan.DisableNoNewPrivileges
	// (see migrateDeepScanConfig). Retained only so existing configs that still carry
	// the top-level key parse; consumers MUST read the effective value via
	// SecurityConfig.IsDisableNoNewPrivileges. Cleared after migration.
	//
	// ScannerDisableNoNewPrivileges, when true, omits the
	// `--security-opt no-new-privileges` flag from scanner container runs.
	//
	// Background: snap-installed Docker on Ubuntu confines dockerd under the
	// `snap.docker.dockerd` AppArmor profile. When runc tries to transition
	// the container into the inner `docker-default` profile to exec the
	// entrypoint, AppArmor refuses the transition because NO_NEW_PRIVS
	// forbids privilege/profile changes on exec — the result is EPERM
	// ("operation not permitted") and every scanner fails immediately.
	//
	// Set this to true ONLY on hosts hitting that incompatibility. Scanner
	// containers still run with read-only rootfs, tmpfs /tmp, no-network by
	// default, and read-only source mounts, so the marginal isolation loss
	// is small. The preferred fix remains replacing snap docker with a
	// distro-packaged docker.
	ScannerDisableNoNewPrivileges bool `json:"scanner_disable_no_new_privileges,omitempty" mapstructure:"scanner-disable-no-new-privileges"`

	// Deprecated (Spec 077 US3): migrated on load into DeepScan.FetchPackageSource
	// (see migrateDeepScanConfig). Retained only so existing configs that still carry
	// the top-level key parse; consumers MUST read the effective value via
	// SecurityConfig.EffectiveFetchPackageSource. Cleared after migration.
	//
	// ScannerFetchPackageSource controls whether the scanner fetches the
	// PUBLISHED source of package-runner servers (npx/uvx) — without executing
	// it — when no local source is available (no Docker container, no local
	// package cache, no working_dir). This is the primary quarantine/scan
	// target: a quarantined-on-add server is never run locally, so without this
	// the scan degrades to tool-definitions-only (no real source-level
	// analysis). See MCP-2206.
	//
	// Fetching uses `npm pack --ignore-scripts` (npm) and `uv pip download` /
	// `pip download` with `--only-binary=:all:` (Python), which only download +
	// unpack archives and NEVER run install, build, or setup.py — a scanner must
	// not execute the untrusted code it is scanning. The Python
	// `--only-binary=:all:` flag is required because downloading an sdist would
	// invoke its build backend (setup.py); packages with no wheel fall back to
	// tool-definitions-only instead. Extraction is hardened against path
	// traversal and decompression bombs.
	//
	// Default (nil) is ENABLED. Set to false on air-gapped deployments to
	// forbid the scanner's network egress; such servers then fall back to the
	// tool-definitions-only scan with no regression.
	ScannerFetchPackageSource *bool `json:"scanner_fetch_package_source,omitempty" mapstructure:"scanner-fetch-package-source"`

	// TPABundlePath is the filesystem path to the tpa-db scanner-bundle.json
	// the offline TPA scanner runs (spec 086 FR-019: the signature-DB location
	// MUST be configuration-driven, not hardcoded). Empty (the default) runs the
	// corpus embedded in this build.
	//
	// Env override: MCPPROXY_TPA_BUNDLE_PATH. Hot-reloadable — the path is
	// re-read on every config.reloaded event via
	// scanner.Service.ApplySecurityConfig, so a corpus refresh needs no restart.
	// A configured bundle that fails to read/parse/version-check/compile is
	// REFUSED and the previously active corpus stays live (fail-closed, never
	// fail-empty); the reason is logged and surfaced in the security overview's
	// signature_bundle.load_error.
	TPABundlePath string `json:"tpa_bundle_path,omitempty" mapstructure:"tpa-bundle-path"`
	// (see EnvTPABundlePath for the env override that outranks this field)

	// --- Spec 101 US1: signed TPA bundle trust root ---
	//
	// These keys are config-resident ON PURPOSE: the attacker this design
	// defends against can write the bundle path (and possibly the data
	// directory) but not mcp_config.json. None of them has an env alias.

	// RequireSignedBundle makes the detached signature sidecar mandatory for
	// file-dropped bundles (FR-007). Default false (maintainer decision D2):
	// existing unsigned drops keep working, but an unsigned external bundle
	// always runs with DEGRADED coverage (scan-mode auto-approval suspended).
	RequireSignedBundle bool `json:"require_signed_bundle" mapstructure:"require-signed-bundle"`
	// TPAActiveRoot declares which signing authority's bundles may activate
	// (FR-004b): "publisher" (default, the keys embedded in this binary) or
	// "operator" (TPAOperatorSigners). A bundle verified by the other root is
	// refused as authority_not_active, so whoever can write the bundle path
	// cannot choose the authority.
	TPAActiveRoot string `json:"tpa_active_root,omitempty" mapstructure:"tpa-active-root"`
	// TPAOperatorSigners lists operator Ed25519 public keys, each the standard
	// base64 encoding of the 32 raw key bytes (FR-004). Their key ids are the
	// lowercase-hex SHA-256 of those bytes. Malformed or duplicate entries are
	// rejected on write and dropped (with a log) on load.
	TPAOperatorSigners []string `json:"tpa_operator_signers,omitempty" mapstructure:"tpa-operator-signers"`
	// TPAOperatorBaseline seeds the operator authority's anti-downgrade
	// watermark (FR-009b): an operator-signed bundle must carry a sequence
	// ABOVE it (a rollback target may sit at it). It survives a data-directory
	// wipe because it lives here. Absent means the operator authority has no
	// anti-downgrade floor and an active operator bundle runs DEGRADED.
	TPAOperatorBaseline *uint64 `json:"tpa_operator_baseline,omitempty" mapstructure:"tpa-operator-baseline"`
	// TPAOperatorEpoch is the operator authority's trust epoch (FR-005a).
	// Bumping it (after an operator key compromise) re-baselines the operator
	// watermark and retires prior-epoch pins. Absent means 0.
	TPAOperatorEpoch *uint64 `json:"tpa_operator_epoch,omitempty" mapstructure:"tpa-operator-epoch"`

	// --- Spec 087 / Spec 101 US3: daily refresh and optional fetch ---
	//
	// Flat keys, none containing a masked substring (KEY, AUTH, TOKEN, PASS,
	// CERT, SECRET), so GET /api/v1/config returns them verbatim. The trust set
	// a fetched pair is verified against is the Spec 101 one above; there is no
	// per-fetch key.

	// TPARefreshInterval is the cadence of the refresh cycle (the network-free
	// file leg, then the optional fetch leg). Absent or 0 means 24h; the runtime
	// clamps to at least 1h. There is no refresh-enable key: the file leg is
	// idempotent and always on.
	TPARefreshInterval Duration `json:"tpa_refresh_interval,omitempty" mapstructure:"tpa-refresh-interval" swaggertype:"string"`
	// TPAFetchEnabled opts in to the network fetch leg. Default false; the
	// environment override is MCPPROXY_TPA_FETCH_ENABLED (EnvTPAFetchEnabled).
	TPAFetchEnabled bool `json:"tpa_fetch_enabled" mapstructure:"tpa-fetch-enabled"`
	// TPAFetchURL is the channel URL: a GitHub Releases "latest" API URL or a
	// direct bundle URL. Empty (the default) means the fetch leg is off; no URL
	// is compiled into the binary.
	TPAFetchURL string `json:"tpa_fetch_url,omitempty" mapstructure:"tpa-fetch-url"`
	// TPAStaleAfterDays is the age in days after which the active bundle reads
	// as stale. Absent means 30; an explicit 0 disables the stale flag and the
	// doctor stale warning.
	TPAStaleAfterDays *int `json:"tpa_stale_after_days,omitempty" mapstructure:"tpa-stale-after-days"`

	// DeepScan is the opt-in "deep scan" layer (Spec 077 US3). It subsumes the
	// deprecated top-level scanner_fetch_package_source / scanner_disable_no_new_privileges
	// keys (migrated on load) and gates the heavy Docker-based scanners + source
	// extraction. Disabled by default (FR-006): only the deterministic in-process
	// baseline scanner runs. A deep-scan failure NEVER changes the baseline verdict
	// (FR-007/FR-008).
	DeepScan *DeepScanConfig `json:"deep_scan,omitempty" mapstructure:"deep-scan"`

	// AutoBaselineScan is the kill-switch for the AUTOMATIC, informational
	// Pass-1 baseline scan: the free in-process TPA scan mcpproxy runs for every
	// newly admitted server (any trust mode) and, once per installation, over
	// pre-existing servers that have never been scanned.
	//
	// Informational ONLY: the resulting verdict populates the security badge and
	// the scan summary, and NEVER gates quarantine or approval. The
	// trust_mode:"scan" admission gate is a separate path and is unaffected by
	// this flag.
	//
	// Default (nil) is ENABLED. Set to false to suppress every automatic scan
	// (manual scans keep working). Env override: MCPPROXY_AUTO_BASELINE_SCAN,
	// which wins over this field on every path.
	AutoBaselineScan *bool `json:"auto_baseline_scan,omitempty" mapstructure:"auto-baseline-scan" swaggertype:"boolean"`

	// AutoRescanOnChange is the finer switch for the automatic, informational
	// rescan that follows a tool-definition hash change: the in-process TPA scan
	// of the changed (or newly pending) tool, recorded as hold evidence, and a
	// debounced informational server rescan that brings the review screen's scan
	// coverage back to "current".
	//
	// Evidence and freshness ONLY: this switch approves nothing. Under "manual"
	// every change is held for review whatever the verdict (RT-02); under
	// "scan" the gate's own synchronous scan approves a clean change that
	// passes the spec 120 structural gate (spec 119 FR-004), and this switch
	// does not affect that path. Runs in every trust mode except "auto".
	//
	// Default (nil) is ENABLED. It only takes effect while auto_baseline_scan is
	// also enabled, so a user can keep the admission scan and turn off per-change
	// rescans with this key alone. Env override: MCPPROXY_AUTO_RESCAN_ON_CHANGE,
	// which wins over this field on every path.
	AutoRescanOnChange *bool `json:"auto_rescan_on_change,omitempty" mapstructure:"auto-rescan-on-change" swaggertype:"boolean"`
}

// DeepScanConfig configures the opt-in "deep scan" layer (Spec 077 US3):
// Docker-based scanner plugins plus published-package-source extraction. The
// whole layer is off by default; when disabled only the deterministic
// in-process baseline scanner runs and no Docker is invoked. A deep-scan
// failure is surfaced as an informational note and never degrades the baseline
// verdict.
type DeepScanConfig struct {
	// Enabled is the master opt-in for the heavy layer (FR-006). Default false.
	Enabled bool `json:"enabled" mapstructure:"enabled"`

	// FetchPackageSource controls whether the scanner fetches the PUBLISHED
	// source of package-runner servers (npx/uvx) — without executing it — when
	// no local source is available. Absorbs the deprecated top-level
	// scanner_fetch_package_source. Default (nil) is ENABLED within deep scan.
	FetchPackageSource *bool `json:"fetch_package_source,omitempty" mapstructure:"fetch-package-source" swaggertype:"boolean"`

	// DisableNoNewPrivileges, when true, omits the `--security-opt
	// no-new-privileges` flag from scanner container runs (snap-docker/AppArmor
	// escape hatch). Absorbs the deprecated top-level
	// scanner_disable_no_new_privileges. Default false.
	DisableNoNewPrivileges bool `json:"disable_no_new_privileges,omitempty" mapstructure:"disable-no-new-privileges"`

	// Scanners optionally restricts which deep scanners may run under the
	// umbrella (by scanner id). Empty ⇒ all enabled deep scanners are eligible.
	Scanners []string `json:"scanners,omitempty" mapstructure:"scanners"`
}

// IsDeepScanEnabled reports whether the opt-in deep-scan layer is turned on.
// Nil-safe: a nil SecurityConfig or nil DeepScan means disabled (the default).
func (sc *SecurityConfig) IsDeepScanEnabled() bool {
	return sc != nil && sc.DeepScan != nil && sc.DeepScan.Enabled
}

// EffectiveTPABundlePath returns the TPA signature-bundle path the scanner must
// run, or "" to mean "use the corpus embedded in this build" (spec 086 FR-019).
//
// Precedence: MCPPROXY_TPA_BUNDLE_PATH wins over the file value. The env check
// lives HERE, not only in the loader's env-override pass, because config
// objects reach the scanner without ever passing through config.Load — most
// visibly POST /api/v1/config/apply, which would otherwise let a posted
// security.tpa_bundle_path silently defeat the operator's env override on the
// next scanner reconfigure. Nil-safe: a config with no security block still
// honours the env var, and runs the embedded corpus without one.
func (sc *SecurityConfig) EffectiveTPABundlePath() string {
	if env := os.Getenv(EnvTPABundlePath); env != "" {
		return env
	}
	if sc == nil {
		return ""
	}
	return sc.TPABundlePath
}

// TPA signing roots accepted by SecurityConfig.TPAActiveRoot (spec 101 FR-004b).
const (
	TPARootPublisher = "publisher"
	TPARootOperator  = "operator"
)

// IsRequireSignedBundle reports whether file-dropped TPA bundles must carry a
// signature sidecar. Nil-safe; default false (spec 101 D2).
func (sc *SecurityConfig) IsRequireSignedBundle() bool {
	return sc != nil && sc.RequireSignedBundle
}

// EffectiveTPAActiveRoot returns the declared active signing root, defaulting
// to "publisher" (spec 101 FR-004b). An unrecognised value is returned verbatim
// so the loader can refuse every candidate rather than guess.
func (sc *SecurityConfig) EffectiveTPAActiveRoot() string {
	if sc == nil || sc.TPAActiveRoot == "" {
		return TPARootPublisher
	}
	return sc.TPAActiveRoot
}

// EffectiveTPAOperatorSigners returns the configured operator public keys
// (base64), unvalidated. Nil-safe.
func (sc *SecurityConfig) EffectiveTPAOperatorSigners() []string {
	if sc == nil {
		return nil
	}
	return sc.TPAOperatorSigners
}

// EffectiveTPAOperatorBaseline returns the operator baseline and whether one is
// declared (spec 101 FR-009b: absent ⇒ operator authority runs degraded).
func (sc *SecurityConfig) EffectiveTPAOperatorBaseline() (uint64, bool) {
	if sc == nil || sc.TPAOperatorBaseline == nil {
		return 0, false
	}
	return *sc.TPAOperatorBaseline, true
}

// EffectiveTPAOperatorEpoch returns the operator trust epoch, 0 when absent.
func (sc *SecurityConfig) EffectiveTPAOperatorEpoch() uint64 {
	if sc == nil || sc.TPAOperatorEpoch == nil {
		return 0
	}
	return *sc.TPAOperatorEpoch
}

// Defaults for the Spec 087 / Spec 101 US3 refresh keys.
const (
	// DefaultTPARefreshInterval is the refresh cadence when none is configured.
	DefaultTPARefreshInterval = 24 * time.Hour
	// MinTPARefreshInterval is the floor for the refresh cadence (B1). A
	// configured value below it is refused at write time and clamped at read
	// time.
	MinTPARefreshInterval = time.Hour
	// DefaultTPAStaleAfterDays is the stale threshold when none is configured.
	DefaultTPAStaleAfterDays = 30
)

// EffectiveTPARefreshInterval returns the configured refresh cadence: 24h when
// absent or non-positive, and never below MinTPARefreshInterval (a hand-edited
// sub-hour value is clamped, not honoured). Nil-safe. A runtime test seam may
// go lower; this accessor does not.
func (sc *SecurityConfig) EffectiveTPARefreshInterval() time.Duration {
	if sc == nil || sc.TPARefreshInterval <= 0 {
		return DefaultTPARefreshInterval
	}
	if d := sc.TPARefreshInterval.Duration(); d >= MinTPARefreshInterval {
		return d
	}
	return MinTPARefreshInterval
}

// IsTPAFetchEnabled reports whether the optional TPA bundle network fetch is
// on. Default false; nil-safe. MCPPROXY_TPA_FETCH_ENABLED outranks the file
// value on every path (bidirectional: "true"/"1" force on, "false"/"0" force
// off), like EffectiveTPABundlePath. The env is read here and never mirrored
// into the struct or process_overrides.go, so no save path can persist it, and
// it enables only the config-resident URL (the environment cannot redirect the
// fetch).
func (sc *SecurityConfig) IsTPAFetchEnabled() bool {
	switch os.Getenv(EnvTPAFetchEnabled) {
	case "true", "1":
		return true
	case "false", "0":
		return false
	}
	return sc != nil && sc.TPAFetchEnabled
}

// EffectiveTPAFetchURL returns the configured fetch URL, "" when none.
// Nil-safe.
func (sc *SecurityConfig) EffectiveTPAFetchURL() string {
	if sc == nil {
		return ""
	}
	return sc.TPAFetchURL
}

// EffectiveTPAStaleAfterDays returns the stale threshold in days: 30 when
// absent or negative (malformed), 0 (never stale) when explicitly zero.
// Nil-safe.
func (sc *SecurityConfig) EffectiveTPAStaleAfterDays() int {
	if sc == nil || sc.TPAStaleAfterDays == nil || *sc.TPAStaleAfterDays < 0 {
		return DefaultTPAStaleAfterDays
	}
	return *sc.TPAStaleAfterDays
}

// IsAutoBaselineScanEnabled reports whether mcpproxy may run the automatic,
// informational Pass-1 baseline scan (new-server admission scan + the one-shot
// baseline sweep). Default is ENABLED: a nil SecurityConfig, or an unset
// auto_baseline_scan, means on — the scan is free, in-process, and drives no
// gating, so an install that never touched the security block still gets its
// badges populated.
//
// MCPPROXY_AUTO_BASELINE_SCAN outranks the file value on every path (loader,
// hot-reload, /api/v1/config/apply) because the precedence is resolved here
// rather than only in the loader's env pass.
func (sc *SecurityConfig) IsAutoBaselineScanEnabled() bool {
	switch os.Getenv(EnvAutoBaselineScan) {
	case "true", "1":
		return true
	case "false", "0":
		return false
	}
	if sc == nil || sc.AutoBaselineScan == nil {
		return true
	}
	return *sc.AutoBaselineScan
}

// IsAutoRescanOnChangeEnabled reports whether the per-change automatic rescan
// (hold evidence + debounced informational server rescan) is switched on by
// auto_rescan_on_change alone. Default ENABLED; MCPPROXY_AUTO_RESCAN_ON_CHANGE
// outranks the file value on every path. Callers that decide whether to run the
// rescan use IsAutoChangeScanEnabled, which also honours auto_baseline_scan.
func (sc *SecurityConfig) IsAutoRescanOnChangeEnabled() bool {
	switch os.Getenv(EnvAutoRescanOnChange) {
	case "true", "1":
		return true
	case "false", "0":
		return false
	}
	if sc == nil || sc.AutoRescanOnChange == nil {
		return true
	}
	return *sc.AutoRescanOnChange
}

// IsAutoChangeScanEnabled is the gate for the automatic scan that follows a
// tool-definition hash change: the coarse auto_baseline_scan kill switch AND
// the finer auto_rescan_on_change switch must both be on.
func (sc *SecurityConfig) IsAutoChangeScanEnabled() bool {
	return sc.IsAutoBaselineScanEnabled() && sc.IsAutoRescanOnChangeEnabled()
}

// DeepScanScanners returns the optional per-scanner allow-list for the deep-scan
// layer, or nil when unset (all enabled deep scanners are eligible).
func (sc *SecurityConfig) DeepScanScanners() []string {
	if sc != nil && sc.DeepScan != nil {
		return sc.DeepScan.Scanners
	}
	return nil
}

// EffectiveFetchPackageSource resolves the package-source-fetch setting from the
// deep_scan block first, falling back to the deprecated top-level key for
// configs loaded before migration. Nil ⇒ default (enabled).
func (sc *SecurityConfig) EffectiveFetchPackageSource() *bool {
	if sc == nil {
		return nil
	}
	if sc.DeepScan != nil && sc.DeepScan.FetchPackageSource != nil {
		return sc.DeepScan.FetchPackageSource
	}
	return sc.ScannerFetchPackageSource
}

// IsDisableNoNewPrivileges resolves the no-new-privileges escape hatch from the
// deep_scan block first, falling back to the deprecated top-level key.
func (sc *SecurityConfig) IsDisableNoNewPrivileges() bool {
	if sc == nil {
		return false
	}
	if sc.DeepScan != nil && sc.DeepScan.DisableNoNewPrivileges {
		return true
	}
	return sc.ScannerDisableNoNewPrivileges
}

// MigrateDeepScanConfig runs the Spec 077 US3 deep-scan config migration on an
// already-parsed config. LoadFromFile applies it automatically (via
// initializeRegistries); the /api/v1/config/apply path bypasses LoadFromFile, so
// it calls this explicitly to normalize an API-submitted config identically to a
// file load before diffing/saving (SC-007). Idempotent + nil-safe.
func MigrateDeepScanConfig(cfg *Config) {
	migrateDeepScanConfig(cfg)
}

// migrateDeepScanConfig folds the deprecated top-level scanner_fetch_package_source
// and scanner_disable_no_new_privileges keys into the unified security.deep_scan
// block (Spec 077 FR-017) so existing configs load unchanged and behave
// identically after migration (SC-007). The removed auto_scan_quarantined key has
// no struct field, so it is silently ignored on unmarshal (FR-016). Idempotent:
// only fills deep_scan fields left unset, then clears the legacy keys so a
// re-serialized config exposes only the new surface. Runs on every load and
// hot-reload via initializeRegistries.
func migrateDeepScanConfig(cfg *Config) {
	if cfg == nil || cfg.Security == nil {
		return
	}
	sc := cfg.Security
	if sc.ScannerFetchPackageSource == nil && !sc.ScannerDisableNoNewPrivileges {
		return // nothing legacy to migrate
	}
	if sc.DeepScan == nil {
		sc.DeepScan = &DeepScanConfig{}
	}
	if sc.DeepScan.FetchPackageSource == nil && sc.ScannerFetchPackageSource != nil {
		v := *sc.ScannerFetchPackageSource
		sc.DeepScan.FetchPackageSource = &v
	}
	if !sc.DeepScan.DisableNoNewPrivileges && sc.ScannerDisableNoNewPrivileges {
		sc.DeepScan.DisableNoNewPrivileges = true
	}
	// Clear the legacy keys so the migrated config serializes only deep_scan.*.
	sc.ScannerFetchPackageSource = nil
	sc.ScannerDisableNoNewPrivileges = false
}

// AdvertiseUpstreamServersEnabled reports the effective
// advertise_upstream_servers value (default true when unset).
func (c *Config) AdvertiseUpstreamServersEnabled() bool {
	return c == nil || c.AdvertiseUpstreamServers == nil || *c.AdvertiseUpstreamServers
}

// Client features an upstream can be granted (ServerConfig.ClientFeatures).
const (
	ClientFeatureElicitation = "elicitation"
	ClientFeatureSampling    = "sampling"
	ClientFeatureRoots       = "roots"
)

// ClientFeatureNames are the accepted client_features values.
var ClientFeatureNames = []string{ClientFeatureElicitation, ClientFeatureSampling, ClientFeatureRoots}

// ClientFeaturesFor returns the client features server sc may use: the ones it
// lists, or none when it is quarantined or enable_client_features is false.
// Names that are not a client feature grant nothing.
func (c *Config) ClientFeaturesFor(sc *ServerConfig) []string {
	if sc == nil || sc.Quarantined || (c != nil && c.EnableClientFeatures != nil && !*c.EnableClientFeatures) {
		return nil
	}
	var out []string
	for _, name := range ClientFeatureNames {
		if slices.Contains(sc.ClientFeatures, name) {
			out = append(out, name)
		}
	}
	return out
}

// ClientFeaturesValidationErrors validates one server's client_features list.
// Shared by ValidateDetailed and the REST single-server write paths.
func ClientFeaturesValidationErrors(field string, names []string) []ValidationError {
	var errors []ValidationError
	for _, name := range names {
		if !slices.Contains(ClientFeatureNames, name) {
			errors = append(errors, ValidationError{
				Field:   field,
				Message: fmt.Sprintf("unknown client feature %q; accepted: %s", name, strings.Join(ClientFeatureNames, ", ")),
			})
		}
	}
	return errors
}

// clientFeaturesErrors is write-time only, like forwardHeadersErrors: a
// hand-edited bad entry must not brick boot, and it grants nothing.
func (c *Config) clientFeaturesErrors() []ValidationError {
	var errors []ValidationError
	for i, server := range c.Servers {
		if server != nil {
			errors = append(errors, ClientFeaturesValidationErrors(fmt.Sprintf("mcpServers[%d].client_features", i), server.ClientFeatures)...)
		}
	}
	return errors
}

// ApplyDocumentDefaultTrueBools sets the top-level plain bools that default to
// true (enable_prompts, enable_skills) on cfg to what decoding the first JSON
// value of raw, a submitted whole configuration document, over DefaultConfig
// gives: the same answer a config file holding that object loads to. A missing
// key and a JSON null keep the default (true); keys match case-insensitively
// and the last duplicate wins, exactly as encoding/json decodes them; a nested
// object's key of the same name is not the top-level setting. (The server
// edition's file loader can answer differently for a document that also holds
// a removed server_edition key, because it drops that key and re-encodes the
// map; the apply handler refuses such a document before calling this.) It never fails
// a request: when the first value is not an object, or cannot be decoded into
// the two fields, cfg is left exactly as the caller's own decode set it.
func ApplyDocumentDefaultTrueBools(raw []byte, cfg *Config) {
	if cfg == nil {
		return
	}
	trimmed := bytes.TrimLeft(raw, " \t\r\n")
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return
	}
	defaults := DefaultConfig()
	v := struct {
		EnablePrompts bool `json:"enable_prompts"`
		EnableSkills  bool `json:"enable_skills"`
	}{EnablePrompts: defaults.EnablePrompts, EnableSkills: defaults.EnableSkills}
	if err := json.NewDecoder(bytes.NewReader(trimmed)).Decode(&v); err != nil {
		return
	}
	cfg.EnablePrompts = v.EnablePrompts
	cfg.EnableSkills = v.EnableSkills
}
