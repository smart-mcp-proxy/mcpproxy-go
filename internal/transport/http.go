package transport

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/headerfwd"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/oauth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/dialgate"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"go.uber.org/zap"
)

const (
	TransportHTTP           = "http"
	TransportStreamableHTTP = "streamable-http"
	TransportSSE            = "sse"
	TransportStdio          = "stdio"
)

// globalTraceEnabled controls whether HTTP/SSE frame tracing is enabled. It is
// atomic because background reconnects read it while tests (and CLI setup)
// write it.
var globalTraceEnabled atomic.Bool

// SetGlobalTraceEnabled turns HTTP/SSE frame tracing on or off for transports
// created afterwards. Set by CLI flags or other callers.
func SetGlobalTraceEnabled(on bool) { globalTraceEnabled.Store(on) }

// GlobalTraceEnabled reports whether HTTP/SSE frame tracing is enabled.
func GlobalTraceEnabled() bool { return globalTraceEnabled.Load() }

// HTTPError represents detailed HTTP error information for debugging
type HTTPError struct {
	StatusCode int               `json:"status_code"`
	Headers    map[string]string `json:"headers"`
	Body       string            `json:"body"`
	Method     string            `json:"method"`
	URL        string            `json:"url"`
	Err        error             `json:"-"` // Original error
}

func (e *HTTPError) Error() string {
	if e.Body != "" {
		return fmt.Sprintf("HTTP %d %s: %s", e.StatusCode, http.StatusText(e.StatusCode), e.Body)
	}
	return fmt.Sprintf("HTTP %d %s", e.StatusCode, http.StatusText(e.StatusCode))
}

// JSONRPCError represents JSON-RPC specific error information
type JSONRPCError struct {
	Code      int         `json:"code"`
	Message   string      `json:"message"`
	Data      interface{} `json:"data,omitempty"`
	HTTPError *HTTPError  `json:"http_error,omitempty"`
}

func (e *JSONRPCError) Error() string {
	if e.HTTPError != nil {
		return fmt.Sprintf("JSON-RPC Error %d: %s (HTTP: %s)", e.Code, e.Message, e.HTTPError.Error())
	}
	return fmt.Sprintf("JSON-RPC Error %d: %s", e.Code, e.Message)
}

// HTTPResponseDetails captures detailed HTTP response information for debugging
type HTTPResponseDetails struct {
	StatusCode int               `json:"status_code"`
	Headers    map[string]string `json:"headers"`
	Body       string            `json:"body"`
	URL        string            `json:"url"`
	Method     string            `json:"method"`
}

// EnhancedHTTPError creates an HTTPError with full context
func NewHTTPError(statusCode int, body, method, url string, headers map[string]string, originalErr error) *HTTPError {
	return &HTTPError{
		StatusCode: statusCode,
		Headers:    headers,
		Body:       body,
		Method:     method,
		URL:        url,
		Err:        originalErr,
	}
}

// NewJSONRPCError creates a JSONRPCError with optional HTTP context
func NewJSONRPCError(code int, message string, data interface{}, httpErr *HTTPError) *JSONRPCError {
	return &JSONRPCError{
		Code:      code,
		Message:   message,
		Data:      data,
		HTTPError: httpErr,
	}
}

// ErrEndpointDeprecated represents a 410 Gone response indicating the endpoint has been deprecated
type ErrEndpointDeprecated struct {
	URL            string `json:"url"`
	Message        string `json:"message"`
	MigrationGuide string `json:"migration_guide,omitempty"`
	NewEndpoint    string `json:"new_endpoint,omitempty"`
}

func (e *ErrEndpointDeprecated) Error() string {
	if e.NewEndpoint != "" {
		return fmt.Sprintf("endpoint deprecated (410 Gone): %s - migrate to: %s", e.Message, e.NewEndpoint)
	}
	if e.MigrationGuide != "" {
		return fmt.Sprintf("endpoint deprecated (410 Gone): %s - see: %s", e.Message, e.MigrationGuide)
	}
	return fmt.Sprintf("endpoint deprecated (410 Gone): %s", e.Message)
}

// IsEndpointDeprecatedError checks if an error indicates a deprecated endpoint (HTTP 410)
func IsEndpointDeprecatedError(err error) bool {
	if err == nil {
		return false
	}
	_, ok := err.(*ErrEndpointDeprecated)
	return ok
}

// NewEndpointDeprecatedError creates a new ErrEndpointDeprecated from response details
func NewEndpointDeprecatedError(url, message, migrationGuide, newEndpoint string) *ErrEndpointDeprecated {
	return &ErrEndpointDeprecated{
		URL:            url,
		Message:        message,
		MigrationGuide: migrationGuide,
		NewEndpoint:    newEndpoint,
	}
}

// HTTPTransportConfig holds configuration for HTTP transport
type HTTPTransportConfig struct {
	URL          string
	Headers      map[string]string
	OAuthConfig  *client.OAuthConfig
	UseOAuth     bool
	TraceEnabled bool // Enable detailed HTTP/SSE frame tracing
	// RetryAfter, when set, receives the `Retry-After` hints observed on this
	// upstream's rate-limited responses (#1040). mcp-go flattens non-2xx
	// responses into strings, so a RoundTripper is the last place the header
	// still exists. nil disables the wrapper entirely (unchanged behaviour).
	RetryAfter *RetryAfterRecorder

	// HeaderFunc attaches client headers forwarded per call (Spec 112). It
	// reads only the outbound context key that core.Client.CallTool sets, so it
	// emits nothing for initialize, list or reconnect traffic. nil means the
	// default headerfwd.HeaderFunc over Headers.
	HeaderFunc transport.HTTPHeaderFunc
	// ForwardNames returns the live forward_headers allowlist of this server.
	// The trace transport masks those header names (request and response) even
	// when a given request carries no forwarded set (FR-018). May be nil.
	ForwardNames func() []string
	// SecretHeaders knows the static headers whose value came from a secret
	// reference (issue #2396): the trace transport never prints them, and
	// their values are removed from every error the client returns. May be nil.
	SecretHeaders *oauth.SecretHeaders

	// Gate is the upstream instance's retirement barrier (Spec 116 PR4,
	// FR-024). When set, every branch builds on a gated *http.Transport (its
	// dials and connection writes stop when the instance is retired) and the
	// returned client's mcp-go transport is wrapped by dialgate.WrapTransport.
	// nil keeps the ungated transports (tests, tools outside the daemon).
	Gate *dialgate.Gate

	// ClientOptions are applied to the returned mcp-go client when its
	// transport can receive requests from the server (streamable HTTP, not
	// SSE): the handlers that relay them to the calling client (#1964).
	ClientOptions []client.ClientOption
}

// baseTransport returns the http.RoundTripper a branch builds on: the
// instance's gated transport over tuned (or over the default settings when
// tuned is nil), or the historical ungated one without a gate.
func (cfg *HTTPTransportConfig) baseTransport(tuned *http.Transport) http.RoundTripper {
	if cfg.Gate != nil {
		if tuned == nil {
			return cfg.Gate.HTTPTransport()
		}
		return cfg.Gate.Transport(tuned)
	}
	if tuned == nil {
		return http.DefaultTransport
	}
	return tuned
}

// oauthConfigForGate returns the OAuth config handed to mcp-go. With a gate,
// an OAuth config that carries no HTTP client of its own gets the instance's
// gated one, so mcp-go's metadata, registration, token and refresh requests
// never fall back to an ungated default client (FR-024).
func (cfg *HTTPTransportConfig) oauthConfigForGate() client.OAuthConfig {
	oc := *cfg.OAuthConfig
	if cfg.Gate != nil && oc.HTTPClient == nil {
		oc.HTTPClient = cfg.Gate.HTTPClient(30 * time.Second)
		oc.HTTPClient.Transport = oauth.GuardedTransport(oc.HTTPClient.Transport)
		oc.HTTPClient.CheckRedirect = oauth.CredentialCheckRedirect
	}
	return oc
}

// wrapClient re-creates the mcp-go client over the gated transport wrapper
// (FR-023a), with ClientOptions when the transport is bidirectional. mcp-go's
// constructors used here pass no client option, so the rebuilt client is
// equivalent apart from the gate and those options.
func (cfg *HTTPTransportConfig) wrapClient(c *client.Client) *client.Client {
	if c == nil {
		return c
	}
	t := c.GetTransport()
	var opts []client.ClientOption
	if _, ok := t.(transport.BidirectionalInterface); ok {
		opts = cfg.ClientOptions
	}
	if cfg.Gate == nil && len(opts) == 0 {
		return c
	}
	return client.NewClient(dialgate.WrapTransportScrubbed(cfg.Gate, t, cfg.SecretHeaders.Scrubber()), opts...)
}

// upstreamRoundTripper composes the outbound transport wrappers for an upstream
// HTTP/SSE client: frame tracing (opt-in) and the Retry-After recorder (#1040).
// It always WRAPS the given base rather than replacing it, and it sits strictly
// below mcp-go's OAuth handling — the OAuth authorize/token wrappers live above
// this layer and are untouched.
func (cfg *HTTPTransportConfig) upstreamRoundTripper(base http.RoundTripper, logger *zap.Logger) http.RoundTripper {
	rt := base
	if rt == nil {
		rt = cfg.baseTransport(nil)
	}
	if cfg.TraceEnabled {
		lt := NewLoggingTransport(rt, logger)
		lt.maskNames = cfg.ForwardNames
		lt.secrets = cfg.SecretHeaders
		rt = lt
	}
	if cfg.RetryAfter != nil {
		rt = NewRetryAfterTransport(rt, cfg.RetryAfter, logger)
	}
	// Spec 113-c FR-042: the call recorder is the outermost layer, so every
	// branch (plain, headers, trace, Retry-After, OAuth, SSE) reports the
	// status of the response to the request carrying a recorder ctx.
	//
	// Next in: strips forwarded headers from everything but the tools/call
	// request itself (Spec 112 FR-008), before tracing sees the request.
	//
	// The response limit (skills, Spec 125 D2) is outermost of all: it wraps
	// the body the caller reads, after tracing and Retry-After have seen it.
	// A request without a limit in its ctx passes through untouched.
	return newResponseLimitTransport(NewCallRecorderTransport(newForwardGateTransport(rt)))
}

// maxRedirects mirrors net/http's default redirect limit.
const maxRedirects = 10

func sameOrigin(a, b *http.Request) bool {
	return strings.EqualFold(a.URL.Scheme, b.URL.Scheme) &&
		strings.EqualFold(a.URL.Hostname(), b.URL.Hostname()) &&
		effectivePort(a) == effectivePort(b)
}

func effectivePort(r *http.Request) string {
	if p := r.URL.Port(); p != "" {
		return p
	}
	if strings.EqualFold(r.URL.Scheme, "https") {
		return "443"
	}
	return "80"
}

// forwardedRedirectFilter is the http.Client.CheckRedirect for every streamable
// HTTP client (Spec 112 FR-013). Go strips only Authorization and Cookie on a
// cross-origin redirect; a custom forwarded header such as X-Tenant-Id would
// follow a 307/308 anywhere. When the request context carries forwarded
// headers (key B) this deletes those names from a cross-origin redirected
// request. Requests without key B keep Go's default behaviour.
func forwardedRedirectFilter(req *http.Request, via []*http.Request) error {
	if len(via) >= maxRedirects {
		return fmt.Errorf("stopped after %d redirects", maxRedirects)
	}
	if len(via) == 0 {
		return errors.New("redirect without a prior request")
	}
	out, ok := headerfwd.OutboundFrom(req.Context())
	if !ok || out.IsEmpty() {
		return nil
	}
	if !sameOrigin(req, via[0]) {
		for _, n := range out.Names() {
			req.Header.Del(n)
		}
	}
	return nil
}

// streamableHTTPClient builds the *http.Client handed to mcp-go for a
// streamable HTTP upstream. It is always custom so CheckRedirect is present on
// every branch (mcp-go's default client has none), while each branch keeps the
// timeout and base transport it had before Spec 112:
//
//	OAuth:                 no timeout, http.DefaultTransport
//	plain, trace:          180s, dedicated transport
//	plain, no headers:     180s, http.DefaultTransport
//	plain, static headers: no timeout, http.DefaultTransport
//
// Trace and the Retry-After recorder wrap the base as before.
func (cfg *HTTPTransportConfig) streamableHTTPClient(oauthBranch bool, logger *zap.Logger) *http.Client {
	base := cfg.baseTransport(nil)
	timeout := time.Duration(0)
	if !oauthBranch {
		if cfg.TraceEnabled {
			logger.Info("🔍 HTTP TRACE MODE ENABLED - All HTTP traffic will be logged")
			base = cfg.baseTransport(&http.Transport{
				MaxIdleConns:          10,
				IdleConnTimeout:       90 * time.Second,
				ResponseHeaderTimeout: 30 * time.Second,
			})
			timeout = 180 * time.Second
		} else if len(cfg.Headers) == 0 {
			timeout = 180 * time.Second
		}
	}
	return &http.Client{
		Transport:     cfg.upstreamRoundTripper(base, logger),
		Timeout:       timeout,
		CheckRedirect: forwardedRedirectFilter,
	}
}

// headerFunc returns the configured forwarding header func or the default one.
func (cfg *HTTPTransportConfig) headerFunc() transport.HTTPHeaderFunc {
	if cfg.HeaderFunc != nil {
		return cfg.HeaderFunc
	}
	return headerfwd.HeaderFunc(cfg.Headers)
}

// CreateHTTPClient creates a new MCP client using HTTP transport
func CreateHTTPClient(cfg *HTTPTransportConfig) (*client.Client, error) {
	logger := zap.L().Named("transport")

	logger.Error("🚨 TRANSPORT HTTP CLIENT CREATION",
		zap.String("url", cfg.logSafeURL()),
		zap.Bool("oauth_config_nil", cfg.OAuthConfig == nil),
		zap.Bool("use_oauth", cfg.UseOAuth))

	if cfg.URL == "" {
		return nil, fmt.Errorf("no URL specified for HTTP transport")
	}

	logger.Debug("Creating HTTP client",
		zap.String("url", cfg.logSafeURL()),
		zap.Bool("use_oauth", cfg.UseOAuth),
		zap.Bool("has_oauth_config", cfg.OAuthConfig != nil))

	if cfg.UseOAuth && cfg.OAuthConfig != nil {
		// Use OAuth-enabled client with Dynamic Client Registration
		logger.Info("Creating OAuth-enabled streamable HTTP client with Dynamic Client Registration",
			zap.String("url", cfg.logSafeURL()),
			zap.String("redirect_uri", cfg.OAuthConfig.RedirectURI),
			zap.Strings("scopes", cfg.OAuthConfig.Scopes),
			zap.Bool("pkce_enabled", cfg.OAuthConfig.PKCEEnabled))

		logger.Debug("OAuth config details",
			zap.String("client_id", cfg.OAuthConfig.ClientID),
			zap.Bool("has_client_secret", cfg.OAuthConfig.ClientSecret != ""),
			zap.Bool("has_token_store", cfg.OAuthConfig.TokenStore != nil))

		logger.Debug("🔧 About to create OAuth client with mcp-go library",
			zap.String("url", cfg.logSafeURL()),
			zap.String("redirect_uri", cfg.OAuthConfig.RedirectURI))

		logger.Info("Creating OAuth HTTP client with context-based timeout",
			zap.String("url", cfg.logSafeURL()),
			zap.String("note", "Using 30-minute context timeout from tray"))

		// Add detailed logging about the OAuth config and token store
		logger.Info("🔍 OAuth HTTP client creation details",
			zap.String("url", cfg.logSafeURL()),
			zap.String("redirect_uri", cfg.OAuthConfig.RedirectURI),
			zap.Strings("scopes", cfg.OAuthConfig.Scopes),
			zap.Bool("pkce_enabled", cfg.OAuthConfig.PKCEEnabled),
			zap.String("client_id", cfg.OAuthConfig.ClientID),
			zap.Bool("has_token_store", cfg.OAuthConfig.TokenStore != nil))

		// Log if extra params wrapper is active (custom HTTP client configured)
		if cfg.OAuthConfig.HTTPClient != nil {
			logger.Debug("🔧 Using custom HTTP client with OAuth extra params wrapper",
				zap.String("note", "Extra parameters will be injected into OAuth requests"))
		}

		// mcp-go builds the OAuth client's transport itself; OAuthConfig.HTTPClient
		// only covers the OAuth metadata/DCR/token requests, NOT the MCP requests.
		// Passing our own basic client is therefore the only way the Retry-After
		// recorder (#1040) sees a 429 on the MCP endpoint, and the only way the
		// forwarded-header redirect filter (Spec 112) is installed. No Timeout is
		// set, to preserve mcp-go's default for this branch (OAuth flows rely on
		// the caller's context deadline, which can be up to 30 minutes).
		oauthOpts := []transport.StreamableHTTPCOption{
			transport.WithHTTPBasicClient(cfg.streamableHTTPClient(true, logger)),
			// Spec 112: appended unconditionally. mcp-go applies the header func
			// after static headers and the OAuth bearer, so headerfwd's filter
			// (deny list, static-name collision) is what keeps them authoritative.
			transport.WithHTTPHeaderFunc(cfg.headerFunc()),
		}
		// GH #1271: static headers ride along with the bearer. A declared-OAuth
		// server whose non-credential headers (x-goog-user-project, …) used to
		// be sent only by the headers strategy would otherwise lose them once
		// OAuth wins the ladder. mcp-go sets Authorization from the token store
		// AFTER these, so a stale static Authorization never wins.
		if len(cfg.Headers) > 0 {
			logger.Debug("Adding static headers to OAuth HTTP client", zap.Int("header_count", len(cfg.Headers)))
			oauthOpts = append(oauthOpts, transport.WithHTTPHeaders(cfg.Headers))
		}

		client, err := client.NewOAuthStreamableHttpClient(cfg.URL, cfg.oauthConfigForGate(), oauthOpts...)
		if err != nil {
			// #1148 round 4: mcp-go builds this error from url.Parse, and
			// *url.Error quotes the raw URL it was handed.
			logger.Error("Failed to create OAuth client", logSafeErrorField(err))
			return nil, fmt.Errorf("failed to create OAuth client: %w", err)
		}

		logger.Info("✅ OAuth-enabled HTTP client created successfully")
		return cfg.wrapClient(client), nil
	}

	logger.Debug("Creating regular HTTP client", zap.String("url", cfg.logSafeURL()))

	headers := cfg.Headers

	opts := []transport.StreamableHTTPCOption{}
	if len(headers) > 0 {
		logger.Debug("Adding HTTP headers", zap.Int("header_count", len(headers)))
		opts = append(opts, transport.WithHTTPHeaders(headers))
	}

	// Always a custom client so CheckRedirect is installed (Spec 112 FR-013);
	// timeout policy per branch is documented on streamableHTTPClient and is
	// unchanged from #1040. The header func is appended outside the
	// len(headers) branches.
	opts = append(opts,
		transport.WithHTTPBasicClient(cfg.streamableHTTPClient(false, logger)),
		transport.WithHTTPHeaderFunc(cfg.headerFunc()))

	httpTransport, err := transport.NewStreamableHTTP(cfg.URL, opts...)
	if err != nil {
		return nil, fmt.Errorf("failed to create HTTP transport: %w", err)
	}
	return cfg.wrapClient(client.NewClient(httpTransport)), nil
}

// CreateSSEClient creates a new MCP client using SSE transport
func CreateSSEClient(cfg *HTTPTransportConfig) (*client.Client, error) {
	logger := zap.L().Named("transport")

	if cfg.URL == "" {
		return nil, fmt.Errorf("no URL specified for SSE transport")
	}

	logger.Debug("Creating SSE client",
		zap.String("url", cfg.logSafeURL()),
		zap.Bool("use_oauth", cfg.UseOAuth),
		zap.Bool("has_oauth_config", cfg.OAuthConfig != nil))

	if cfg.UseOAuth && cfg.OAuthConfig != nil {
		// Use OAuth-enabled SSE client with Dynamic Client Registration
		logger.Info("Creating OAuth-enabled SSE client with Dynamic Client Registration",
			zap.String("url", cfg.logSafeURL()),
			zap.String("redirect_uri", cfg.OAuthConfig.RedirectURI),
			zap.Strings("scopes", cfg.OAuthConfig.Scopes),
			zap.Bool("pkce_enabled", cfg.OAuthConfig.PKCEEnabled))

		logger.Debug("OAuth SSE config details",
			zap.String("client_id", cfg.OAuthConfig.ClientID),
			zap.Bool("has_client_secret", cfg.OAuthConfig.ClientSecret != ""),
			zap.Bool("has_token_store", cfg.OAuthConfig.TokenStore != nil))

		logger.Info("Creating OAuth SSE client with context-based timeout",
			zap.String("url", cfg.logSafeURL()),
			zap.String("note", "Using 30-minute context timeout from tray"))

		// Add detailed logging about the OAuth config and token store
		logger.Info("🔍 OAuth SSE client creation details",
			zap.String("url", cfg.logSafeURL()),
			zap.String("redirect_uri", cfg.OAuthConfig.RedirectURI),
			zap.Strings("scopes", cfg.OAuthConfig.Scopes),
			zap.Bool("pkce_enabled", cfg.OAuthConfig.PKCEEnabled),
			zap.String("client_id", cfg.OAuthConfig.ClientID),
			zap.Bool("has_token_store", cfg.OAuthConfig.TokenStore != nil))

		// Log if extra params wrapper is active (custom HTTP client configured)
		if cfg.OAuthConfig.HTTPClient != nil {
			logger.Debug("🔧 Using custom HTTP client with OAuth extra params wrapper",
				zap.String("note", "Extra parameters will be injected into OAuth requests"))
		}

		// As in the streamable-HTTP OAuth branch: OAuthConfig.HTTPClient covers
		// only the OAuth metadata/DCR/token calls, so the MCP requests need our
		// own client for the Retry-After recorder to see a 429 (#1040). No
		// Timeout — SSE streams are long-lived by design.
		// Always installed (Spec 113-c): the call recorder must see every
		// tools/call response, whether or not tracing or Retry-After is on.
		var oauthOpts []transport.ClientOption
		oauthOpts = append(oauthOpts, client.WithHTTPClient(&http.Client{
			Transport: cfg.upstreamRoundTripper(cfg.baseTransport(nil), logger),
		}))
		// GH #1271: see the streamable-HTTP twin above.
		if len(cfg.Headers) > 0 {
			logger.Debug("Adding static headers to OAuth SSE client", zap.Int("header_count", len(cfg.Headers)))
			oauthOpts = append(oauthOpts, client.WithHeaders(cfg.Headers))
		}

		client, err := client.NewOAuthSSEClient(cfg.URL, cfg.oauthConfigForGate(), oauthOpts...)
		if err != nil {
			// #1148 round 4: see the streamable-HTTP twin above.
			logger.Error("Failed to create OAuth SSE client", logSafeErrorField(err))
			return nil, fmt.Errorf("failed to create OAuth SSE client: %w", err)
		}

		logger.Info("✅ OAuth-enabled SSE client created successfully")
		return cfg.wrapClient(client), nil
	}

	logger.Debug("Creating regular SSE client", zap.String("url", cfg.logSafeURL()))

	headers := cfg.Headers

	// Create custom HTTP client for SSE - NO Timeout field to allow indefinite streaming
	// The Timeout field covers the entire request duration, which kills long-lived SSE streams
	// Instead, we rely on IdleConnTimeout to detect dead connections
	baseTransport := cfg.baseTransport(&http.Transport{
		MaxIdleConns:        10,
		IdleConnTimeout:     300 * time.Second, // 5 minutes idle before closing
		DisableCompression:  false,
		DisableKeepAlives:   false, // Enable keep-alives for SSE stability
		MaxIdleConnsPerHost: 5,
		// ResponseHeaderTimeout can be used to timeout initial connection, but not ongoing stream
		ResponseHeaderTimeout: 30 * time.Second,
	})

	if cfg.TraceEnabled {
		logger.Info("🔍 SSE TRACE MODE ENABLED - All HTTP traffic and SSE frames will be logged")
	}

	// Tracing and the Retry-After recorder (#1040) both wrap the base transport;
	// the SSE-specific tuning above and the deliberately absent Client.Timeout
	// are unchanged.
	httpClient := &http.Client{
		Transport: cfg.upstreamRoundTripper(baseTransport, logger),
	}

	logger.Info("Creating SSE MCP client with indefinite timeout for long-lived streams",
		zap.String("url", cfg.logSafeURL()),
		zap.Duration("idle_timeout", 300*time.Second),
		zap.Duration("header_timeout", 30*time.Second),
		zap.Int("header_count", len(headers)),
		zap.String("note", "Removed http.Client.Timeout to allow SSE streams longer than 3 minutes"))

	// Enhanced trace-level debugging for SSE transport
	if logger.Core().Enabled(zap.DebugLevel - 1) { // Trace level
		logger.Debug("TRACE SSE TRANSPORT SETUP",
			zap.String("transport_type", "sse"),
			zap.String("url", cfg.logSafeURL()),
			zap.Duration("idle_timeout", 300*time.Second),
			zap.Duration("response_header_timeout", 30*time.Second),
			zap.String("debug_note", "SSE client will establish persistent connection for JSON-RPC over SSE with no overall timeout"))
	}

	sseOpts := []transport.ClientOption{client.WithHTTPClient(httpClient)}
	if len(headers) > 0 {
		logger.Debug("Adding SSE headers", zap.Int("header_count", len(headers)))
		sseOpts = append(sseOpts, client.WithHeaders(headers))
	}

	sseClient, err := client.NewSSEMCPClient(cfg.URL, sseOpts...)
	if err != nil {
		return nil, fmt.Errorf("failed to create SSE client: %w", err)
	}
	return cfg.wrapClient(sseClient), nil
}

// CreateHTTPTransportConfig creates an HTTP transport config from server config
func CreateHTTPTransportConfig(serverConfig *config.ServerConfig, oauthConfig *client.OAuthConfig) *HTTPTransportConfig {
	return &HTTPTransportConfig{
		URL:          serverConfig.URL,
		Headers:      serverConfig.Headers,
		OAuthConfig:  oauthConfig,
		UseOAuth:     oauthConfig != nil,
		TraceEnabled: GlobalTraceEnabled(), // Use global trace flag
		ForwardNames: func() []string { return serverConfig.ForwardHeaders },
	}
}

// DetermineTransportType determines the transport type based on URL and config
func DetermineTransportType(serverConfig *config.ServerConfig) string {
	if serverConfig.Protocol != "" && serverConfig.Protocol != "auto" {
		return serverConfig.Protocol
	}

	// Auto-detect based on command first (highest priority)
	if serverConfig.Command != "" {
		return TransportStdio
	}

	// Auto-detect based on URL
	if serverConfig.URL != "" {
		return TransportStreamableHTTP
	}

	// Default to stdio
	return TransportStdio
}

// logSafeURL renders the configured upstream URL for a LOG FIELD, with its
// credential-bearing query parameters and any userinfo password masked.
//
// Issue #1148 (round 2, finding 8): every HTTP/SSE client creation logged the
// raw cfg.URL — at Error level on the streamable-HTTP path, so it fired on
// every attempt regardless of log level — writing `?token=…` and
// `https://user:pass@host` straight into main.log. internal/upstream/core
// already routes its own connection logging through an identical helper
// (Client.logSafeURL); this is the same fix for the transport layer, which the
// first cut of #1148 missed.
//
// oauth.LogSafeURL leaves scheme, host, path and non-sensitive parameters
// verbatim, so the log field stays as diagnosable as it was. Issue #1158
// (review round 2, finding B6) moved it off the name-rule-only
// RedactURLQueryParams: a credential under an unrecognised parameter name
// survived that rule, and the sibling renderer in internal/oauth documents
// exactly why the name rule alone is not enough.
func (c *HTTPTransportConfig) logSafeURL() string {
	if c == nil {
		return ""
	}
	return oauth.LogSafeURL(c.URL)
}

// logSafeErrorField renders an error as a log field with any URL-embedded
// credential removed.
//
// Issue #1148, round 3: masking the `url` FIELDS was only half of it — a
// net/http error quotes the request URL inside its own message
// (`Post "https://host/mcp?token=…": dial tcp …`), so the credential kept
// reaching the log through zap.Error on the request-failure paths.
//
// #1158 (review round 2): upgraded from RedactSensitiveData to
// ScrubUpstreamText, matching its twin in internal/upstream/core. An error
// string has no enclosing key to judge it by, so the value-shaped detector has
// to run as well — the name rule cannot see `?opaque=ghp_…`. The two helpers
// are the same rule on the same class of text and had drifted apart.
func logSafeErrorField(err error) zap.Field {
	if err == nil {
		return zap.Skip()
	}
	return zap.String("error", oauth.ScrubUpstreamText(err.Error()))
}
