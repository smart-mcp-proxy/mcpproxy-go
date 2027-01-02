package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/commitview"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/diagnostics"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/oauth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/transport"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/dialgate"

	"github.com/mark3labs/mcp-go/client"
	uptransport "github.com/mark3labs/mcp-go/client/transport"
	"go.uber.org/zap"
)

// OAuthParameterError represents a missing or invalid OAuth parameter
type OAuthParameterError struct {
	Parameter   string
	Location    string // "authorization_url" or "token_request"
	Message     string
	OriginalErr error
}

func (e *OAuthParameterError) Error() string {
	return fmt.Sprintf("OAuth provider requires '%s' parameter: %s", e.Parameter, e.Message)
}

func (e *OAuthParameterError) Unwrap() error {
	return e.OriginalErr
}

// ErrOAuthPending represents a deferred OAuth authentication requirement.
// This error indicates that OAuth is required but has been intentionally deferred
// (e.g., for user action via tray UI or CLI) rather than being a connection failure.
type ErrOAuthPending struct {
	ServerName string
	ServerURL  string
	Message    string
	// Probe marks a speculative park (GH #1537): no oauth block, no stored
	// token, and the anonymous attempt never received an HTTP 401. The
	// managed client records it so the reconnect loop re-tries the server
	// periodically rather than waiting forever for a sign-in it may not need.
	Probe bool
}

func (e *ErrOAuthPending) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("OAuth authentication required for %s: %s", e.ServerName, e.Message)
	}
	return fmt.Sprintf("OAuth authentication required for %s - use 'mcpproxy auth login --server=%s' or tray menu", e.ServerName, e.ServerName)
}

// Code attributes a stable diagnostic code so diagnostics.Classify's typed
// fast-path resolves this to an actionable OAuth user-state instead of
// MCPX_UNKNOWN_UNCLASSIFIED. A first-time sign-in maps to OAuthLoginRequired;
// the "stored token broke" variant (connection_oauth.go server-5xx path) maps
// to OAuthReauthRequired. The distinction is carried in the message text so the
// stringified error classifies the same way downstream (e.g. health). MCP-1820.
func (e *ErrOAuthPending) Code() diagnostics.Code {
	lower := strings.ToLower(e.Error())
	if strings.Contains(lower, strings.ToLower(diagnostics.OAuthIssuerChangedText)) {
		return diagnostics.OAuthIssuerChanged
	}
	if strings.Contains(lower, "re-login available") ||
		strings.Contains(lower, "re-authentication required") ||
		strings.Contains(lower, "server error with stored token") {
		return diagnostics.OAuthReauthRequired
	}
	return diagnostics.OAuthLoginRequired
}

// errOAuthFlowCompletedElsewhere is what a strategy returns when it waited on
// a flow another client of the same server owned and that flow succeeded: the
// token is in the store, this client just has to connect again. Contains
// "authorization required" so runAuthStrategies classifies it as an OAuth
// error (retry), and it is never nil — nil would be read as "connected".
func errOAuthFlowCompletedElsewhere(server string) error {
	return fmt.Errorf("OAuth flow for %s completed by another client - authorization required, retry connection to use the stored token", server)
}

// oauthPendingMessage is the operator-facing detail behind a deferred sign-in.
// When the oauth block is what routed the connection here (GH #1271), say so:
// the anonymous probe was skipped on purpose, no request may have been sent,
// and removing the block is the remedy for a server that needs no sign-in.
func (c *Client) oauthPendingMessage() string {
	const base = "login available via Web UI, system tray menu, or 'mcpproxy auth login' CLI command"
	if refused := c.signInRefused.Load(); refused != nil {
		return (*refused).Error() + " (" + base + ")"
	}
	if source := c.issuerSource.Load(); source != nil {
		// Without a stored sign-in nothing was checked yet, but the sign-in
		// this prompt asks for would be refused.
		if refused := oauth.SignInRefused(c.secretsRefused(oauth.ConfigSnapshot(source.config))); refused != nil {
			return refused.Error() + " (" + base + ")"
		}
	}
	if c.oauthRequiredByConfig() {
		return base + " (the server's oauth block declares OAuth, so the anonymous probe was skipped; remove the block if this server needs no sign-in)"
	}
	return base
}

// IsOAuthPending checks if an error is (or wraps) an ErrOAuthPending.
//
// It MUST unwrap: the pending error is raised inside an auth strategy and then
// wrapped twice on its way out — connectHTTP/connectSSE add "all authentication
// strategies failed, last error: %w" and Connect adds "failed to connect: %w".
// With a bare type assertion the check therefore never fired in production, and
// every login-blocked server fell through to the generic error path and was
// re-dialed instead of parked (#1013).
func IsOAuthPending(err error) bool {
	var pending *ErrOAuthPending
	return errors.As(err, &pending)
}

// IsSpeculativeOAuthPending reports whether err wraps an ErrOAuthPending whose
// requirement was never confirmed by the upstream (ErrOAuthPending.Probe).
func IsSpeculativeOAuthPending(err error) bool {
	var pending *ErrOAuthPending
	return errors.As(err, &pending) && pending.Probe
}

// OAuthStartResult contains the result of initiating an OAuth flow.
// Used by Phase 3 (Spec 020) to return auth URL and browser status synchronously.
type OAuthStartResult struct {
	AuthURL       string // The authorization URL for manual use
	BrowserOpened bool   // Whether the browser was successfully opened
	BrowserError  string // Error message if browser opening failed
	CorrelationID string // Unique ID for tracking this OAuth flow

	// done receives exactly one value when the flow's background callback
	// wait ends, then is closed: true when THIS flow's authorization code was
	// exchanged and its token stored, false when the wait ended any other way
	// (refused, failed, timed out, cancelled, listener stopped, instance
	// retired). Nil for a result that started no wait. GH #2193: the manager
	// keys "this login finished" on it, never on a change of the stored
	// token, which a silent refresh or another login also produces.
	done chan bool
}

// Done returns the channel that reports how this flow's callback wait ended
// (see the done field); nil when the flow started no wait, so a select on it
// never fires.
func (r *OAuthStartResult) Done() <-chan bool {
	if r == nil {
		return nil
	}
	return r.done
}

// startCallbackWait runs the background callback wait for a quick flow and
// reports its outcome on result.done.
func (c *Client) startCallbackWait(ctx context.Context, result *OAuthStartResult, release func(), oauthHandler *uptransport.OAuthHandler, codeVerifier, state string, waiter *callbackWaiter) {
	done := make(chan bool, 1)
	result.done = done
	go func() {
		defer close(done)
		defer release()
		done <- c.waitForOAuthCallbackAsync(ctx, oauthHandler, codeVerifier, state, waiter, result.CorrelationID)
	}()
}

// parseOAuthError extracts structured error information from OAuth provider responses
func parseOAuthError(err error, responseBody []byte) error {
	// Try to parse as FastAPI validation error (Runlayer format)
	var fapiErr struct {
		Detail []struct {
			Type  string   `json:"type"`
			Loc   []string `json:"loc"`
			Msg   string   `json:"msg"`
			Input any      `json:"input"`
		} `json:"detail"`
	}

	if json.Unmarshal(responseBody, &fapiErr) == nil && len(fapiErr.Detail) > 0 {
		for _, detail := range fapiErr.Detail {
			if detail.Type == "missing" && len(detail.Loc) >= 2 {
				if detail.Loc[0] == "query" {
					paramName := detail.Loc[1]
					return &OAuthParameterError{
						Parameter:   paramName,
						Location:    "authorization_url",
						Message:     detail.Msg,
						OriginalErr: err,
					}
				}
			}
		}
	}

	// Try to parse as RFC 6749 OAuth error response
	var oauthErr struct {
		Error            string `json:"error"`
		ErrorDescription string `json:"error_description"`
		ErrorURI         string `json:"error_uri"`
	}

	if json.Unmarshal(responseBody, &oauthErr) == nil && oauthErr.Error != "" {
		return fmt.Errorf("OAuth error: %s - %s", oauthErr.Error, oauthErr.ErrorDescription)
	}

	// Fallback to original error
	return err
}

// tryOAuthAuth attempts OAuth authentication
func (c *Client) tryOAuthAuth(ctx context.Context) (oauthErr error) {
	// Spec 123 FR-031: a stored row the configured key cannot decrypt stops
	// the OAuth strategy here, before the flow coordinator, discovery, DCR or
	// a callback server: a login could not overwrite the row, so the
	// connection reports MCPX_OAUTH_TOKEN_UNDECRYPTABLE instead of parking
	// as "login required".
	if err := c.storedOAuthTokenUndecryptable(); err != nil {
		c.logger.Warn("Stored OAuth token cannot be decrypted; not starting an OAuth flow",
			zap.String("server", c.config.Name),
			zap.Error(err))
		return err
	}

	// Use the global OAuth flow coordinator to prevent race conditions
	coordinator := oauth.GetGlobalCoordinator()

	// Try to start a new OAuth flow for this server
	flowCtx, err := coordinator.StartFlow(c.config.Name)
	if err != nil {
		if err == oauth.ErrFlowInProgress {
			// Another flow is already in progress for this server
			// Wait for it to complete instead of starting a new one
			c.logger.Info("⏳ OAuth flow already in progress for this server, waiting for completion",
				zap.String("server", c.config.Name))

			waitErr := coordinator.WaitForFlow(ctx, c.config.Name, oauth.DefaultFlowTimeout)
			if waitErr != nil {
				return fmt.Errorf("waiting for OAuth flow failed: %w", waitErr)
			}

			// Flow completed; the token the owner stored is picked up on the
			// next attempt. This must NOT be nil: runAuthStrategies reads nil as
			// "connected" and Connect would mark a client with no transport as
			// ready (ghost connection). The text matches isOAuthError so the
			// ladder continues/retries instead of aborting.
			c.logger.Info("✅ OAuth flow completed by another goroutine, retrying connection",
				zap.String("server", c.config.Name))
			return errOAuthFlowCompletedElsewhere(c.config.Name)
		}
		return fmt.Errorf("failed to start OAuth flow: %w", err)
	}

	// We own this OAuth flow, make sure to end it when done. oauthErr is the
	// NAMED return so every exit reaches EndFlow with the real outcome — the
	// ErrOAuthPending and retry-with-stored-token returns used to leave it nil,
	// so a concurrent waiter on the same server was told the flow succeeded and
	// reported itself connected without ever building a transport.
	defer func() {
		success := oauthErr == nil
		coordinator.EndFlow(c.config.Name, success, oauthErr)
	}()

	// Update the flow context with the one from the coordinator
	ctx = oauth.WithFlowContext(ctx, flowCtx)
	logger := oauth.CorrelationLoggerWithFlow(ctx, c.logger)

	oauth.LogOAuthFlowStart(logger, c.config.Name, flowCtx.CorrelationID)

	logger.Debug("🚨 OAUTH AUTH FUNCTION CALLED - START")

	// Check if OAuth was recently completed by another client (e.g., tray OAuth, CLI)
	// If so, we should skip the browser flow and try to use the existing tokens
	// This handles cross-process OAuth completion (e.g., CLI completed OAuth, daemon needs to reconnect)
	tokenManager := oauth.GetTokenStoreManager()
	skipBrowserFlow := false

	// First check for valid persisted token directly (handles cross-process OAuth)
	hasTokenPrecheck, hasRefreshPrecheck, tokenExpiredPrecheck, _ := oauth.HasPersistedTokenBound(c.config.Name, c.config.URL, c.storage, c.CredentialBinding())
	if hasTokenPrecheck && !tokenExpiredPrecheck {
		logger.Info("🔄 Valid OAuth token found in persistent storage - will skip browser flow if OAuth error occurs",
			zap.String("server", c.config.Name),
			zap.Bool("has_refresh_token", hasRefreshPrecheck))
		skipBrowserFlow = true
	} else if tokenManager.HasRecentOAuthCompletionBound(c.config.Name, c.CredentialBinding()) {
		// Also check in-memory completion flag (same-process OAuth)
		logger.Info("🔄 OAuth was recently completed in this process but token may be stale",
			zap.String("server", c.config.Name),
			zap.Bool("has_token", hasTokenPrecheck),
			zap.Bool("token_expired", tokenExpiredPrecheck))
	}

	logger.Debug("🔐 Attempting OAuth authentication",
		zap.String("url", c.logSafeURL()))

	// Mark OAuth as in progress (local state, coordinator handles cross-goroutine coordination)
	c.markOAuthInProgress()

	// Check if tokens already exist for this server (both in-memory and persisted)
	hasInMemoryTokens := tokenManager.HasTokenStore(c.config.Name)
	hasPersistedToken, hasRefreshToken, isExpired, _ := oauth.HasPersistedTokenBound(c.config.Name, c.config.URL, c.storage, c.CredentialBinding())
	logger.Info("🔍 HTTP OAuth strategy token status",
		zap.Bool("has_in_memory_token_store", hasInMemoryTokens),
		zap.Bool("has_persisted_token", hasPersistedToken),
		zap.Bool("has_refresh_token", hasRefreshToken),
		zap.Bool("token_expired", isExpired),
		zap.String("strategy", "HTTP OAuth"))

	// If we have a persisted token with refresh_token but it's expired,
	// mcp-go should automatically try to refresh it when we call Start().
	// Log this scenario for debugging.
	if hasPersistedToken && hasRefreshToken && isExpired {
		logger.Info("🔄 Token expired but refresh_token available - mcp-go will attempt automatic refresh",
			zap.String("strategy", "HTTP OAuth"))
	}

	logger.Debug("🔧 Creating OAuth config with resource auto-detection")

	// Create OAuth config with auto-detected extra params (RFC 8707 resource)
	oauthConfig, extraParams, oauthConfigErr := oauth.CreateOAuthConfigWithEnv(c.oauthEnv(ctx), c.config, c.storage, c.oauthLogger())

	c.logger.Debug("OAuth config created",
		zap.Bool("config_nil", oauthConfig == nil),
		zap.Int("extra_params_count", len(extraParams)))

	if oauthConfig == nil {
		c.logger.Error("🚨 OAUTH CONFIG IS NIL - RETURNING ERROR", logSafeErrorField(oauthConfigErr))
		oauthErr = wrapOAuthConfigError(oauthConfigErr)
		return oauthErr
	}

	c.logger.Info("🌟 Starting OAuth authentication flow",
		zap.String("server", c.config.Name),
		zap.String("redirect_uri", oauthConfig.RedirectURI),
		zap.Strings("scopes", oauthConfig.Scopes),
		zap.Bool("pkce_enabled", oauthConfig.PKCEEnabled))

	// Create HTTP transport config with OAuth
	c.logger.Debug("🛠️ Creating HTTP transport config for OAuth")
	httpConfig := c.httpTransportConfig(c.config, oauthConfig)

	c.logger.Debug("🔨 Calling transport.CreateHTTPClient with OAuth config")
	httpClient, err := transport.CreateHTTPClient(httpConfig)
	if err != nil {
		c.logger.Error("💥 Failed to create OAuth HTTP client in transport layer",
			logSafeErrorField(err))
		return fmt.Errorf("failed to create OAuth HTTP client: %w", err)
	}

	c.logger.Debug("✅ HTTP client created, storing in c.client")

	c.logger.Debug("🔗 OAuth HTTP client created, starting connection")
	c.client = httpClient
	c.bindOAuthRefresher(oauthConfig) // Spec 113 FR-002: serialize mcp-go's reactive refresh

	// Add detailed logging before starting the OAuth client
	c.logger.Info("🚀 Starting OAuth client - this should trigger browser opening",
		zap.String("server", c.config.Name),
		zap.String("callback_uri", oauthConfig.RedirectURI))

	// Add debug logging to check environment and system capabilities
	c.logger.Debug("🔍 OAuth environment diagnostics",
		zap.String("DISPLAY", os.Getenv("DISPLAY")),
		zap.String("PATH", os.Getenv("PATH")),
		zap.String("GOOS", runtime.GOOS),
		zap.Bool("has_open_command", hasCommand("open")),
		zap.Bool("has_xdg_open", hasCommand("xdg-open")),
		zap.String("BROWSER", os.Getenv("BROWSER")),
		zap.String("XDG_SESSION_TYPE", os.Getenv("XDG_SESSION_TYPE")),
		zap.String("WAYLAND_DISPLAY", os.Getenv("WAYLAND_DISPLAY")),
		zap.Bool("CI", os.Getenv("CI") != ""),
		zap.Bool("HEADLESS", os.Getenv("HEADLESS") != ""),
		zap.Bool("NO_BROWSER", os.Getenv("NO_BROWSER") != ""),
		zap.String("SSH_CLIENT", os.Getenv("SSH_CLIENT")),
		zap.String("SSH_TTY", os.Getenv("SSH_TTY")))

	// Check for conditions that might prevent browser opening
	browserBlockingConditions := []string{}
	if os.Getenv("CI") != "" {
		browserBlockingConditions = append(browserBlockingConditions, "CI=true")
	}
	if os.Getenv("HEADLESS") != "" {
		browserBlockingConditions = append(browserBlockingConditions, "HEADLESS=true")
	}
	if os.Getenv("NO_BROWSER") != "" {
		browserBlockingConditions = append(browserBlockingConditions, "NO_BROWSER=true")
	}
	if os.Getenv("SSH_CLIENT") != "" || os.Getenv("SSH_TTY") != "" {
		browserBlockingConditions = append(browserBlockingConditions, "SSH_session")
	}
	if runtime.GOOS == osLinux && os.Getenv("DISPLAY") == "" && os.Getenv("WAYLAND_DISPLAY") == "" {
		browserBlockingConditions = append(browserBlockingConditions, "no_GUI_on_linux")
	}

	if len(browserBlockingConditions) > 0 {
		c.logger.Warn("⚠️ Detected conditions that may prevent browser opening",
			zap.String("server", c.config.Name),
			zap.Strings("blocking_conditions", browserBlockingConditions),
			zap.String("recommendation", "You may need to manually open the OAuth URL when prompted"))

		// For remote scenarios, log additional guidance
		if os.Getenv("SSH_CLIENT") != "" || os.Getenv("SSH_TTY") != "" {
			c.logger.Info("📡 Remote SSH session detected - extended OAuth timeout enabled",
				zap.String("server", c.config.Name),
				zap.Duration("timeout", 120*time.Second),
				zap.String("note", "OAuth URL will be displayed for manual opening"))
		}
	}

	// Start the OAuth client and handle OAuth authorization errors properly
	c.logger.Info("🚀 Starting OAuth client - using proper mcp-go OAuth error handling",
		zap.String("server", c.config.Name),
		zap.Duration("callback_timeout", 120*time.Second))

	// Token refresh retry configuration
	refreshConfig := oauth.DefaultRefreshConfig()
	var lastErr error

	// If we have a refresh token, retry Start() with exponential backoff
	// to give mcp-go's automatic token refresh a chance to succeed
	if hasRefreshToken {
		backoff := refreshConfig.InitialBackoff
		for attempt := 1; attempt <= refreshConfig.MaxAttempts; attempt++ {
			oauth.LogClientConnectionAttempt(c.logger, attempt, refreshConfig.MaxAttempts)

			err = c.client.Start(ctx)
			if err == nil {
				oauth.LogClientConnectionSuccess(c.logger, time.Duration(attempt)*backoff)
				lastErr = nil
				break
			}

			// If not an OAuth error, don't retry for token refresh
			if !client.IsOAuthAuthorizationRequiredError(err) {
				c.logger.Error("❌ OAuth client start failed with non-OAuth error",
					zap.String("server", c.config.Name),
					logSafeErrorField(err))
				oauthErr = fmt.Errorf("OAuth client start failed: %w", err)
				return oauthErr
			}

			oauth.LogClientConnectionFailure(c.logger, attempt, err)
			lastErr = err

			// Don't sleep on the last attempt
			if attempt < refreshConfig.MaxAttempts {
				c.logger.Debug("⏳ Waiting before retry",
					zap.String("server", c.config.Name),
					zap.Duration("backoff", backoff),
					zap.Int("attempt", attempt))
				time.Sleep(backoff)
				backoff = min(backoff*2, refreshConfig.MaxBackoff)
			}
		}
	} else {
		// No refresh token, single attempt
		err = c.client.Start(ctx)
		lastErr = err
	}

	// If we still have an error after retries, proceed with browser OAuth flow
	if lastErr != nil {
		// Check if this is an OAuth authorization error that we need to handle manually
		if client.IsOAuthAuthorizationRequiredError(lastErr) {
			// CRITICAL FIX: If we have a valid persisted token (e.g., from CLI OAuth),
			// skip browser flow and return retriable error. The token exists but
			// the mcp-go client needs to pick it up on retry.
			if skipBrowserFlow {
				c.logger.Info("🔄 OAuth authorization error but valid token exists - skipping browser flow",
					zap.String("server", c.config.Name),
					zap.String("tip", "Token should be used on next connection attempt"))

				// Clear in-progress state so retry can proceed
				c.clearOAuthState()

				// Return a retriable error - the managed client will retry and pick up the token
				return fmt.Errorf("OAuth token exists in storage, retry connection to use it: %w", lastErr)
			}

			c.logger.Info("🎯 OAuth authorization required after connection attempts - starting manual OAuth flow",
				zap.String("server", c.config.Name),
				zap.Bool("had_refresh_token", hasRefreshToken))

			// Handle OAuth authorization manually using the example pattern
			if handleErr := c.handleOAuthAuthorization(ctx, lastErr, oauthConfig, extraParams); handleErr != nil {
				c.clearOAuthState() // Clear state on OAuth failure
				oauthErr = fmt.Errorf("OAuth authorization failed: %w", handleErr)
				return oauthErr
			}

			// Retry starting the client after OAuth is complete
			c.logger.Info("🔄 Retrying client start after OAuth authorization",
				zap.String("server", c.config.Name))

			err = c.client.Start(ctx)
			if err != nil {
				c.logger.Error("❌ OAuth client start failed after authorization",
					zap.String("server", c.config.Name),
					logSafeErrorField(err))
				oauthErr = fmt.Errorf("OAuth client start failed after authorization: %w", err)
				return oauthErr
			}

			c.logger.Info("✅ OAuth client start successful after authorization",
				zap.String("server", c.config.Name))
		} else {
			c.logger.Error("❌ OAuth client start failed with non-OAuth error",
				zap.String("server", c.config.Name),
				logSafeErrorField(lastErr))
			oauthErr = fmt.Errorf("OAuth client start failed: %w", lastErr)
			return oauthErr
		}
	}

	c.logger.Info("✅ OAuth client started successfully",
		zap.String("server", c.config.Name))

	c.logger.Info("✅ OAuth setup complete - using proper mcp-go OAuth error handling pattern",
		zap.String("server", c.config.Name))

	// CRITICAL FIX: Test initialize() to verify connection and set serverInfo
	// This ensures consistency with other auth strategies and sets c.serverInfo for ListTools
	c.logger.Debug("🔍 Starting MCP initialization after OAuth setup",
		zap.String("server", c.config.Name))

	if err := c.initialize(ctx); err != nil {
		c.logger.Error("❌ MCP initialization failed after OAuth setup",
			zap.String("server", c.config.Name),
			logSafeErrorField(err))

		// Check if this is a deprecated endpoint error (HTTP 410 Gone)
		// This indicates the server has migrated to a new endpoint URL
		if c.isDeprecatedEndpointError(err) {
			correlationID := ""
			if flowCtx != nil {
				correlationID = flowCtx.CorrelationID
			}
			c.logger.Error("⚠️ ENDPOINT DEPRECATED: Server has migrated to a new URL",
				zap.String("server", c.config.Name),
				zap.String("current_url", c.logSafeURL()), // #1148: query/userinfo credentials
				zap.String("correlation_id", correlationID),
				zap.String("action", "Update the server URL in your configuration"),
				zap.String("hint", "Check the server's documentation or try removing /sse from the URL"),
				logSafeErrorField(err))

			return transport.NewEndpointDeprecatedError(
				c.config.URL,
				fmt.Sprintf("Server '%s' endpoint has been deprecated or removed", c.config.Name),
				"", // migration guide - extracted from error if available
				"", // new endpoint - would need to parse from server response
			)
		}

		// Check if this is an OAuth authorization error that we need to handle manually
		if client.IsOAuthAuthorizationRequiredError(err) {
			c.logger.Info("🎯 OAuth authorization required during MCP init - deferring OAuth for background processing",
				zap.String("server", c.config.Name))

			// For daemon mode, defer OAuth to prevent UI blocking
			// The connection will be retried by the managed client retry logic
			// which will eventually complete OAuth in the background
			if c.isDeferOAuthForTray(ctx) {
				c.logger.Info("⏳ Deferring OAuth to prevent UI blocking - will retry in background",
					zap.String("server", c.config.Name))

				// Log a user-friendly message about OAuth login options
				c.logger.Info("💡 OAuth login available via Web UI, system tray menu, or CLI command",
					zap.String("server", c.config.Name))

				return &ErrOAuthPending{
					ServerName: c.config.Name,
					ServerURL:  c.logSafeURL(),
					Message:    c.oauthPendingMessage(),
					Probe:      c.speculativeOAuthPark(ctx, hasTokenPrecheck),
				}
			}

			// CRITICAL FIX: If we have a valid persisted token, skip browser flow
			if skipBrowserFlow && c.signInRefused.Load() == nil {
				c.logger.Info("🔄 OAuth authorization error during MCP init but valid token exists - skipping browser flow",
					zap.String("server", c.config.Name),
					zap.String("tip", "Token should be used on next connection attempt"))

				// Clear in-progress state so retry can proceed
				c.clearOAuthState()

				// Return a retriable error - the managed client will retry and pick up the token
				return fmt.Errorf("OAuth token exists in storage, retry connection to use it: %w", err)
			}

			// Clear OAuth state before starting manual flow to prevent "already in progress" errors
			c.clearOAuthState()

			// Handle OAuth authorization manually using the example pattern
			if handleErr := c.handleOAuthAuthorization(ctx, err, oauthConfig, extraParams); handleErr != nil {
				c.clearOAuthState() // Clear state on OAuth failure
				oauthErr = fmt.Errorf("OAuth authorization during MCP init failed: %w", handleErr)
				return oauthErr
			}

			// Retry MCP initialization after OAuth is complete
			c.logger.Info("🔄 Retrying MCP initialization after OAuth authorization",
				zap.String("server", c.config.Name))

			if retryErr := c.initialize(ctx); retryErr != nil {
				c.logger.Error("❌ MCP initialization failed after OAuth authorization",
					zap.String("server", c.config.Name),
					logSafeErrorField(retryErr))
				oauthErr = fmt.Errorf("MCP initialize failed after OAuth authorization: %w", retryErr)
				return oauthErr
			}

			c.logger.Info("✅ MCP initialization successful after OAuth authorization",
				zap.String("server", c.config.Name))
		} else if c.isServerSideError(err) && !errors.Is(err, oauth.ErrTokenRefreshTransient) && !skipBrowserFlow {
			// Server returned 5xx (e.g., 500) during MCP initialize.
			// Some servers (e.g., Cloudflare Workers) crash with 500 instead of returning
			// 401 when they receive an invalid/revoked/stale token. Clear the stored token
			// and attempt a fresh browser OAuth flow. A 5xx from the token endpoint
			// during a refresh says nothing about the sign-in and is excluded above:
			// it stays stored and the next reconnect refreshes it.
			c.logger.Warn("⚠️ Server returned 5xx during MCP init - stored token may be invalid, attempting fresh OAuth",
				zap.String("server", c.config.Name),
				logSafeErrorField(err))

			// Clear the stored token so a fresh one can be obtained
			if tokenStore, ok := oauthConfig.TokenStore.(interface{ ClearToken() error }); ok {
				if clearErr := tokenStore.ClearToken(); clearErr != nil {
					c.logger.Warn("Failed to clear stored token",
						zap.String("server", c.config.Name),
						logSafeErrorField(clearErr))
				}
			}

			c.clearOAuthState()

			// For daemon mode, defer to background retry
			if c.isDeferOAuthForTray(ctx) {
				c.logger.Info("⏳ Deferring fresh OAuth to background after server 5xx error",
					zap.String("server", c.config.Name))
				return &ErrOAuthPending{
					ServerName: c.config.Name,
					ServerURL:  c.logSafeURL(),
					Message:    "server error with stored token - re-login available via Web UI, system tray menu, or 'mcpproxy auth login' CLI command",
				}
			}

			// Handle fresh OAuth authorization
			if handleErr := c.handleOAuthAuthorization(ctx, err, oauthConfig, extraParams); handleErr != nil {
				c.clearOAuthState()
				oauthErr = fmt.Errorf("OAuth re-authorization after server 5xx failed: %w", handleErr)
				return oauthErr
			}

			// Retry MCP initialization with fresh token
			if retryErr := c.initialize(ctx); retryErr != nil {
				c.logger.Error("❌ MCP initialization failed after fresh OAuth (server may be down)",
					zap.String("server", c.config.Name),
					logSafeErrorField(retryErr))
				oauthErr = fmt.Errorf("MCP initialize failed after fresh OAuth: %w", retryErr)
				return oauthErr
			}

			c.logger.Info("✅ MCP initialization successful after fresh OAuth re-authorization",
				zap.String("server", c.config.Name))
		} else {
			oauthErr = fmt.Errorf("MCP initialize failed during OAuth strategy: %w", err)
			return oauthErr
		}
	}

	c.logger.Info("✅ MCP initialization completed successfully after OAuth",
		zap.String("server", c.config.Name))

	return nil
}

// trySSEOAuthAuth attempts SSE OAuth authentication
func (c *Client) trySSEOAuthAuth(ctx context.Context) (oauthErr error) {
	// Spec 123 FR-031: a stored row the configured key cannot decrypt stops
	// the OAuth strategy here, before the flow coordinator, discovery, DCR or
	// a callback server: a login could not overwrite the row, so the
	// connection reports MCPX_OAUTH_TOKEN_UNDECRYPTABLE instead of parking
	// as "login required".
	if err := c.storedOAuthTokenUndecryptable(); err != nil {
		c.logger.Warn("Stored OAuth token cannot be decrypted; not starting an OAuth flow",
			zap.String("server", c.config.Name),
			zap.Error(err))
		return err
	}

	// Use the global OAuth flow coordinator to prevent race conditions
	coordinator := oauth.GetGlobalCoordinator()

	// Try to start a new OAuth flow for this server
	flowCtx, err := coordinator.StartFlow(c.config.Name)
	if err != nil {
		if err == oauth.ErrFlowInProgress {
			// Another flow is already in progress for this server
			// Wait for it to complete instead of starting a new one
			c.logger.Info("⏳ SSE OAuth flow already in progress for this server, waiting for completion",
				zap.String("server", c.config.Name))

			waitErr := coordinator.WaitForFlow(ctx, c.config.Name, oauth.DefaultFlowTimeout)
			if waitErr != nil {
				return fmt.Errorf("waiting for SSE OAuth flow failed: %w", waitErr)
			}

			// Flow completed; see the streamable-HTTP twin — never nil here.
			c.logger.Info("✅ SSE OAuth flow completed by another goroutine, retrying connection",
				zap.String("server", c.config.Name))
			return errOAuthFlowCompletedElsewhere(c.config.Name)
		}
		return fmt.Errorf("failed to start SSE OAuth flow: %w", err)
	}

	// We own this OAuth flow, make sure to end it when done. oauthErr is the
	// NAMED return so every exit reaches EndFlow with the real outcome — the
	// ErrOAuthPending and retry-with-stored-token returns used to leave it nil,
	// so a concurrent waiter on the same server was told the flow succeeded and
	// reported itself connected without ever building a transport.
	defer func() {
		success := oauthErr == nil
		coordinator.EndFlow(c.config.Name, success, oauthErr)
	}()

	// Update the flow context with the one from the coordinator
	ctx = oauth.WithFlowContext(ctx, flowCtx)
	logger := oauth.CorrelationLoggerWithFlow(ctx, c.logger)

	oauth.LogOAuthFlowStart(logger, c.config.Name, flowCtx.CorrelationID)

	// Check if OAuth was recently completed by another client (e.g., tray OAuth, CLI)
	// This handles cross-process OAuth completion (e.g., CLI completed OAuth, daemon needs to reconnect)
	tokenManager := oauth.GetTokenStoreManager()
	skipBrowserFlow := false

	// First check for valid persisted token directly (handles cross-process OAuth)
	hasTokenPrecheck, hasRefreshPrecheck, tokenExpiredPrecheck, _ := oauth.HasPersistedTokenBound(c.config.Name, c.config.URL, c.storage, c.CredentialBinding())
	if hasTokenPrecheck && !tokenExpiredPrecheck {
		logger.Info("🔄 Valid OAuth token found in persistent storage - will skip browser flow if OAuth error occurs",
			zap.String("server", c.config.Name),
			zap.Bool("has_refresh_token", hasRefreshPrecheck))
		skipBrowserFlow = true
	} else if tokenManager.HasRecentOAuthCompletionBound(c.config.Name, c.CredentialBinding()) {
		// Also check in-memory completion flag (same-process OAuth)
		logger.Info("🔄 SSE OAuth was recently completed in this process but token may be stale",
			zap.String("server", c.config.Name),
			zap.Bool("has_token", hasTokenPrecheck),
			zap.Bool("token_expired", tokenExpiredPrecheck))
	}

	logger.Debug("🔐 Attempting SSE OAuth authentication",
		zap.String("url", c.logSafeURL()))

	// Mark OAuth as in progress
	c.markOAuthInProgress()

	// Check if tokens already exist for this server (both in-memory and persisted)
	hasInMemoryTokens := tokenManager.HasTokenStore(c.config.Name)
	hasPersistedToken, hasRefreshToken, isExpired, _ := oauth.HasPersistedTokenBound(c.config.Name, c.config.URL, c.storage, c.CredentialBinding())
	logger.Info("🔍 SSE OAuth strategy token status",
		zap.Bool("has_in_memory_token_store", hasInMemoryTokens),
		zap.Bool("has_persisted_token", hasPersistedToken),
		zap.Bool("has_refresh_token", hasRefreshToken),
		zap.Bool("token_expired", isExpired),
		zap.String("strategy", "SSE OAuth"))

	// If we have a persisted token with refresh_token but it's expired,
	// mcp-go should automatically try to refresh it when we call Start().
	// Log this scenario for debugging.
	if hasPersistedToken && hasRefreshToken && isExpired {
		logger.Info("🔄 Token expired but refresh_token available - mcp-go will attempt automatic refresh",
			zap.String("strategy", "SSE OAuth"))
	}

	// Create OAuth config with auto-detected extra params (RFC 8707 resource)
	oauthConfig, extraParams, oauthConfigErr := oauth.CreateOAuthConfigWithEnv(c.oauthEnv(ctx), c.config, c.storage, c.oauthLogger())
	if oauthConfig == nil {
		c.logger.Error("🚨 Failed to create OAuth config", logSafeErrorField(oauthConfigErr))
		oauthErr = wrapOAuthConfigError(oauthConfigErr)
		return oauthErr
	}

	c.logger.Info("🌟 Starting SSE OAuth authentication flow",
		zap.String("server", c.config.Name),
		zap.String("redirect_uri", oauthConfig.RedirectURI),
		zap.Strings("scopes", oauthConfig.Scopes),
		zap.Bool("pkce_enabled", oauthConfig.PKCEEnabled))

	// Create SSE transport config with OAuth
	c.logger.Debug("🛠️ Creating SSE transport config for OAuth")
	httpConfig := c.httpTransportConfig(c.config, oauthConfig)

	c.logger.Debug("🔨 Calling transport.CreateSSEClient with OAuth config")
	sseClient, err := transport.CreateSSEClient(httpConfig)
	if err != nil {
		c.logger.Error("💥 Failed to create OAuth SSE client in transport layer",
			logSafeErrorField(err))
		return fmt.Errorf("failed to create OAuth SSE client: %w", err)
	}

	c.logger.Debug("✅ SSE client created, storing in c.client")

	c.logger.Debug("🔗 OAuth SSE client created, starting connection")
	c.client = sseClient
	c.bindOAuthRefresher(oauthConfig) // Spec 113 FR-002: serialize mcp-go's reactive refresh

	c.watchSSEStream(sseClient, "sse-oauth")

	// Add detailed logging before starting the OAuth client
	c.logger.Info("🚀 Starting OAuth SSE client - this should trigger browser opening",
		zap.String("server", c.config.Name),
		zap.String("callback_uri", oauthConfig.RedirectURI))

	// Add debug logging to check environment and system capabilities
	c.logger.Debug("🔍 SSE OAuth environment diagnostics",
		zap.String("DISPLAY", os.Getenv("DISPLAY")),
		zap.String("PATH", os.Getenv("PATH")),
		zap.String("GOOS", runtime.GOOS),
		zap.Bool("has_open_command", hasCommand("open")),
		zap.Bool("has_xdg_open", hasCommand("xdg-open")),
		zap.String("BROWSER", os.Getenv("BROWSER")),
		zap.String("XDG_SESSION_TYPE", os.Getenv("XDG_SESSION_TYPE")),
		zap.String("WAYLAND_DISPLAY", os.Getenv("WAYLAND_DISPLAY")),
		zap.Bool("CI", os.Getenv("CI") != ""),
		zap.Bool("HEADLESS", os.Getenv("HEADLESS") != ""))

	// Detect conditions that might prevent browser opening
	var browserBlockingConditions []string
	if os.Getenv("CI") != "" {
		browserBlockingConditions = append(browserBlockingConditions, "CI=true")
	}
	if os.Getenv("HEADLESS") != "" {
		browserBlockingConditions = append(browserBlockingConditions, "HEADLESS=true")
	}
	if os.Getenv("NO_BROWSER") != "" {
		browserBlockingConditions = append(browserBlockingConditions, "NO_BROWSER=true")
	}
	if os.Getenv("SSH_CLIENT") != "" || os.Getenv("SSH_TTY") != "" {
		browserBlockingConditions = append(browserBlockingConditions, "SSH_session")
	}
	if runtime.GOOS == osLinux && os.Getenv("DISPLAY") == "" && os.Getenv("WAYLAND_DISPLAY") == "" {
		browserBlockingConditions = append(browserBlockingConditions, "no_GUI_on_linux")
	}

	if len(browserBlockingConditions) > 0 {
		c.logger.Warn("⚠️ Detected conditions that may prevent browser opening for SSE OAuth",
			zap.String("server", c.config.Name),
			zap.Strings("blocking_conditions", browserBlockingConditions),
			zap.String("recommendation", "You may need to manually open the OAuth URL when prompted"))

		// For remote scenarios, log additional guidance
		if os.Getenv("SSH_CLIENT") != "" || os.Getenv("SSH_TTY") != "" {
			c.logger.Info("📡 Remote SSH session detected - extended OAuth timeout enabled",
				zap.String("server", c.config.Name),
				zap.Duration("timeout", 120*time.Second),
				zap.String("note", "OAuth URL will be displayed for manual opening"))
		}
	}

	// Start the OAuth client and handle OAuth authorization errors properly
	c.logger.Info("🚀 Starting SSE OAuth client - using proper mcp-go OAuth error handling",
		zap.String("server", c.config.Name),
		zap.Duration("callback_timeout", 120*time.Second))

	// Start the client with persistent context so SSE stream keeps running
	// even if the connect context is short-lived (same as stdio transport).
	// SSE stream runs in a background goroutine and needs context to stay alive.
	persistentCtx := c.Gate().Context() // Spec 116 PR4: cancelled when the instance is retired
	c.logger.Debug("🔍 Starting SSE OAuth client with persistent context",
		zap.String("server", c.config.Name))

	// Token refresh retry configuration
	refreshConfig := oauth.DefaultRefreshConfig()
	var lastErr error

	// If we have a refresh token, retry Start() with exponential backoff
	// to give mcp-go's automatic token refresh a chance to succeed
	if hasRefreshToken {
		backoff := refreshConfig.InitialBackoff
		for attempt := 1; attempt <= refreshConfig.MaxAttempts; attempt++ {
			oauth.LogClientConnectionAttempt(c.logger, attempt, refreshConfig.MaxAttempts)

			err = c.client.Start(persistentCtx)
			if err == nil {
				oauth.LogClientConnectionSuccess(c.logger, time.Duration(attempt)*backoff)
				lastErr = nil
				break
			}

			// If not an OAuth error, don't retry for token refresh
			if !client.IsOAuthAuthorizationRequiredError(err) {
				c.logger.Error("❌ SSE OAuth client start failed with non-OAuth error",
					zap.String("server", c.config.Name),
					logSafeErrorField(err))
				oauthErr = fmt.Errorf("SSE OAuth client start failed: %w", err)
				return oauthErr
			}

			oauth.LogClientConnectionFailure(c.logger, attempt, err)
			lastErr = err

			// Don't sleep on the last attempt
			if attempt < refreshConfig.MaxAttempts {
				c.logger.Debug("⏳ Waiting before retry",
					zap.String("server", c.config.Name),
					zap.Duration("backoff", backoff),
					zap.Int("attempt", attempt))
				time.Sleep(backoff)
				backoff = min(backoff*2, refreshConfig.MaxBackoff)
			}
		}
	} else {
		// No refresh token, single attempt
		err = c.client.Start(persistentCtx)
		lastErr = err
	}

	// If we still have an error after retries, proceed with browser OAuth flow
	if lastErr != nil {
		// Check if this is an OAuth authorization error that we need to handle manually
		if client.IsOAuthAuthorizationRequiredError(lastErr) {
			// CRITICAL FIX: If we have a valid persisted token (e.g., from CLI OAuth),
			// skip browser flow and return retriable error. The token exists but
			// the mcp-go client needs to pick it up on retry.
			// The stored token is not for this server any more (Spec 135): a
			// retry would be refused again, without the reason.
			if skipBrowserFlow && c.signInRefused.Load() == nil {
				c.logger.Info("🔄 SSE OAuth authorization error but valid token exists - skipping browser flow",
					zap.String("server", c.config.Name),
					zap.String("tip", "Token should be used on next connection attempt"))

				// Clear in-progress state so retry can proceed
				c.clearOAuthState()

				// Return a retriable error - the managed client will retry and pick up the token
				return fmt.Errorf("OAuth token exists in storage, retry connection to use it: %w", lastErr)
			}

			// mcp-go's SSE Start() asks the token store BEFORE opening the
			// stream, so a declared-OAuth SSE server with no token lands here on
			// every automatic connect (GH #1271 made that reachable; before, the
			// anonymous probe won first). Mirror the streamable-HTTP init path:
			// park in PendingAuth for the daemon instead of a background browser,
			// and clear the in-progress mark set above — handleOAuthAuthorization
			// refuses with "already in progress" otherwise.
			if c.isDeferOAuthForTray(ctx) {
				c.logger.Info("⏳ Deferring SSE OAuth to prevent UI blocking - will retry in background",
					zap.String("server", c.config.Name))
				return &ErrOAuthPending{
					ServerName: c.config.Name,
					ServerURL:  c.logSafeURL(),
					Message:    c.oauthPendingMessage(),
					Probe:      c.speculativeOAuthPark(ctx, hasTokenPrecheck),
				}
			}

			c.logger.Info("🎯 SSE OAuth authorization required after connection attempts - starting manual OAuth flow",
				zap.String("server", c.config.Name),
				zap.Bool("had_refresh_token", hasRefreshToken))

			c.clearOAuthState()

			// Handle OAuth authorization manually using the example pattern
			if handleErr := c.handleOAuthAuthorization(ctx, lastErr, oauthConfig, extraParams); handleErr != nil {
				c.clearOAuthState() // Clear state on OAuth failure
				oauthErr = fmt.Errorf("SSE OAuth authorization failed: %w", handleErr)
				return oauthErr
			}

			// Retry starting the client after OAuth is complete
			c.logger.Info("🔄 Retrying SSE client start after OAuth authorization",
				zap.String("server", c.config.Name))

			err = c.client.Start(persistentCtx)
			if err != nil {
				c.logger.Error("❌ SSE OAuth client start failed after authorization",
					zap.String("server", c.config.Name),
					logSafeErrorField(err))
				oauthErr = fmt.Errorf("SSE OAuth client start failed after authorization: %w", err)
				return oauthErr
			}

			c.logger.Info("✅ SSE OAuth client start successful after authorization",
				zap.String("server", c.config.Name))
		} else {
			c.logger.Error("❌ SSE OAuth client start failed with non-OAuth error",
				zap.String("server", c.config.Name),
				logSafeErrorField(lastErr))
			oauthErr = fmt.Errorf("SSE OAuth client start failed: %w", lastErr)
			return oauthErr
		}
	}

	c.logger.Info("✅ SSE OAuth client started successfully",
		zap.String("server", c.config.Name))

	// CRITICAL FIX: Test initialize() to detect OAuth errors during auth strategy phase
	// This ensures OAuth strategy will be tried if SSE OAuth fails during MCP initialization
	// Use caller's context for initialize() to respect timeouts
	if err := c.initialize(ctx); err != nil {
		oauthErr = fmt.Errorf("MCP initialize failed during SSE OAuth strategy: %w", err)
		return oauthErr
	}

	return nil
}

// isOAuthError checks if the error is OAuth-related (actual authentication failure)
func (c *Client) isOAuthError(err error) bool {
	if err == nil {
		return false
	}

	errStr := err.Error()
	oauthErrors := []string{
		"invalid_token",
		"invalid_grant",
		"access_denied",
		"unauthorized",
		"401", // HTTP 401 Unauthorized
		"Missing or invalid access token",
		"OAuth authentication failed",
		"oauth timeout",
		"oauth error",
		"no valid token available", // Transport layer token check
		"authorization required",   // Generic authorization needed
	}

	for _, oauthErr := range oauthErrors {
		if containsString(errStr, oauthErr) {
			return true
		}
	}

	return false
}

// handleOAuthAuthorization handles the manual OAuth flow.
func (c *Client) handleOAuthAuthorization(ctx context.Context, authErr error, oauthConfig *client.OAuthConfig, extraParams map[string]string) error {
	// Stand down while the user is completing a manual sign-in for this server
	// (issue #975). A background reconnect that starts its own flow here opens a
	// second browser tab and mints a second state; the callback is still routed
	// correctly, but the competing flow is pure noise. Checking a flag is
	// non-blocking, so the reconnect path cannot deadlock on it.
	if !c.isManualOAuthFlow(ctx) && oauth.IsManualFlowActive(c.config.Name) {
		c.logger.Info("⏸️ Skipping automatic OAuth flow - a manual sign-in is already in flight",
			zap.String("server", c.config.Name))
		return fmt.Errorf("OAuth sign-in already in progress for %s (started manually) - waiting for the user to finish", c.config.Name)
	}

	// Check if OAuth is already in progress to prevent duplicate flows (CRITICAL FIX for Phase 1)
	if c.isOAuthInProgress() {
		c.logger.Warn("⚠️ OAuth authorization already in progress, skipping duplicate attempt",
			zap.String("server", c.config.Name))
		return fmt.Errorf("OAuth authorization already in progress for %s", c.config.Name)
	}

	// Mark OAuth as in progress to prevent concurrent attempts
	c.markOAuthInProgress()
	defer func() {
		// Clear OAuth progress state on exit (success or failure)
		c.oauthMu.Lock()
		c.oauthInProgress = false
		c.oauthMu.Unlock()
	}()

	c.logger.Info("🔐 Starting manual OAuth authorization flow",
		zap.String("server", c.config.Name))

	// Phase 2 (Spec 020): Pre-flight OAuth metadata validation
	// Validate metadata BEFORE starting the full OAuth flow to fail fast with clear errors
	if c.config.URL != "" {
		_, validationErr := oauth.ValidateOAuthMetadataForServer(c.oauthEnv(ctx), c.config, 5*time.Second)
		if validationErr != nil {
			// Convert OAuthMetadataError to OAuthFlowError for consistent error handling
			if metadataErr, ok := validationErr.(*oauth.OAuthMetadataError); ok {
				c.logger.Warn("⚠️ OAuth metadata validation failed",
					zap.String("server", c.config.Name),
					zap.String("error_type", metadataErr.ErrorType),
					zap.String("message", metadataErr.Message))

				return scrubbedFlowError(&contracts.OAuthFlowError{
					Success:    false,
					ErrorType:  metadataErr.ErrorType,
					ErrorCode:  metadataErr.ErrorCode,
					ServerName: c.config.Name,
					Message:    metadataErr.Message,
					Details: &contracts.OAuthErrorDetails{
						ServerURL: c.logSafeURL(),
						ProtectedResourceMetadata: func() *contracts.MetadataStatus {
							if metadataErr.Details.ProtectedResourceMetadata != nil {
								return &contracts.MetadataStatus{
									Found:                metadataErr.Details.ProtectedResourceMetadata.Found,
									URLChecked:           metadataErr.Details.ProtectedResourceMetadata.URLChecked,
									Error:                metadataErr.Details.ProtectedResourceMetadata.Error,
									AuthorizationServers: metadataErr.Details.ProtectedResourceMetadata.AuthorizationServers,
								}
							}
							return nil
						}(),
						AuthorizationServerMetadata: func() *contracts.MetadataStatus {
							if metadataErr.Details.AuthorizationServerMetadata != nil {
								return &contracts.MetadataStatus{
									Found:      metadataErr.Details.AuthorizationServerMetadata.Found,
									URLChecked: metadataErr.Details.AuthorizationServerMetadata.URLChecked,
									Error:      metadataErr.Details.AuthorizationServerMetadata.Error,
								}
							}
							return nil
						}(),
					},
					Suggestion: metadataErr.Suggestion,
					DebugHint:  fmt.Sprintf("For logs: mcpproxy upstream logs %s", c.config.Name),
				})
			}
			// For non-metadata errors, log and continue (don't block OAuth flow)
			c.logger.Debug("OAuth metadata validation returned non-metadata error, continuing with flow",
				zap.String("server", c.config.Name),
				logSafeErrorField(validationErr))
		}
	}

	// Get the OAuth handler from the error only. This is the automatic
	// reconnect path: it must not fall back to the handler on the live
	// transport as a requested login does (oauthHandlerForLogin), or an
	// upstream 5xx during a background reconnect would start a browser
	// sign-in nobody asked for.
	oauthHandler := client.GetOAuthHandler(authErr)
	if oauthHandler == nil {
		return fmt.Errorf("failed to get OAuth handler from error")
	}

	c.logger.Info("✅ OAuth handler obtained from error",
		zap.String("server", c.config.Name))

	// Generate PKCE code verifier and challenge
	codeVerifier, err := client.GenerateCodeVerifier()
	if err != nil {
		return fmt.Errorf("failed to generate code verifier: %w", err)
	}
	codeChallenge := client.GenerateCodeChallenge(codeVerifier)

	// Generate state parameter
	state, err := client.GenerateState()
	if err != nil {
		return fmt.Errorf("failed to generate state: %w", err)
	}

	c.logger.Info("🔑 Generated PKCE and state parameters",
		zap.String("server", c.config.Name),
		zap.String("state", state))

	// Claim this state on the callback server BEFORE the browser is opened, so
	// the callback can only ever be routed to THIS flow (issue #975). Another
	// flow on the same server (a manual login, a background reconnect) keeps
	// its own registration and cannot swallow our authorization code.
	callbackServer, exists := oauth.GetCallbackServer(c.config.Name)
	if !exists {
		return fmt.Errorf("callback server not found for %s", c.config.Name)
	}
	// The waiter itself is registered together with its issuer expectation,
	// once the authorization URL exists (armIssuerCheck below): a waiter
	// that exists unarmed could take a callback without the issuer check.
	// Until then the state is reserved, so another flow cannot replace this
	// listener while the URL is being built.
	callbackServer.ReserveState(state)
	defer callbackServer.UnregisterState(state)

	// Check if OAuth credentials are available (either from config or persisted DCR)
	// oauthConfig.ClientID may contain persisted DCR credentials loaded by CreateOAuthConfig()
	hasStaticCredentials := c.config.OAuth != nil && c.config.OAuth.ClientID != ""
	hasPersistedCredentials := oauthConfig.ClientID != ""

	// Determine OAuth mode and attempt registration if needed
	var oauthMode string
	var dcrErr error
	if hasStaticCredentials {
		// Skip DCR when static credentials are provided in config
		oauthMode = "static credentials"
		c.logger.Info("⏩ Skipping Dynamic Client Registration (static credentials provided)",
			zap.String("server", c.config.Name),
			zap.String("client_id", c.config.OAuth.ClientID))
	} else if hasPersistedCredentials {
		// Skip DCR when we have persisted DCR credentials from a previous OAuth flow
		oauthMode = "persisted DCR credentials"
		c.logger.Info("⏩ Skipping Dynamic Client Registration (using persisted DCR credentials)",
			zap.String("server", c.config.Name),
			zap.String("client_id", oauthConfig.ClientID))
	} else {
		// Attempt DCR for servers without static credentials
		c.logger.Info("📋 Attempting Dynamic Client Registration (optional)",
			zap.String("server", c.config.Name))
		var regErr error
		func() {
			defer func() {
				if r := recover(); r != nil {
					c.logger.Warn("OAuth RegisterClient panicked - server metadata missing or malformed",
						zap.String("server", c.config.Name),
						zap.Any("panic", r))
					regErr = fmt.Errorf("server does not support dynamic client registration: metadata missing")
				}
			}()
			regErr = c.registerOAuthClient(ctx, oauthHandler)
		}()

		if regErr != nil {
			// DCR failed - proceed and let the empty-client_id guard below
			// surface a structured error if no client_id materializes
			dcrErr = regErr
			oauthMode = "public client (PKCE)"
			c.logger.Warn("⚠️ Dynamic Client Registration not supported - using public client OAuth with PKCE",
				zap.String("server", c.config.Name),
				logSafeErrorField(regErr))
			c.logger.Info("💡 Proceeding with public client authentication (no client_id required)",
				zap.String("server", c.config.Name),
				zap.String("mode", "OAuth 2.1 public client with PKCE"),
				zap.Strings("scopes", oauthConfig.Scopes))
		} else {
			oauthMode = "dynamic client registration"

			// Persist DCR credentials and callback port for token refresh (Spec 022: OAuth Redirect URI Port Persistence)
			clientID := oauthHandler.GetClientID()
			clientSecret := oauthHandler.GetClientSecret()
			if c.storage != nil && clientID != "" {
				if callbackPort, err := c.persistDCRRegistration(ctx, clientID, clientSecret, oauth.ConfigBinding(oauthConfig)); errors.Is(err, errDCRRegistrationSuperseded) {
					return c.supersededDCRFlowError("")
				} else if err != nil {
					c.logger.Warn("Failed to persist DCR credentials - token refresh may fail later",
						zap.String("server", c.config.Name),
						logSafeErrorField(err))
				} else {
					c.logger.Info("✅ DCR credentials persisted for token refresh",
						zap.String("server", c.config.Name),
						zap.String("client_id", clientID),
						zap.Int("callback_port", callbackPort))
				}
			}

			c.logger.Info("✅ Dynamic Client Registration successful",
				zap.String("server", c.config.Name),
				zap.String("client_id", clientID))
		}
	}

	// Continue with the OAuth flow when a client_id is available (static,
	// persisted, or obtained via DCR). OAuth public clients (RFC 8252 + PKCE)
	// still require a client_id — PKCE replaces the client secret, not the
	// id — so the empty-client_id guard below aborts before opening a
	// guaranteed-broken authorization URL (issue #975).

	c.logger.Info("🌟 Starting OAuth authentication flow",
		zap.String("server", c.config.Name),
		zap.Strings("scopes", oauthConfig.Scopes),
		zap.Bool("pkce_enabled", true),
		zap.String("mode", oauthMode))

	// Get the authorization URL
	// Works with: static credentials, DCR, or public client OAuth (empty client_id + PKCE)
	var authURL string
	var authURLErr error
	func() {
		defer func() {
			if r := recover(); r != nil {
				c.logger.Error("GetAuthorizationURL panicked",
					zap.String("server", c.config.Name),
					zap.Any("panic", r))
				authURLErr = fmt.Errorf("internal error (panic recovered): %v", r)
			}
		}()
		authURL, authURLErr = oauthHandler.GetAuthorizationURL(ctx, state, codeChallenge)
	}()

	if authURLErr != nil {
		// Return structured error for Spec 020
		errType := contracts.OAuthErrorFlowFailed
		errCode := contracts.OAuthCodeFlowFailed
		suggestion := "Check server logs for details. The OAuth authorization server may not be properly configured."

		// Check for specific error patterns to provide better error classification
		errStr := authURLErr.Error()
		if strings.Contains(errStr, "metadata") || strings.Contains(errStr, "404") || strings.Contains(errStr, "not found") {
			errType = contracts.OAuthErrorMetadataMissing
			errCode = contracts.OAuthCodeNoMetadata
			suggestion = "The OAuth authorization server metadata is not available. Contact the server administrator."
		}

		return scrubbedFlowError(&contracts.OAuthFlowError{
			Success:    false,
			ErrorType:  errType,
			ErrorCode:  errCode,
			ServerName: c.config.Name,
			Message:    fmt.Sprintf("Failed to get authorization URL for '%s': %s", c.config.Name, authURLErr.Error()),
			Details: &contracts.OAuthErrorDetails{
				ServerURL: c.logSafeURL(),
			},
			Suggestion: suggestion,
			DebugHint:  fmt.Sprintf("For logs: mcpproxy upstream logs %s", c.config.Name),
		})
	}

	// Spec 135 FR-002: record the expected issuer as soon as the URL exists,
	// before it reaches anyone (the stale-client probe sends it too).
	issuerCheck, callbackCh, err := c.armIssuerCheck(ctx, oauthHandler, oauthConfig, callbackServer, state)
	if err != nil {
		return err
	}

	// Append extra OAuth parameters (RFC 8707 resource, oauth.extra_params) - issue #271
	authURL = c.applyExtraParamsToAuthURL(authURL, extraParams)

	// Never proceed with an authorization URL that lacks a client_id — the
	// provider will reject it (e.g. Figma after a DCR 403, GitHub which has no
	// DCR endpoint at all; issue #975). Checked on the final URL so a
	// client_id supplied via oauth.extra_params still passes.
	if flowErr := c.emptyClientIDFlowError(authURL, "", dcrErr); flowErr != nil {
		return flowErr
	}
	if err := c.checkAuthorizationURL(authURL, oauthHandler, issuerCheck, extraParams); err != nil {
		return err
	}

	// A persisted DCR client the authorization server has since deleted is
	// re-registered once instead of opening a browser on a dead client_id.
	if !hasStaticCredentials && hasPersistedCredentials {
		recoveredURL, staleErr := c.recoverStaleDCRClient(ctx, oauthHandler, issuerCheck, oauthConfig.ClientID, authURL, state, codeChallenge, extraParams, "")
		if staleErr != nil {
			return staleErr
		}
		authURL = recoveredURL
	}

	// Always log the computed authorization URL so users can copy/paste if auto-launch fails.
	c.logger.Info("OAuth authorization URL ready",
		zap.String("server", c.config.Name),
		zap.String("auth_url", logSafeAuthURL(authURL)))
	fmt.Printf("OAuth login URL for %s:\n%s\n", c.config.Name, logSafeAuthURL(authURL))

	// Check if this is a manual OAuth flow using the proper context key
	isManualFlow := c.isManualOAuthFlow(ctx)

	// Rate limit browser opening to prevent spam (CRITICAL FIX for Phase 1)
	// Skip rate limiting for manual OAuth flows
	browserRateLimit := 5 * time.Minute
	c.oauthMu.RLock()
	timeSinceLastBrowser := time.Since(c.lastOAuthTimestamp)
	c.oauthMu.RUnlock()

	if !isManualFlow && timeSinceLastBrowser < browserRateLimit {
		c.logger.Warn("⏱️ Browser opening rate limited - OAuth attempt too soon after previous attempt",
			zap.String("server", c.config.Name),
			zap.Duration("time_since_last", timeSinceLastBrowser),
			zap.Duration("rate_limit", browserRateLimit),
			zap.String("auth_url", logSafeAuthURL(authURL)))

		fmt.Printf("OAuth authorization required for %s, but browser opening is rate limited.\n", c.config.Name)
		fmt.Printf("Please open the following URL manually in your browser: %s\n", logSafeAuthURL(authURL))
	} else {
		if isManualFlow {
			c.logger.Info("🎯 Manual OAuth flow detected - bypassing rate limiting",
				zap.String("server", c.config.Name),
				zap.Duration("time_since_last", timeSinceLastBrowser))
		}

		// Open the browser to the authorization URL
		c.logger.Info("🌐 Opening browser for OAuth authorization",
			zap.String("server", c.config.Name),
			zap.String("auth_url", logSafeAuthURL(authURL)))

		if err := c.openBrowser(authURL); err != nil {
			c.logBrowserNotOpened(authURL, err)
			c.printAuthURLForManualOpen(authURL)
		}

		// Update the timestamp to track browser opening for rate limiting
		c.oauthMu.Lock()
		c.lastOAuthTimestamp = time.Now()
		c.oauthMu.Unlock()
	}

	// Wait for the callback using our callback server coordination system
	waitStartTime := time.Now()
	c.logger.Info("⏳ Waiting for OAuth authorization callback...",
		zap.String("server", c.config.Name),
		zap.Duration("timeout", 120*time.Second),
		zap.Time("wait_start", waitStartTime))

	// Wait for the authorization code on THIS flow's channel (registered above)
	select {
	case params := <-callbackCh:
		if params.Err != nil {
			// Connect path: the returned error is recorded by the managed
			// client's state transition, so it is not recorded here too.
			return fmt.Errorf("OAuth authorization response refused: %w", params.Err)
		}
		waitDuration := time.Since(waitStartTime)
		c.logger.Info("🎯 OAuth callback received",
			zap.String("server", c.config.Name),
			zap.Duration("wait_duration", waitDuration),
			zap.String("note", fmt.Sprintf("User completed authorization in %.1f seconds", waitDuration.Seconds())))

		// Verify state parameter
		if params.Get("state") != state {
			return fmt.Errorf("state mismatch: expected %s, got %s", state, params.Get("state"))
		}

		// Get authorization code
		code := params.Get("code")
		if code == "" {
			if params.Get("error") != "" {
				return fmt.Errorf("OAuth authorization failed: %s - %s", params.Get("error"), params.Get("error_description"))
			}
			return fmt.Errorf("no authorization code received")
		}

		// Exchange the authorization code for a token
		c.logger.Info("🔄 Exchanging authorization code for token",
			zap.String("server", c.config.Name))

		var clientStored bool
		clientStored, err = c.exchangeAuthorizationCode(ctx, oauthHandler, callbackServer, params.Query, issuerCheck, codeVerifier)
		if err != nil {
			c.logger.Error("❌ Failed to process authorization response",
				zap.String("server", c.config.Name),
				logSafeErrorField(err))
			return fmt.Errorf("failed to process authorization response: %w", err)
		}

		c.logger.Info("✅ OAuth authorization successful - token obtained and processed",
			zap.String("server", c.config.Name))

		// Mark OAuth as complete to prevent retry loops
		c.finishOAuth(!clientStored)

		// Record OAuth completion in global token manager for other clients
		tokenManager := oauth.GetTokenStoreManager()
		tokenManager.MarkOAuthCompletedBound(c.config.Name, c.CredentialBinding())

		return nil

	case <-time.After(120 * time.Second):
		c.logger.Warn("⏱️ OAuth authorization timeout - user did not complete authorization within 120 seconds",
			zap.String("server", c.config.Name),
			zap.String("note", "Extended timeout for remote/systemd scenarios where manual browser opening may be needed"))
		return fmt.Errorf("OAuth authorization timeout - user did not complete authorization within 120 seconds (extended for remote access)")
	case <-ctx.Done():
		return ctx.Err()
	}
}

// handleOAuthAuthorizationWithResult handles the manual OAuth flow and returns the auth URL and browser status.
// This is used by Phase 3 (Spec 020) to return structured information about the OAuth flow start.
func (c *Client) handleOAuthAuthorizationWithResult(ctx context.Context, authErr error, oauthConfig *client.OAuthConfig, extraParams map[string]string) (*OAuthStartResult, error) {
	result := &OAuthStartResult{
		CorrelationID: fmt.Sprintf("oauth-%s-%d", c.config.Name, time.Now().UnixNano()),
	}

	// Check if OAuth is already in progress to prevent duplicate flows
	if c.isOAuthInProgress() {
		c.logger.Warn("⚠️ OAuth authorization already in progress, skipping duplicate attempt",
			zap.String("server", c.config.Name))
		return result, fmt.Errorf("OAuth authorization already in progress for %s", c.config.Name)
	}

	// Mark OAuth as in progress to prevent concurrent attempts
	c.markOAuthInProgress()
	defer func() {
		c.oauthMu.Lock()
		c.oauthInProgress = false
		c.oauthMu.Unlock()
	}()

	// Suppress background reconnect OAuth flows while this manual sign-in runs
	// (issue #975).
	defer oauth.BeginManualFlow(c.config.Name, 0)()

	c.logger.Info("🔐 Starting manual OAuth authorization flow with result tracking",
		zap.String("server", c.config.Name),
		zap.String("correlation_id", result.CorrelationID))

	// Phase 2 (Spec 020): Pre-flight OAuth metadata validation
	if c.config.URL != "" {
		_, validationErr := oauth.ValidateOAuthMetadataForServer(c.oauthEnv(ctx), c.config, 5*time.Second)
		if validationErr != nil {
			if metadataErr, ok := validationErr.(*oauth.OAuthMetadataError); ok {
				c.logger.Warn("⚠️ OAuth metadata validation failed",
					zap.String("server", c.config.Name),
					zap.String("correlation_id", result.CorrelationID),
					zap.String("error_type", metadataErr.ErrorType),
					zap.String("message", metadataErr.Message))

				return result, scrubbedFlowError(&contracts.OAuthFlowError{
					Success:       false,
					ErrorType:     metadataErr.ErrorType,
					ErrorCode:     metadataErr.ErrorCode,
					ServerName:    c.config.Name,
					CorrelationID: result.CorrelationID,
					Message:       metadataErr.Message,
					Details: &contracts.OAuthErrorDetails{
						ServerURL: c.logSafeURL(),
					},
					Suggestion: metadataErr.Suggestion,
					DebugHint:  fmt.Sprintf("For logs: mcpproxy upstream logs %s", c.config.Name),
				})
			}
			c.logger.Debug("OAuth metadata validation returned non-metadata error, continuing with flow",
				zap.String("server", c.config.Name),
				logSafeErrorField(validationErr))
		}
	}

	// Get the OAuth handler from the error, or from the live transport when
	// the probe failed for another OAuth reason (GH #2402).
	oauthHandler := c.oauthHandlerForLogin(authErr)
	if oauthHandler == nil {
		return result, fmt.Errorf("failed to get OAuth handler from error")
	}

	// Generate PKCE code verifier and challenge
	codeVerifier, err := client.GenerateCodeVerifier()
	if err != nil {
		return result, fmt.Errorf("failed to generate code verifier: %w", err)
	}
	codeChallenge := client.GenerateCodeChallenge(codeVerifier)

	// Generate state parameter
	state, err := client.GenerateState()
	if err != nil {
		return result, fmt.Errorf("failed to generate state: %w", err)
	}

	// Claim this state on the callback server before anything can redirect to
	// it, so only this flow can consume its authorization code (issue #975).
	callbackServer, exists := oauth.GetCallbackServer(c.config.Name)
	if !exists {
		return result, fmt.Errorf("callback server not found for %s", c.config.Name)
	}
	// The waiter itself is registered together with its issuer expectation,
	// once the authorization URL exists (armIssuerCheck below): a waiter
	// that exists unarmed could take a callback without the issuer check.
	// Until then the state is reserved, so another flow cannot replace this
	// listener while the URL is being built.
	callbackServer.ReserveState(state)
	defer func() {
		if oauth.SignedOutDuringLogin(ctx) {
			callbackServer.InvalidateState(state, signedOutDuringLoginReason)
		}
		callbackServer.UnregisterState(state)
	}()

	// Check for existing credentials or attempt DCR
	hasStaticCredentials := c.config.OAuth != nil && c.config.OAuth.ClientID != ""
	hasPersistedCredentials := oauthConfig.ClientID != ""

	var dcrErr error
	if !hasStaticCredentials && !hasPersistedCredentials {
		c.logger.Info("📋 Attempting Dynamic Client Registration (optional)",
			zap.String("server", c.config.Name))

		// Note: DCR attempt is logged but we continue even if it fails
		var regErr error
		func() {
			defer func() {
				if r := recover(); r != nil {
					c.logger.Warn("OAuth RegisterClient panicked - server metadata missing or malformed",
						zap.String("server", c.config.Name),
						zap.Any("panic", r))
					regErr = fmt.Errorf("server does not support dynamic client registration: metadata missing")
				}
			}()
			regErr = c.registerOAuthClient(ctx, oauthHandler)
		}()

		if regErr != nil {
			// DCR failed - the empty-client_id guard below surfaces a
			// structured error if no client_id materializes (issue #975)
			dcrErr = regErr
			c.logger.Info("ℹ️ DCR not available, continuing with public client OAuth",
				zap.String("server", c.config.Name),
				logSafeErrorField(regErr))
		} else {
			clientID := oauthHandler.GetClientID()
			clientSecret := oauthHandler.GetClientSecret()
			c.logger.Info("✅ DCR successful",
				zap.String("server", c.config.Name),
				zap.String("client_id", clientID))
			// Persist DCR credentials and callback port for future use (Spec 022)
			if c.storage != nil && clientID != "" {
				if _, saveErr := c.persistDCRRegistration(ctx, clientID, clientSecret, oauth.ConfigBinding(oauthConfig)); errors.Is(saveErr, errDCRRegistrationSuperseded) {
					return nil, c.supersededDCRFlowError("")
				} else if saveErr != nil {
					c.logger.Warn("Failed to persist DCR credentials",
						zap.String("server", c.config.Name),
						logSafeErrorField(saveErr))
				}
			}
		}
	}

	// Build and get the authorization URL
	var authURL string
	var authURLErr error
	func() {
		defer func() {
			if r := recover(); r != nil {
				c.logger.Error("GetAuthorizationURL panicked",
					zap.String("server", c.config.Name),
					zap.Any("panic", r))
				authURLErr = fmt.Errorf("internal error (panic recovered): %v", r)
			}
		}()
		authURL, authURLErr = oauthHandler.GetAuthorizationURL(ctx, state, codeChallenge)
	}()

	if authURLErr != nil {
		c.logger.Error("❌ Failed to get authorization URL",
			zap.String("server", c.config.Name),
			logSafeErrorField(authURLErr))
		return result, scrubbedFlowError(&contracts.OAuthFlowError{
			Success:       false,
			ErrorType:     contracts.OAuthErrorFlowFailed,
			ErrorCode:     contracts.OAuthCodeFlowFailed,
			ServerName:    c.config.Name,
			CorrelationID: result.CorrelationID,
			Message:       fmt.Sprintf("Failed to get authorization URL: %v", authURLErr),
			Details: &contracts.OAuthErrorDetails{
				ServerURL: c.logSafeURL(),
			},
			Suggestion: "Check server OAuth configuration and try again.",
			DebugHint:  fmt.Sprintf("For logs: mcpproxy upstream logs %s", c.config.Name),
		})
	}

	// Spec 135 FR-002: record the expected issuer as soon as the URL exists,
	// before it reaches anyone (the stale-client probe sends it too).
	issuerCheck, callbackCh, err := c.armIssuerCheck(ctx, oauthHandler, oauthConfig, callbackServer, state)
	if err != nil {
		return result, err
	}

	// Append extra OAuth parameters (RFC 8707 resource, oauth.extra_params) - issue #271
	authURL = c.applyExtraParamsToAuthURL(authURL, extraParams)

	// Never store or open an authorization URL that lacks a client_id — the
	// provider is guaranteed to reject it (issue #975).
	if flowErr := c.emptyClientIDFlowError(authURL, result.CorrelationID, dcrErr); flowErr != nil {
		return result, flowErr
	}
	if err := c.checkAuthorizationURL(authURL, oauthHandler, issuerCheck, extraParams); err != nil {
		return result, err
	}

	// A persisted DCR client the authorization server has since deleted is
	// re-registered once instead of opening a browser on a dead client_id.
	if !hasStaticCredentials && hasPersistedCredentials {
		recoveredURL, staleErr := c.recoverStaleDCRClient(ctx, oauthHandler, issuerCheck, oauthConfig.ClientID, authURL, state, codeChallenge, extraParams, result.CorrelationID)
		if staleErr != nil {
			return result, staleErr
		}
		authURL = recoveredURL
	}

	// Store the auth URL in the result
	result.AuthURL = authURL
	c.logger.Info("🌐 Authorization URL obtained",
		zap.String("server", c.config.Name),
		zap.String("auth_url", logSafeAuthURL(authURL)),
		zap.String("correlation_id", result.CorrelationID))

	if err := oauth.CheckNotSignedOut(ctx); err != nil {
		return result, err
	}

	// Open the browser
	if err := c.openBrowser(authURL); err != nil {
		c.logBrowserNotOpened(authURL, err)
		result.BrowserOpened = false
		result.BrowserError = oauth.LogSafeErrorText(err)
		c.printAuthURLForManualOpen(authURL)
	} else {
		result.BrowserOpened = true
	}

	// Update the timestamp
	c.oauthMu.Lock()
	c.lastOAuthTimestamp = time.Now()
	c.oauthMu.Unlock()

	// Wait for the callback on THIS flow's channel (registered above)
	select {
	case params := <-callbackCh:
		if params.Err != nil {
			// A forced login's caller only logs its error, so the refusal is
			// recorded on the server status here.
			c.reportOAuthFailure(fmt.Errorf("OAuth authorization for %s was refused: %w", c.config.Name, params.Err))
			return result, fmt.Errorf("OAuth authorization response refused: %w", params.Err)
		}
		c.logger.Info("🎯 OAuth callback received",
			zap.String("server", c.config.Name),
			zap.String("correlation_id", result.CorrelationID))

		// Verify state parameter
		if params.Get("state") != state {
			return result, fmt.Errorf("state mismatch: expected %s, got %s", state, params.Get("state"))
		}

		// Get authorization code
		code := params.Get("code")
		if code == "" {
			if params.Get("error") != "" {
				return result, fmt.Errorf("OAuth authorization failed: %s - %s", params.Get("error"), params.Get("error_description"))
			}
			return result, fmt.Errorf("no authorization code received")
		}

		// Exchange the authorization code for a token
		var clientStored bool
		clientStored, err = c.exchangeAuthorizationCode(ctx, oauthHandler, callbackServer, params.Query, issuerCheck, codeVerifier)
		if err != nil {
			return result, fmt.Errorf("failed to process authorization response: %w", err)
		}

		c.logger.Info("✅ OAuth authorization successful",
			zap.String("server", c.config.Name),
			zap.String("correlation_id", result.CorrelationID))

		// Mark OAuth as complete
		c.finishOAuth(!clientStored)
		tokenManager := oauth.GetTokenStoreManager()
		tokenManager.MarkOAuthCompletedBound(c.config.Name, c.CredentialBinding())

		return result, nil

	case <-time.After(120 * time.Second):
		c.logger.Warn("⏱️ OAuth authorization timeout",
			zap.String("server", c.config.Name),
			zap.String("correlation_id", result.CorrelationID))
		return result, fmt.Errorf("OAuth authorization timeout - user did not complete authorization within 120 seconds")
	case <-ctx.Done():
		return result, ctx.Err()
	}
}

// exchangeAuthorizationCode exchanges a login's authorization code. The token
// is saved together with the client registration the exchange used, in one
// storage transaction (oauth.WithLoginClient): saving the token alone kept
// whatever client was stored, so a login whose save was delayed past another
// login's completion paired its refresh token with that login's client_id.
// The callback port and the EFFECTIVE redirect URI (the HTTPS one under
// oauth.callback_base_url) come from cb, the callback server this
// login registered its state on (not whichever one the registry holds by the
// time the exchange runs); with no cb the stored values are kept.
// With oauth.extra_params.client_id the token request is sent with that id
// (OAuthTransportWrapper overrides the handler's), so the handler's client is
// not recorded and the stored one is kept, as before.
//
// It reports whether the client registration was stored with the token; the
// caller passes that to finishOAuth so this login's completion does not write
// the client again.
//
// Spec 135 FR-003 (plan D2): the RFC 9207 issuer decision runs again here,
// as defence in depth behind the callback handler's, before the code is sent.
// A flow with no recorded expectation is refused. For a discovered or
// configured issuer in strict mode the exchange goes through mcp-go's
// ProcessAuthorizationCallback, so the library's own iss check also runs
// against the transaction GetAuthorizationURL saved.
func (c *Client) exchangeAuthorizationCode(ctx context.Context, h *uptransport.OAuthHandler, cb *oauth.CallbackServer, q url.Values, exp oauth.IssuerExpectation, codeVerifier string) (clientStored bool, err error) {
	decision, err := oauth.DecideAuthorizationResponseIssuer(q, exp.Expected, exp.Skip)
	if err != nil {
		return false, err
	}
	c.logger.Info("OAuth authorization response issuer accepted",
		zap.String("server", c.config.Name),
		zap.String("issuer_source", string(exp.Expected.Source)),
		zap.Bool("iss_present", q.Has("iss")),
		zap.String("waived", decision.Waived))
	code, state := q.Get("code"), q.Get("state")
	var login oauth.LoginClient
	if !c.extraParamsClientID() {
		login = oauth.LoginClient{ClientID: h.GetClientID(), ClientSecret: h.GetClientSecret()}
		if cb != nil && cb.Port > 0 {
			login.CallbackPort = cb.Port
			login.RedirectURI = cb.EffectiveRedirectURI()
		}
		ctx = oauth.WithLoginClient(ctx, login)
	}
	check := c.issuerCheck()
	check.Current = exp.Binding
	check.Secrets.TokenOrigin = oauth.EndpointOrigin(exp.TokenEndpoint)
	if err := c.ensureSecretsBound(check, true); err != nil {
		c.noteSignInRefused(err)
		return false, err
	}
	ctx = oauth.WithLoginIssuer(ctx, exp.Binding, decision.Protected)
	ctx = c.markSend(ctx, h, oauth.SendExchange, exp.TokenEndpoint,
		oauth.SentCredential{Name: "code", Value: code}, oauth.SentCredential{Name: "code_verifier", Value: codeVerifier})
	var exchangeErr error
	if !exp.Skip && (exp.Expected.Source == oauth.IssuerSourceDiscovered || exp.Expected.Source == oauth.IssuerSourceConfigured) {
		exchangeErr = h.ProcessAuthorizationCallback(ctx, q, codeVerifier)
		if errors.Is(exchangeErr, uptransport.ErrIssuerMismatch) {
			return false, oauth.NewIssuerMismatchError(exp.Expected.Issuer, "the OAuth library refused the response's issuer")
		}
	} else {
		exchangeErr = h.ProcessAuthorizationResponse(ctx, code, state, codeVerifier)
	}
	// Annotate first: the re-registration rule classifies the provider's own
	// text, which redaction of a short code could alter.
	// Every credential the request carried is removed, as on the refresh path:
	// the provider's text can repeat any of them.
	if err := oauth.RedactSubmittedValues(c.annotateCodeExchangeError(h, exchangeErr), c.sentClientSecrets(h, code, codeVerifier)...); err != nil {
		return false, err
	}
	c.signInRefused.Store(nil)
	return login.ClientID != "", nil
}

// armIssuerCheck records the flow's expected issuer (Spec 135 FR-002) from
// the metadata the handler built the authorization URL with, and registers
// the callback waiter for state on cb together with that check, atomically
// (FR-003). Call it right after GetAuthorizationURL, before the URL is used.
// It returns the expectation the code exchange checks again and the waiter
// channel.
func (c *Client) armIssuerCheck(ctx context.Context, h *uptransport.OAuthHandler, oauthConfig *client.OAuthConfig, cb *oauth.CallbackServer, state string) (oauth.IssuerExpectation, <-chan oauth.CallbackResult, error) {
	meta, err := h.GetServerMetadata(ctx)
	if err != nil {
		return oauth.IssuerExpectation{}, nil, fmt.Errorf("authorization server metadata unavailable for the issuer check: %w", err)
	}
	source := oauth.IssuerSourceDiscovered
	configuredURL := ""
	waived := false
	var binding storage.OAuthIssuerBinding
	if c.config.OAuth != nil && c.config.OAuth.AuthServerMetadataURL != "" {
		source = oauth.IssuerSourceConfigured
		configuredURL = c.config.OAuth.AuthServerMetadataURL
	}
	if snap := oauth.ConfigSnapshot(oauthConfig); snap != nil {
		source, waived = snap.Expected.Source, snap.Expected.MetadataWaived
		binding = snap.Binding()
	}
	// Signing in would take the configured secret to another server than it was
	// given for (FR-012). Said before the browser opens.
	if err := c.secretsRefused(oauth.ConfigSnapshot(oauthConfig)); err != nil {
		c.noteSignInRefused(err)
		return oauth.IssuerExpectation{}, nil, err
	}
	// The stored registration was loaded while the metadata was unavailable,
	// and belongs to another server. The next sign-in leaves it out.
	var stored *storage.OAuthTokenRecord
	if c.storage != nil {
		if rec, recErr := c.storage.GetOAuthTokenBound(oauth.GenerateServerKey(c.config.Name, c.config.URL), c.CredentialBinding()); recErr == nil {
			stored = rec
		}
	}
	if oauth.ConfigRegistrationElsewhere(oauthConfig, stored, binding) {
		return oauth.IssuerExpectation{}, nil, c.signInAgainFlowError("", fmt.Sprintf("Server '%s' now uses a different authorization server than the stored OAuth client registration", c.config.Name))
	}
	exp := oauth.IssuerExpectation{
		Expected: oauth.ExpectedIssuerFromMetadata(source, meta.Issuer, meta.AuthorizationResponseIssParameterSupported,
			configuredURL, meta.AuthorizationEndpoint, meta.TokenEndpoint, meta.RegistrationEndpoint),
		Skip:                  c.config.OAuth != nil && c.config.OAuth.SkipIssuerValidation != nil && *c.config.OAuth.SkipIssuerValidation,
		AuthorizationEndpoint: meta.AuthorizationEndpoint,
		TokenEndpoint:         meta.TokenEndpoint,
		Binding:               binding,
	}
	exp.Expected.MetadataWaived = waived
	var ch <-chan oauth.CallbackResult
	if cb != nil {
		ch = cb.RegisterArmedState(state, exp)
	}
	if exp.Skip {
		c.logger.Warn("OAuth issuer validation is relaxed for this server (oauth.skip_issuer_validation): a wrong or missing iss is accepted, and a login that relies on that is not mix-up protected",
			zap.String("server", c.config.Name))
	}
	return exp, ch, nil
}

// isOAuthInProgress checks if OAuth is in progress
func (c *Client) isOAuthInProgress() bool {
	c.oauthMu.RLock()
	defer c.oauthMu.RUnlock()
	return c.oauthInProgress
}

// markOAuthInProgress marks OAuth as in progress
func (c *Client) markOAuthInProgress() {
	c.oauthMu.Lock()
	defer c.oauthMu.Unlock()
	c.oauthInProgress = true
	c.lastOAuthTimestamp = time.Now()
}

// markOAuthComplete marks OAuth as complete and cleans up callback server
func (c *Client) markOAuthComplete() {
	c.finishOAuth(true)
}

// finishOAuth is markOAuthComplete for the flow that just exchanged a code.
// persistClient is false when that exchange already stored the client
// registration with its token and the flow's own callback metadata: writing it
// again here would re-resolve the callback port from the registry, which may
// by now hold another attempt's listener.
func (c *Client) finishOAuth(persistClient bool) {
	c.oauthMu.Lock()
	defer c.oauthMu.Unlock()

	c.oauthInProgress = false
	c.oauthCompleted = true
	c.lastOAuthTimestamp = time.Now()

	c.logger.Info("✅ OAuth marked as complete",
		zap.String("server", c.config.Name),
		zap.Time("completion_time", c.lastOAuthTimestamp))

	// Persist DCR credentials from handler to storage for proactive token refresh
	// This is necessary because mcp-go stores ClientID in-memory during DCR,
	// but we need it persisted to refresh tokens without re-authenticating
	if persistClient {
		c.persistDCRCredentials()
	}

	// Notify global token manager so the running process (daemon) can trigger
	// an immediate reconnect. Also persist a DB event when possible so other
	// processes can detect completion without polling.
	tm := oauth.GetTokenStoreManager()
	if c.storage != nil {
		if err := tm.MarkOAuthCompletedWithDBBound(c.config.Name, c.storage, c.CredentialBinding()); err != nil {
			c.logger.Warn("Failed to persist OAuth completion event to DB; using in-memory notification",
				zap.String("server", c.config.Name),
				logSafeErrorField(err))
			tm.MarkOAuthCompletedBound(c.config.Name, c.CredentialBinding())
		} else {
			c.logger.Info("📢 OAuth completion recorded to DB for cross-process notification",
				zap.String("server", c.config.Name))
		}
	} else {
		tm.MarkOAuthCompletedBound(c.config.Name, c.CredentialBinding())
		c.logger.Info("📢 OAuth completion recorded in-memory (no DB available)",
			zap.String("server", c.config.Name))
	}

	// Clean up the callback server to free the port
	if manager := oauth.GetGlobalCallbackManager(); manager != nil {
		if err := manager.StopCallbackServer(c.config.Name); err != nil {
			c.logger.Warn("Failed to stop OAuth callback server",
				zap.String("server", c.config.Name),
				logSafeErrorField(err))
		}
	}
}

// persistDCRCredentials saves the ClientID and ClientSecret from the OAuth handler
// to persistent storage. This enables proactive token refresh to use stored credentials
// when the handler's config is not populated (common with DCR flows).
// Uses UpdateOAuthClientCredentials (the canonical DCR persistence path) rather than
// SaveOAuthToken to keep a single code path for credential updates.
//
// IMPORTANT: This is called from markOAuthComplete() which runs inside Connect() while
// c.mu is held. We must NOT call GetOAuthHandler() which acquires c.mu.RLock() — that
// would deadlock (Go's RWMutex is not reentrant). Instead, access c.client directly.
func (c *Client) persistDCRCredentials() {
	if c.storage == nil {
		return
	}

	handler := c.getOAuthHandlerLocked()
	if handler == nil {
		return
	}

	clientID := handler.GetClientID()
	clientSecret := handler.GetClientSecret()

	if clientID == "" {
		c.logger.Debug("No ClientID in OAuth handler to persist",
			zap.String("server", c.config.Name))
		return
	}

	c.persistCompletedDCRCredentials(clientID, clientSecret)

}

// persistCompletedDCRCredentials writes the client registration a completed
// login used (see persistDCRCredentials).
func (c *Client) persistCompletedDCRCredentials(clientID, clientSecret string) {
	serverKey := oauth.GenerateServerKey(c.config.Name, c.config.URL)

	// Persist the port this login actually used. Only DCR-succeeded flows used
	// to record a port, so a static-client login persisted port 0 and the next
	// login allocated a fresh loopback port — breaking providers that require an
	// exact, unchanging callback URL (issue #975).
	binding := c.CredentialBinding()
	callbackPort := resolveCallbackPortForPersistence(c.config.Name, serverKey, c.storage, binding)
	redirectURI := resolveCallbackRedirectURIForPersistence(c.config.Name, serverKey, c.storage, binding)

	// An operator static client_id is written as before. A DCR client is
	// written only while storage holds this same client, or neither a client
	// nor a refresh token. The code exchange already stored this login's
	// token and client together (exchangeAuthorizationCode); a login that
	// paused before this point must not overwrite a registration another login
	// stored in the meantime, nor attach its client to another login's refresh
	// token left behind when a refresh failure cleared that login's client.
	//
	// Spec 116 PR2b: both writes are bound to the instance's credential
	// binding; a login of an instance a commit superseded stores nothing.
	mode := storage.OAuthClientSaveIfSameOrEmpty
	if c.config.OAuth != nil && c.config.OAuth.ClientID != "" {
		mode = storage.OAuthClientSaveAlways
	}
	oauth.BeforePersistHook(c.config.Name, binding)
	saved, err := c.storage.SaveOAuthClientIfBound(serverKey, c.config.Name, binding, mode, clientID, clientSecret, callbackPort, redirectURI)
	if err != nil {
		c.logger.Error("Failed to persist DCR credentials",
			zap.String("server", c.config.Name),
			logSafeErrorField(err))
		return
	}
	if !saved {
		c.logger.Warn("Another login stored a different OAuth client registration, or the server was removed or reconfigured - leaving storage as it is",
			zap.String("server", c.config.Name),
			zap.String("client_id_prefix", clientID[:min(8, len(clientID))]+"..."))
		return
	}

	c.logger.Info("DCR credentials persisted for proactive token refresh",
		zap.String("server", c.config.Name),
		zap.String("client_id_prefix", clientID[:min(8, len(clientID))]+"..."),
		zap.Bool("has_client_secret", clientSecret != ""),
		zap.Int("callback_port", callbackPort))
}

// resolveCallbackPortForPersistence returns the loopback callback port to store
// alongside the OAuth client credentials for serverName.
//
// The live callback server wins: it is the port the redirect_uri of the login
// that just completed actually pointed at, so persisting it lets the next login
// bind the same port and reuse the identical redirect_uri. Only when no callback
// server is running do we fall back to whatever was stored previously, so a
// refresh-only code path never downgrades a known port to 0.
func resolveCallbackPortForPersistence(serverName, serverKey string, store *storage.BoltDB, binding commitview.CredentialBinding) int {
	if callbackServer, exists := oauth.GetCallbackServer(serverName); exists && callbackServer.Port > 0 {
		return callbackServer.Port
	}

	if store == nil {
		return 0
	}
	if record, err := store.GetOAuthTokenBound(serverKey, binding); err == nil && record != nil {
		return record.CallbackPort
	}
	return 0
}

// resolveCallbackRedirectURIForPersistence is resolveCallbackPortForPersistence's
// counterpart for the exact redirect URI (path included). Needed so the Spec 022
// hygiene check in CreateOAuthConfig can detect a pin whose PATH changed while its
// port stayed the same (issue #1304) — comparing port alone would miss that and
// reuse a client_id the provider registered for the old path.
func resolveCallbackRedirectURIForPersistence(serverName, serverKey string, store *storage.BoltDB, binding commitview.CredentialBinding) string {
	if callbackServer, exists := oauth.GetCallbackServer(serverName); exists && callbackServer.RedirectURI != "" {
		return callbackServer.EffectiveRedirectURI()
	}

	if store == nil {
		return ""
	}
	if record, err := store.GetOAuthTokenBound(serverKey, binding); err == nil && record != nil {
		return record.RedirectURI
	}
	return ""
}

// storedOAuthTokenUndecryptable returns oauth.TokenUndecryptableError when
// the server's stored OAuth row exists but the configured key cannot decrypt
// it (Spec 123 FR-031), and nil otherwise (a readable row or none). The later
// HasPersistedTokenBound reads of the strategies run after this check, so
// they ignore its error.
func (c *Client) storedOAuthTokenUndecryptable() error {
	if c.storage == nil {
		return nil
	}
	_, _, _, err := oauth.HasPersistedTokenBound(c.config.Name, c.config.URL, c.storage, c.CredentialBinding())
	return err
}

// rejectManualLoginOnUndecryptableToken is the one guard in front of every
// manual-login entry point (quick and forced HTTP/SSE). It is
// storedOAuthTokenUndecryptable plus the warning the automatic strategies log.
func (c *Client) rejectManualLoginOnUndecryptableToken() error {
	// Release QA F9: a sign-in would send the unresolved OAuth settings (or
	// headers) to the authorization server.
	if err := c.UnresolvedSecrets(); err != nil {
		return err
	}
	err := c.storedOAuthTokenUndecryptable()
	if err != nil {
		c.logger.Warn("Stored OAuth token cannot be decrypted; not starting a manual OAuth login",
			zap.String("server", c.config.Name),
			zap.Error(err))
	}
	return err
}

// CheckManualLoginAllowed runs the manual-login guard for callers that start
// the login asynchronously (upstream.Manager.StartManualOAuth): it returns the
// coded MCPX_OAUTH_TOKEN_UNDECRYPTABLE error while the stored OAuth row cannot
// be decrypted, before any goroutine, discovery or callback server exists.
func (c *Client) CheckManualLoginAllowed() error {
	return c.rejectManualLoginOnUndecryptableToken()
}

// wasOAuthRecentlyCompleted checks if OAuth was completed recently to prevent retry loops
func (c *Client) wasOAuthRecentlyCompleted() bool {
	c.oauthMu.RLock()
	defer c.oauthMu.RUnlock()

	// Consider OAuth "recently completed" if it finished within the last 10 seconds
	return c.oauthCompleted && time.Since(c.lastOAuthTimestamp) < 10*time.Second
}

// ClearOAuthState clears OAuth state (public API for manual OAuth flows)
func (c *Client) ClearOAuthState() {
	c.clearOAuthState()
}

// ForceOAuthFlow forces an OAuth authentication flow, bypassing rate limiting (for manual auth)
func (c *Client) ForceOAuthFlow(ctx context.Context) error {
	_, err := c.ForceOAuthFlowWithResult(ctx)
	return err
}

// StartOAuthFlowQuick starts the OAuth flow and returns browser status immediately.
// Unlike ForceOAuthFlowWithResult which blocks until OAuth completes, this function:
// 1. Gets authorization URL synchronously (quick operation)
// 2. Checks HEADLESS and a login's request for no browser (GH #2282)
// 3. Attempts browser open and captures result
// 4. Returns OAuthStartResult immediately
// 5. Continues OAuth callback handling in a goroutine
//
// This is used by the login API endpoint to return accurate browser_opened status
// without blocking the HTTP response for the full OAuth flow.
func (c *Client) StartOAuthFlowQuick(ctx context.Context) (*OAuthStartResult, error) {
	// Generate correlation ID first so all logs can use it
	result := &OAuthStartResult{
		CorrelationID: fmt.Sprintf("oauth-%s-%d", c.config.Name, time.Now().UnixNano()),
	}

	c.logger.Info("🔐 Starting quick OAuth flow",
		zap.String("server", c.config.Name),
		zap.String("correlation_id", result.CorrelationID))

	// Fast-fail if OAuth is clearly not applicable for this server
	if !oauth.ManualLoginApplicable(c.config) {
		c.logger.Warn("⚠️ OAuth not applicable for server",
			zap.String("server", c.config.Name),
			zap.String("correlation_id", result.CorrelationID))
		return result, fmt.Errorf("OAuth is not supported or not applicable for server '%s'", c.config.Name)
	}

	// Spec 123 FR-031: a manual login must not start discovery, DCR or a
	// callback listener over a stored row the configured key cannot decrypt.
	if err := c.rejectManualLoginOnUndecryptableToken(); err != nil {
		return result, err
	}

	// Check if OAuth is already in progress
	if c.isOAuthInProgress() {
		c.logger.Warn("⚠️ OAuth authorization already in progress",
			zap.String("server", c.config.Name),
			zap.String("correlation_id", result.CorrelationID))
		return result, fmt.Errorf("OAuth authorization already in progress for %s", c.config.Name)
	}

	// Clear any existing OAuth state
	c.clearOAuthState()

	// Suppress background reconnect OAuth flows for this server until the user
	// finishes (or the sign-in window expires) — issue #975. Ownership of the
	// release moves to the background waiter once it is started.
	releaseManualFlow := oauth.BeginManualFlow(c.config.Name, 0)
	waiterOwnsRelease := false
	defer func() {
		if !waiterOwnsRelease {
			releaseManualFlow()
		}
	}()

	// Ensure transport type is determined
	if c.transportType == "" {
		c.transportType = transport.DetermineTransportType(c.config)
	}

	// Create OAuth config
	oauthConfig, extraParams, oauthConfigErr := oauth.CreateOAuthConfigWithEnv(c.oauthEnv(ctx), c.config, c.storage, c.oauthLogger())
	if oauthConfig == nil {
		c.logger.Error("❌ Failed to create OAuth config",
			zap.String("server", c.config.Name),
			zap.String("correlation_id", result.CorrelationID),
			logSafeErrorField(oauthConfigErr))
		return result, wrapOAuthConfigError(oauthConfigErr)
	}

	// Phase 2 (Spec 020): Pre-flight OAuth metadata validation
	if c.config.URL != "" {
		_, validationErr := oauth.ValidateOAuthMetadataForServer(c.oauthEnv(ctx), c.config, 5*time.Second)
		if validationErr != nil {
			if metadataErr, ok := validationErr.(*oauth.OAuthMetadataError); ok {
				c.logger.Warn("⚠️ OAuth metadata validation failed",
					zap.String("server", c.config.Name),
					zap.String("correlation_id", result.CorrelationID),
					zap.String("error_type", metadataErr.ErrorType))
				return result, scrubbedFlowError(&contracts.OAuthFlowError{
					Success:       false,
					ErrorType:     metadataErr.ErrorType,
					ErrorCode:     metadataErr.ErrorCode,
					ServerName:    c.config.Name,
					CorrelationID: result.CorrelationID,
					Message:       metadataErr.Message,
					Suggestion:    metadataErr.Suggestion,
				})
			}
		}
	}

	// Get authorization URL - this is the key synchronous operation
	authURL, oauthHandler, codeVerifier, state, waiter, err := c.getAuthorizationURLQuick(ctx, oauthConfig, extraParams, result.CorrelationID)
	if err != nil {
		c.logger.Error("❌ Failed to get authorization URL",
			zap.String("server", c.config.Name),
			zap.String("correlation_id", result.CorrelationID),
			logSafeErrorField(err))

		// Add correlation_id to structured errors for tracing
		var flowErr *contracts.OAuthFlowError
		if errors.As(err, &flowErr) {
			flowErr.CorrelationID = result.CorrelationID
		}
		return result, err
	}

	result.AuthURL = authURL
	c.logger.Info("🌐 Authorization URL obtained",
		zap.String("server", c.config.Name),
		zap.String("correlation_id", result.CorrelationID))

	// HEADLESS, or a login that asked for no browser (GH #2282): skip it.
	if reason := c.browserSuppressed(LoginOptions{}); reason != "" {
		c.logger.Info("📵 Not opening a browser for this login",
			zap.String("server", c.config.Name),
			zap.String("reason", reason),
			zap.String("auth_url", logSafeAuthURL(authURL)))
		result.BrowserOpened = false
		result.BrowserError = reason
		if reason == errHeadless {
			result.BrowserError = "HEADLESS mode - browser not opened. Please open the auth_url manually."
		}

		// Start OAuth callback handling in background
		waiterOwnsRelease = true
		c.startCallbackWait(ctx, result, releaseManualFlow, oauthHandler, codeVerifier, state, waiter)

		return result, nil
	}

	// Attempt to open browser
	if err := c.openBrowser(authURL); err != nil {
		c.logger.Warn("Failed to open browser automatically",
			zap.String("server", c.config.Name),
			zap.String("url", logSafeAuthURL(authURL)),
			logSafeErrorField(err))
		result.BrowserOpened = false
		result.BrowserError = oauth.LogSafeErrorText(err)
	} else {
		result.BrowserOpened = true
		c.logger.Info("✅ Browser opened successfully",
			zap.String("server", c.config.Name))
	}

	// Start OAuth callback handling in background
	waiterOwnsRelease = true
	c.startCallbackWait(ctx, result, releaseManualFlow, oauthHandler, codeVerifier, state, waiter)

	return result, nil
}

// oauthHandlerForLogin returns the handler that builds the authorize URL.
// mcp-go attaches it only to OAuthAuthorizationRequiredError: a 401 challenge,
// or a refresh failure the token store already mapped to authorization
// required. A provider that rejects the refresh with another error, such as
// HTTP 403 access_denied, still leaves the handler on the live transport.
// A login must use that handler instead of stopping (GH #2402).
func (c *Client) oauthHandlerForLogin(authErr error) *uptransport.OAuthHandler {
	if h := client.GetOAuthHandler(authErr); h != nil {
		return h
	}
	return extractOAuthHandler(c.client)
}

// forcedAuthorizationRequired lets a manual login proceed against an upstream
// that accepted initialize anonymously (GH #1271).
//
// The manual-login paths key the whole flow on the OAuthAuthorizationRequiredError
// mcp-go returns from a 401 — the handler that builds the authorize URL rides
// on that error. An upstream that authorises per method (Gmail MCP: initialize
// and tools/list are anonymous, only tools/call 401s) never produces it, so
// the login was refused with "no authentication required" — the exact remedy
// the operator needed, turned away. When the operator declared OAuth with an
// oauth block, synthesise the same error from the live transport's handler;
// mcp-go's OAuth transports expose it whether or not a 401 ever happened.
//
// GH #2193: the same holds for a server with no oauth block that has a stored
// OAuth token. Its initialize succeeds BECAUSE of that token (attached as is,
// or silently refreshed by the OAuth transport), so "no authentication
// required" is wrong and a forced re-login (to switch accounts, say) was
// refused. A user-requested login on such a server starts a real
// authorization.
//
// Returns nil (keep the historical "no auth needed" conclusion) when OAuth was
// neither declared nor used through a stored token, or the transport carries
// no handler.
func (c *Client) forcedAuthorizationRequired() error {
	declared := c.oauthRequiredByConfig()
	if !declared && !c.hasStoredOAuthToken() {
		return nil
	}
	handler := extractOAuthHandler(c.client)
	if handler == nil {
		return nil
	}
	if declared {
		c.logger.Info("🔐 Upstream accepted anonymous initialize but the server config declares OAuth - continuing manual login",
			zap.String("server", c.config.Name))
	} else {
		c.logger.Info("🔐 Upstream accepted initialize with the stored OAuth token - continuing the requested manual login",
			zap.String("server", c.config.Name))
	}
	return &uptransport.OAuthAuthorizationRequiredError{Handler: handler}
}

// hasStoredOAuthToken reports whether the server has a stored OAuth token
// (access or refresh) under this instance's credential binding.
func (c *Client) hasStoredOAuthToken() bool {
	if c.storage == nil || os.Getenv("MCPPROXY_DISABLE_OAUTH") == "true" {
		return false
	}
	hasToken, hasRefresh, _, err := oauth.HasPersistedTokenBound(c.config.Name, c.config.URL, c.storage, c.CredentialBinding())
	return err == nil && (hasToken || hasRefresh)
}

// getAuthorizationURLQuick gets the authorization URL without starting the full OAuth flow.
// Returns the URL, OAuth handler, code verifier, and state for later use.
//
// The returned waiter is the callback listener and channel registered for
// the state (nil when no callback server exists): the caller hands it to
// waitForOAuthCallbackAsync, so a callback that arrives before that goroutine
// runs is not lost and is exchanged with the listener it was registered on
// (Spec 135 plan D1, one waiter per flow).
func (c *Client) getAuthorizationURLQuick(ctx context.Context, oauthConfig *client.OAuthConfig, extraParams map[string]string, correlationID string) (string, *uptransport.OAuthHandler, string, string, *callbackWaiter, error) {
	// Create transport config with OAuth
	httpConfig := c.httpTransportConfig(c.config, oauthConfig)

	// Create OAuth-enabled HTTP client
	httpClient, err := transport.CreateHTTPClient(httpConfig)
	if err != nil {
		return "", nil, "", "", nil, fmt.Errorf("failed to create OAuth HTTP client: %w", err)
	}

	// Store the client
	c.client = httpClient
	c.bindOAuthRefresher(oauthConfig) // Spec 113 FR-002: serialize mcp-go's reactive refresh

	// Start the client
	if err := c.client.Start(ctx); err != nil {
		return "", nil, "", "", nil, fmt.Errorf("failed to start OAuth client: %w", err)
	}

	// Try to initialize - this will trigger OAuth authorization requirement
	err = c.initialize(ctx)
	if err == nil {
		// GH #1271: a per-method-auth upstream passes this probe; honour the
		// operator's oauth block instead of concluding "no auth needed".
		err = c.forcedAuthorizationRequired()
	}
	if err == nil {
		// No OAuth needed - server connected without auth. Name the remedy for
		// the one case this conclusion is wrong about (GH #1271).
		return "", nil, "", "", nil, fmt.Errorf("server connected without OAuth - no authentication required " +
			"(if this upstream accepts initialize anonymously but rejects tools/call, declare OAuth with an \"oauth\" block in its server config)")
	}

	// Check if this is an OAuth authorization error
	if !client.IsOAuthAuthorizationRequiredError(err) && !c.isOAuthError(err) {
		return "", nil, "", "", nil, fmt.Errorf("initialization failed with non-OAuth error: %w", err)
	}

	// Get the OAuth handler from the error, or from the live transport when
	// the probe failed for another OAuth reason (GH #2402).
	oauthHandler := c.oauthHandlerForLogin(err)
	if oauthHandler == nil {
		return "", nil, "", "", nil, fmt.Errorf("failed to get OAuth handler from error")
	}

	// Generate PKCE code verifier and challenge
	codeVerifier, err := client.GenerateCodeVerifier()
	if err != nil {
		return "", nil, "", "", nil, fmt.Errorf("failed to generate code verifier: %w", err)
	}
	codeChallenge := client.GenerateCodeChallenge(codeVerifier)

	// Generate state parameter
	state, err := client.GenerateState()
	if err != nil {
		return "", nil, "", "", nil, fmt.Errorf("failed to generate state: %w", err)
	}

	// Check for existing credentials or attempt DCR
	hasStaticCredentials := c.config.OAuth != nil && c.config.OAuth.ClientID != ""
	hasPersistedCredentials := oauthConfig.ClientID != ""

	var dcrErr error
	if !hasStaticCredentials && !hasPersistedCredentials {
		c.logger.Info("📋 Attempting Dynamic Client Registration (DCR)",
			zap.String("server", c.config.Name),
			zap.String("correlation_id", correlationID))

		var regErr error
		func() {
			defer func() {
				if r := recover(); r != nil {
					regErr = fmt.Errorf("DCR panicked: %v", r)
				}
			}()
			regErr = c.registerOAuthClient(ctx, oauthHandler)
		}()

		if regErr != nil {
			// DCR failed - the empty-client_id guard below surfaces a
			// structured error if no client_id materializes (issue #975)
			dcrErr = regErr
			c.logger.Warn("⚠️ DCR failed",
				zap.String("server", c.config.Name),
				zap.String("correlation_id", correlationID),
				logSafeErrorField(regErr))
		} else {
			c.logger.Info("✅ DCR succeeded",
				zap.String("server", c.config.Name),
				zap.String("correlation_id", correlationID))
			// Persist DCR credentials and callback port (Spec 022)
			clientID := oauthHandler.GetClientID()
			clientSecret := oauthHandler.GetClientSecret()
			if _, saveErr := c.persistDCRRegistration(ctx, clientID, clientSecret, oauth.ConfigBinding(oauthConfig)); errors.Is(saveErr, errDCRRegistrationSuperseded) {
				return "", nil, "", "", nil, c.supersededDCRFlowError(correlationID)
			} else if saveErr != nil {
				c.logger.Warn("Failed to persist DCR credentials",
					zap.String("server", c.config.Name),
					logSafeErrorField(saveErr))
			}
		}
	}

	// Build and get the authorization URL
	var authURL string
	var authURLErr error
	func() {
		defer func() {
			if r := recover(); r != nil {
				authURLErr = fmt.Errorf("GetAuthorizationURL panicked: %v", r)
			}
		}()
		authURL, authURLErr = oauthHandler.GetAuthorizationURL(ctx, state, codeChallenge)
	}()

	if authURLErr != nil {
		return "", nil, "", "", nil, scrubbedFlowError(&contracts.OAuthFlowError{
			Success:    false,
			ErrorType:  contracts.OAuthErrorFlowFailed,
			ErrorCode:  contracts.OAuthCodeFlowFailed,
			ServerName: c.config.Name,
			Message:    fmt.Sprintf("Failed to get authorization URL: %v", authURLErr),
			Suggestion: "Check server OAuth configuration and try again.",
		})
	}

	// Claim the state on the callback server and record the expected issuer
	// (Spec 135 FR-002) as soon as the URL exists, before it reaches anyone
	// — the stale-client probe below sends it, and the caller opens the
	// browser next. The callback must be routed to this flow even if the user
	// authorizes before waitForOAuthCallbackAsync is scheduled (issue #975);
	// that goroutine is handed this same waiter. Every failure below drops
	// the registration, so a failed flow leaves no dangling waiter behind.
	// No listener: no callback can reach this flow, so no URL is handed out
	// (as in the two blocking flows).
	callbackServer, exists := oauth.GetCallbackServer(c.config.Name)
	if !exists {
		return "", nil, "", "", nil, fmt.Errorf("callback server not found for %s", c.config.Name)
	}
	issuerCheck, ch, armErr := c.armIssuerCheck(ctx, oauthHandler, oauthConfig, callbackServer, state)
	if armErr != nil {
		return "", nil, "", "", nil, armErr
	}
	waiter := &callbackWaiter{server: callbackServer, ch: ch, issuer: issuerCheck}
	dropWaiter := func() { waiter.server.UnregisterState(state) }

	// Append extra OAuth parameters (RFC 8707 resource, oauth.extra_params) - issue #271
	authURL = c.applyExtraParamsToAuthURL(authURL, extraParams)

	// Issue #975: never hand back an authorization URL without a client_id —
	// the provider is guaranteed to reject it (GitHub 404s on client_id=).
	if flowErr := c.emptyClientIDFlowError(authURL, correlationID, dcrErr); flowErr != nil {
		dropWaiter()
		return "", nil, "", "", nil, flowErr
	}
	if err := c.checkAuthorizationURL(authURL, oauthHandler, issuerCheck, extraParams); err != nil {
		dropWaiter()
		return "", nil, "", "", nil, err
	}

	// A persisted DCR client the authorization server has since deleted is
	// re-registered once instead of handing out a URL the server answers with
	// HTTP 400 "Invalid client_id" and never redirects back from.
	if !hasStaticCredentials && hasPersistedCredentials {
		recoveredURL, staleErr := c.recoverStaleDCRClient(ctx, oauthHandler, issuerCheck, oauthConfig.ClientID, authURL, state, codeChallenge, extraParams, correlationID)
		if staleErr != nil {
			dropWaiter()
			return "", nil, "", "", nil, staleErr
		}
		authURL = recoveredURL
	}

	// The probe above talks to the provider and can take a while; another
	// sign-in finishing meanwhile stops the shared listener and drops its
	// waiters. Hand out the URL only while this waiter is still parked on
	// the listener the server's callbacks reach now.
	if oauth.SignedOutDuringLogin(ctx) {
		dropWaiter()
		return "", nil, "", "", nil, oauth.ErrSignedOutDuringLogin
	}
	if !waiterStillCurrent(c.config.Name, waiter, state) {
		dropWaiter()
		return "", nil, "", "", nil, fmt.Errorf("the OAuth callback listener for %s changed while the sign-in was being prepared; start the sign-in again", c.config.Name)
	}

	return authURL, oauthHandler, codeVerifier, state, waiter, nil
}

// waiterStillCurrent reports whether waiter is still parked for state on the
// callback listener currently registered for serverName.
func waiterStillCurrent(serverName string, waiter *callbackWaiter, state string) bool {
	current, ok := oauth.GetCallbackServer(serverName)
	return ok && waiter != nil && current == waiter.server && current.HasState(state)
}

// emptyClientIDFlowError returns a structured oauth_client_id_required error
// when the final authorization URL carries no client_id. OAuth public clients
// (RFC 8252 + PKCE) still require a client_id — PKCE replaces the client
// secret, not the id — so a provider is guaranteed to reject such a URL
// (GitHub responds 404; issue #975). Returns nil when the URL has a client_id
// or cannot be parsed. dcrErr, when non-nil, is the DCR failure that left the
// client without an id; its real outcome is preserved in the error details so
// a 403 rejection (Figma) stays distinguishable from a provider with no
// registration endpoint at all (GitHub).
func (c *Client) emptyClientIDFlowError(authURL, correlationID string, dcrErr error) *contracts.OAuthFlowError {
	parsed, err := url.Parse(authURL)
	if err != nil {
		return nil
	}
	if parsed.Query().Get("client_id") != "" {
		// A client_id present in the URL but absent from the OAuth handler
		// came from oauth.extra_params. That configuration is fully
		// functional: OAuthTransportWrapper (internal/oauth/config.go) injects
		// every extra param — client_id included — into token requests as
		// well, so the exchange after callback carries it too.
		return nil
	}
	c.logger.Error("❌ OAuth provider requires a client_id but none is available (DCR unsupported or failed)",
		zap.String("server", c.config.Name),
		zap.String("url", c.logSafeURL()),
		zap.String("dcr_error", oauth.LogSafeErrorText(dcrErr)),
		zap.String("help", "Register an OAuth app with the provider and set oauth.client_id in the server config"))
	details := &contracts.OAuthErrorDetails{
		ServerURL: c.logSafeURL(),
	}
	if dcrErr != nil {
		dcrStatus := &contracts.DCRStatus{
			Attempted: true,
			Success:   false,
			Error:     dcrErr.Error(),
		}
		// Best-effort: mcp-go returns untyped registration errors (a 403 whose
		// body is valid OAuth JSON surfaces as e.g. "OAuth error:
		// unauthorized_client" with no status), so the code is only set when
		// the text makes it unambiguous; the verbatim error above is the
		// authoritative detail.
		if strings.Contains(dcrErr.Error(), "403") || strings.Contains(dcrErr.Error(), "Forbidden") {
			dcrStatus.StatusCode = 403
		}
		details.DCRStatus = dcrStatus
	}
	return scrubbedFlowError(&contracts.OAuthFlowError{
		Success:       false,
		ErrorType:     contracts.OAuthErrorClientIDRequired,
		ErrorCode:     contracts.OAuthCodeNoClientID,
		ServerName:    c.config.Name,
		CorrelationID: correlationID,
		Message:       fmt.Sprintf("Server '%s' requires a client_id: the OAuth provider does not support Dynamic Client Registration (or registration failed) and no oauth.client_id is configured", c.config.Name),
		Details:       details,
		Suggestion:    c.clientIDRequiredSuggestion(),
		DebugHint:     fmt.Sprintf("For logs: mcpproxy upstream logs %s", c.config.Name),
	})
}

// clientIDRequiredSuggestion is the remediation for a sign-in that cannot
// proceed without a registered OAuth client.
//
// GH #1922: a server that authenticates with static headers and declares no
// oauth block only reached this sign-in because the upstream rejected those
// headers. Registering an OAuth app is rarely what its operator wants; the
// expired or revoked credential in the headers is the likelier fix, so it is
// named first.
func (c *Client) clientIDRequiredSuggestion() string {
	const registerApp = "Register an OAuth app with the provider and set oauth.client_id in the server config."
	if c.config.OAuth == nil && len(c.config.Headers) > 0 {
		return "The upstream rejected this server's configured headers. If it authenticates with a static token, " +
			"replace that credential (update the secret the headers reference, or edit the headers). " +
			"To sign in with OAuth instead: " + strings.ToLower(registerApp[:1]) + registerApp[1:]
	}
	return registerApp
}

// callbackWaiter is the callback listener a flow registered its state on and
// the channel that state's callback is delivered to.
type callbackWaiter struct {
	server *oauth.CallbackServer
	ch     <-chan oauth.CallbackResult
	// issuer is the expectation armed for the flow's state (Spec 135
	// FR-002); the code exchange checks the response against it again. A
	// zero value (a waiter registered without arming) refuses the exchange.
	issuer oauth.IssuerExpectation
}

// waitForOAuthCallbackAsync waits for OAuth callback and handles token exchange in background.
//
// waiter is the listener, channel and issuer check registered when the
// authorization URL was built; with nil the sign-in is reported as failed.
//
// It reports whether THIS flow's authorization code was exchanged and its
// token stored (GH #2193).
func (c *Client) waitForOAuthCallbackAsync(ctx context.Context, oauthHandler *uptransport.OAuthHandler, codeVerifier, state string, waiter *callbackWaiter, correlationID string) bool {
	c.markOAuthInProgress()
	defer func() {
		c.oauthMu.Lock()
		c.oauthInProgress = false
		c.oauthMu.Unlock()
	}()

	// The caller owns the deadline (the manager hands this flow a 30-minute
	// context). A hardcoded 120s here used to abandon the login while the user
	// was still finishing 2FA or waiting for org approval, leaving only
	// background waiters behind (issue #975).
	ctx, cancel := oauthCallbackWaitContext(ctx)
	defer cancel()

	waitDeadline, _ := ctx.Deadline()
	c.logger.Info("⏳ Waiting for OAuth callback in background",
		zap.String("server", c.config.Name),
		zap.String("correlation_id", correlationID),
		zap.Time("deadline", waitDeadline))

	// The state was registered when the authorization URL was built and the
	// listener and channel handed in (issue #975, Spec 135 plan D1).
	// Registering it again here would lose a callback that was already
	// delivered (delivery removes the waiter, so a second RegisterState would
	// park on a fresh channel), and looking the listener up by name again
	// could find a replacement that never saw this state.
	// Spec 135: the consumer never registers a waiter of its own, which
	// would be one without an issuer check.
	if waiter == nil {
		c.reportOAuthFailure(fmt.Errorf("OAuth sign-in for %s has no callback waiter - the authorization code cannot be received", c.config.Name))
		return false
	}
	callbackServer, callbackCh := waiter.server, waiter.ch
	defer callbackServer.UnregisterState(state)

	var params oauth.CallbackResult
	select {
	case params = <-callbackCh:

	case <-callbackServer.Stopped():
		// GH #2193: the listener this flow's state was parked on was stopped
		// (another sign-in for the server completed, or the listener was
		// replaced) and dropped the waiter: no callback can reach this flow
		// any more. End now instead of holding the wait to its deadline —
		// unless the callback was delivered just before the stop.
		select {
		case params = <-callbackCh:
		default:
			c.logger.Info("OAuth callback listener stopped while the sign-in was waiting; ending this sign-in",
				zap.String("server", c.config.Name),
				zap.String("correlation_id", correlationID))
			return false
		}

	case <-c.Gate().Context().Done():
		// GH #1722: the instance this login runs behind was retired (the
		// server was restarted, replaced, removed or quarantined) while the
		// person was still signing in. The code the browser delivers later
		// could not be exchanged through the retired gate, so stop waiting
		// and tell the callback page why.
		const reason = "the server's connection was retired (restarted, replaced, removed or quarantined) while the sign-in was in progress"
		c.logger.Warn("⚠️ OAuth login invalidated: upstream instance retired while waiting for the callback",
			zap.String("server", c.config.Name),
			zap.String("correlation_id", correlationID))
		callbackServer.InvalidateState(state, reason)
		return false

	case <-ctx.Done():
		if oauth.SignedOutDuringLogin(ctx) {
			c.logger.Info("OAuth sign-in ended: the server was signed out while it was waiting for the callback",
				zap.String("server", c.config.Name),
				zap.String("correlation_id", correlationID))
			callbackServer.InvalidateState(state, signedOutDuringLoginReason)
			return false
		}
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			c.logger.Warn("⏱️ OAuth authorization timeout",
				zap.String("server", c.config.Name),
				zap.String("correlation_id", correlationID))
			c.reportOAuthFailure(fmt.Errorf("OAuth authorization for %s was not completed before the sign-in window expired", c.config.Name))
			return false
		}
		c.logger.Info("OAuth flow cancelled",
			zap.String("server", c.config.Name))
		return false
	}

	if params.Err != nil {
		c.logger.Error("❌ OAuth authorization response refused",
			zap.String("server", c.config.Name),
			logSafeErrorField(params.Err))
		c.reportOAuthFailure(fmt.Errorf("OAuth authorization for %s was refused: %w", c.config.Name, params.Err))
		return false
	}
	c.logger.Info("🎯 OAuth callback received",
		zap.String("server", c.config.Name),
		zap.String("correlation_id", correlationID))

	// Defensive: dispatch is by state, so this cannot normally fire.
	if params.Get("state") != state {
		c.logger.Error("❌ State mismatch in OAuth callback",
			zap.String("server", c.config.Name),
			zap.String("expected", state),
			zap.String("got", params.Get("state")))
		c.reportOAuthFailure(fmt.Errorf("OAuth callback state mismatch for %s - the sign-in was not completed, please try again", c.config.Name))
		return false
	}

	// Get authorization code
	code := params.Get("code")
	if code == "" {
		if params.Get("error") != "" {
			c.logger.Error("❌ OAuth authorization failed",
				zap.String("server", c.config.Name),
				zap.String("error", params.Get("error")),
				zap.String("description", params.Get("error_description")))
			c.reportOAuthFailure(fmt.Errorf("OAuth authorization failed for %s: %s - %s",
				c.config.Name, params.Get("error"), params.Get("error_description")))
			return false
		}
		c.reportOAuthFailure(fmt.Errorf("OAuth callback for %s carried no authorization code", c.config.Name))
		return false
	}

	// Exchange the authorization code for a token
	clientStored, err := c.exchangeAuthorizationCode(ctx, oauthHandler, callbackServer, params.Query, waiter.issuer, codeVerifier)
	if oauth.SignedOutDuringLogin(ctx) {
		// Not a failure to show on the server: the user signed it out.
		c.logger.Info("OAuth sign-in ended: the server was signed out during the code exchange",
			zap.String("server", c.config.Name),
			zap.String("correlation_id", correlationID))
		return false
	}
	if err != nil {
		c.logger.Error("❌ Failed to exchange authorization code",
			zap.String("server", c.config.Name),
			logSafeErrorField(err))
		c.reportOAuthFailure(fmt.Errorf("OAuth token exchange failed for %s: %w", c.config.Name, err))
		return false
	}

	c.logger.Info("✅ OAuth authorization successful",
		zap.String("server", c.config.Name),
		zap.String("correlation_id", correlationID))

	// Mark OAuth as complete
	c.finishOAuth(!clientStored)
	tokenManager := oauth.GetTokenStoreManager()
	tokenManager.MarkOAuthCompletedBound(c.config.Name, c.CredentialBinding())
	return true
}

// signedOutDuringLoginReason is what the callback page says about a sign-in a
// logout ended (issue #2488).
const signedOutDuringLoginReason = "the server was signed out while the sign-in was in progress"

// defaultOAuthCallbackWait bounds the background callback wait when the caller
// supplied no deadline of its own. Manual logins come in with the manager's
// 30-minute context; this only covers callers that pass a plain background
// context.
const defaultOAuthCallbackWait = 30 * time.Minute

// oauthCallbackWaitContext returns a context bounded by the caller's deadline,
// falling back to defaultOAuthCallbackWait when the caller supplied none. The
// wait must follow the caller (the manager gives manual logins 30 minutes)
// rather than a hardcoded constant — a GitHub sign-in with 2FA or an org
// approval routinely takes longer than two minutes (issue #975).
func oauthCallbackWaitContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if _, ok := ctx.Deadline(); ok {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, defaultOAuthCallbackWait)
}

// reportOAuthFailure records an OAuth failure that has no caller to return an
// error to (the background callback waiter), so the operator sees it on the
// server's status instead of only in the log (issue #975).
//
// Spec 116 PR2b: the failure of a flow whose instance a commit retired, or
// whose result storage refused because the server was removed, replaced or
// reconfigured meanwhile, belongs to no server that exists now. Recording it
// by name would mark the replacement as failed, so it is only logged.
func (c *Client) reportOAuthFailure(err error) {
	if err == nil {
		return
	}
	if c.Retired() || errors.Is(err, oauth.ErrCredentialBindingStale) || dialgate.IsRetired(err) {
		c.logger.Debug("OAuth failure of a superseded server instance not recorded on the server status",
			zap.String("server", c.config.Name),
			logSafeErrorField(err))
		return
	}
	oauth.GetTokenStoreManager().RecordOAuthFailure(c.config.Name, err)
}

// ForceOAuthFlowWithResult forces an OAuth authentication flow and returns the auth URL and browser status.
// This is used by Phase 3 (Spec 020) to provide the auth URL to clients even when browser opens successfully.
func (c *Client) ForceOAuthFlowWithResult(ctx context.Context) (*OAuthStartResult, error) {
	c.logger.Info("🔐 Starting forced OAuth authentication flow",
		zap.String("server", c.config.Name))

	// Fast‑fail if OAuth is clearly not applicable for this server
	if !oauth.ManualLoginApplicable(c.config) {
		return nil, fmt.Errorf("OAuth is not supported or not applicable for server '%s'", c.config.Name)
	}

	// Spec 123 FR-031: see StartOAuthFlowQuick.
	if err := c.rejectManualLoginOnUndecryptableToken(); err != nil {
		return nil, err
	}

	// Clear any existing OAuth state
	c.clearOAuthState()

	// Ensure transport type is determined if not already set
	if c.transportType == "" {
		c.transportType = transport.DetermineTransportType(c.config)
		c.logger.Info("Transport type determined for OAuth flow",
			zap.String("server", c.config.Name),
			zap.String("transport_type", c.transportType))
	}

	// Mark context as manual OAuth flow to bypass rate limiting
	manualCtx := context.WithValue(ctx, manualOAuthKey, true)

	// Try to create an OAuth-enabled client that will trigger the OAuth flow
	switch c.transportType {
	case transportHTTP, transportHTTPStreamable:
		return c.forceHTTPOAuthFlowWithResult(manualCtx)
	case transportSSE:
		return c.forceSSEOAuthFlowWithResult(manualCtx)
	default:
		return nil, fmt.Errorf("OAuth not supported for transport type: %s", c.transportType)
	}
}

// wrapOAuthConfigError turns a nil OAuth config into an error the operator can
// act on.
//
// The historical message — "failed to create OAuth config - server may not
// support OAuth" — never mentioned the actual cause. A malformed
// `oauth.redirect_uri` is the common one, and it is a PERMANENT failure: the
// operator saw a generic "server may not support OAuth" forever, with no hint
// that a field they typed was to blame. When internal/oauth reports a reason,
// carry it through so it reaches the connection error and the health detail.
func wrapOAuthConfigError(err error) error {
	if err != nil {
		return fmt.Errorf("failed to create OAuth config: %w", err)
	}
	return fmt.Errorf("failed to create OAuth config - server may not support OAuth")
}

// forceHTTPOAuthFlowWithResult forces OAuth flow for HTTP transport and returns auth URL/browser status.
func (c *Client) forceHTTPOAuthFlowWithResult(ctx context.Context) (*OAuthStartResult, error) {
	// Create OAuth config with auto-detected extra params (RFC 8707 resource)
	oauthConfig, extraParams, oauthConfigErr := oauth.CreateOAuthConfigWithEnv(c.oauthEnv(ctx), c.config, c.storage, c.oauthLogger())
	if oauthConfig == nil {
		c.logger.Error("❌ Failed to create OAuth config",
			zap.String("server", c.config.Name),
			logSafeErrorField(oauthConfigErr))
		return nil, wrapOAuthConfigError(oauthConfigErr)
	}

	c.logger.Info("🌐 Starting manual HTTP OAuth flow with result tracking...",
		zap.String("server", c.config.Name),
		zap.Int("extra_params_count", len(extraParams)))

	// Create HTTP transport config with OAuth
	httpConfig := c.httpTransportConfig(c.config, oauthConfig)

	// Create OAuth-enabled HTTP client using transport layer
	httpClient, err := transport.CreateHTTPClient(httpConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to create OAuth HTTP client: %w", err)
	}

	// Store the client temporarily
	c.client = httpClient
	c.bindOAuthRefresher(oauthConfig) // Spec 113 FR-002: serialize mcp-go's reactive refresh

	c.logger.Info("🚀 Starting OAuth HTTP client and triggering initialization to force authorization...")

	// Start the client first
	err = c.client.Start(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to start OAuth client: %w", err)
	}

	// Now try to initialize - this will trigger OAuth authorization requirement
	c.logger.Info("🎯 Attempting initialize to trigger OAuth authorization requirement...")
	err = c.initialize(ctx)
	if err == nil {
		// GH #1271: a per-method-auth upstream passes this probe; honour the
		// operator's oauth block instead of concluding "no OAuth needed".
		err = c.forcedAuthorizationRequired()
	}
	if err != nil {
		// Check if this is an OAuth authorization error that we need to handle manually
		if client.IsOAuthAuthorizationRequiredError(err) || c.isOAuthError(err) {
			c.logger.Info("✅ OAuth authorization requirement triggered - starting manual OAuth flow",
				zap.String("error_type", fmt.Sprintf("%T", err)),
				zap.String("error", err.Error()))

			// Handle OAuth authorization manually and get result
			result, oauthErr := c.handleOAuthAuthorizationWithResult(ctx, err, oauthConfig, extraParams)
			if oauthErr != nil {
				return result, fmt.Errorf("OAuth authorization failed: %w", oauthErr)
			}

			// Retry initialization after OAuth is complete
			c.logger.Info("🔄 Retrying initialization after OAuth authorization")
			err = c.initialize(ctx)
			if err != nil {
				return result, fmt.Errorf("initialization failed after OAuth authorization: %w", err)
			}

			c.logger.Info("✅ Manual HTTP OAuth authentication completed successfully")
			return result, nil
		}
		return nil, fmt.Errorf("initialization failed with non-OAuth error: %w", err)
	}

	c.logger.Info("✅ Manual HTTP OAuth authentication completed successfully (no OAuth needed)")
	return &OAuthStartResult{BrowserOpened: false}, nil
}

// forceSSEOAuthFlowWithResult forces OAuth flow for SSE transport and returns auth URL/browser status.
func (c *Client) forceSSEOAuthFlowWithResult(ctx context.Context) (*OAuthStartResult, error) {
	// Create OAuth config with auto-detected extra params (RFC 8707 resource)
	oauthConfig, extraParams, oauthConfigErr := oauth.CreateOAuthConfigWithEnv(c.oauthEnv(ctx), c.config, c.storage, c.oauthLogger())
	if oauthConfig == nil {
		c.logger.Error("❌ Failed to create OAuth config",
			zap.String("server", c.config.Name),
			logSafeErrorField(oauthConfigErr))
		return nil, wrapOAuthConfigError(oauthConfigErr)
	}

	c.logger.Info("🌐 Starting manual SSE OAuth flow with result tracking...",
		zap.String("server", c.config.Name),
		zap.Int("extra_params_count", len(extraParams)))

	// Create SSE transport config with OAuth
	httpConfig := c.httpTransportConfig(c.config, oauthConfig)

	// Create OAuth-enabled SSE client using transport layer
	sseClient, err := transport.CreateSSEClient(httpConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to create OAuth SSE client: %w", err)
	}

	// Store the client temporarily
	c.client = sseClient
	c.bindOAuthRefresher(oauthConfig) // Spec 113 FR-002: serialize mcp-go's reactive refresh

	c.logger.Info("🚀 Starting OAuth SSE client and triggering authorization...")

	// Start the client first - this may fail with authorization required for SSE
	var result *OAuthStartResult
	err = c.client.Start(ctx)
	if err != nil {
		// Check if this is an OAuth authorization error from Start()
		if c.isOAuthError(err) || strings.Contains(err.Error(), "authorization required") || strings.Contains(err.Error(), "no valid token") {
			c.logger.Info("✅ OAuth authorization required from SSE Start() - triggering manual OAuth flow")

			// Handle OAuth authorization manually and get result. Assign the
			// outer result (a := here used to shadow it, so the auth URL and
			// browser status from a Start()-triggered flow were dropped and
			// the post-initialize check below could not tell a flow had run).
			var oauthErr error
			result, oauthErr = c.handleOAuthAuthorizationWithResult(ctx, err, oauthConfig, extraParams)
			if oauthErr != nil {
				return result, fmt.Errorf("OAuth authorization failed: %w", oauthErr)
			}

			// Retry starting the client after OAuth is complete
			c.logger.Info("🔄 Retrying SSE client start after OAuth authorization")
			err = c.client.Start(ctx)
			if err != nil {
				return result, fmt.Errorf("SSE client start failed after OAuth authorization: %w", err)
			}
		} else {
			return nil, fmt.Errorf("failed to start OAuth client: %w", err)
		}
	}

	// Now try to initialize to ensure connection is working
	c.logger.Info("🎯 Attempting initialize to verify connection...")
	err = c.initialize(ctx)
	if err == nil && result == nil {
		// GH #1271: a per-method-auth upstream passes this probe; honour the
		// operator's oauth block instead of concluding "no OAuth needed".
		// (result != nil means Start() already ran the flow above.)
		err = c.forcedAuthorizationRequired()
	}
	if err != nil {
		// Check if this is an OAuth authorization error that we need to handle manually
		if client.IsOAuthAuthorizationRequiredError(err) || c.isOAuthError(err) {
			c.logger.Info("✅ OAuth authorization requirement from initialize - starting manual OAuth flow")

			// Handle OAuth authorization manually and get result (assign the
			// outer result — see the Start() branch above).
			var oauthErr error
			result, oauthErr = c.handleOAuthAuthorizationWithResult(ctx, err, oauthConfig, extraParams)
			if oauthErr != nil {
				return result, fmt.Errorf("OAuth authorization failed: %w", oauthErr)
			}

			// Retry initialization after OAuth is complete
			c.logger.Info("🔄 Retrying initialization after OAuth authorization")
			err = c.initialize(ctx)
			if err != nil {
				return result, fmt.Errorf("initialization failed after OAuth authorization: %w", err)
			}
		} else {
			return nil, fmt.Errorf("initialization failed with non-OAuth error: %w", err)
		}
	}

	c.logger.Info("✅ Manual SSE OAuth authentication completed successfully")
	if result == nil {
		result = &OAuthStartResult{BrowserOpened: false}
	}
	return result, nil
}

// isManualOAuthFlow checks if this is a manual OAuth flow
func (c *Client) isManualOAuthFlow(ctx context.Context) bool {
	// Check if context has manual OAuth marker
	if ctx != nil {
		if value := ctx.Value(manualOAuthKey); value != nil {
			if manual, ok := value.(bool); ok && manual {
				return true
			}
		}
	}
	return false
}

// clearOAuthState clears OAuth state (for cleaning up stale state)
func (c *Client) clearOAuthState() {
	c.oauthMu.Lock()
	defer c.oauthMu.Unlock()

	c.logger.Info("🧹 Clearing OAuth state",
		zap.String("server", c.config.Name),
		zap.Bool("was_in_progress", c.oauthInProgress),
		zap.Bool("was_completed", c.oauthCompleted))

	c.oauthInProgress = false
	c.oauthCompleted = false
	c.lastOAuthTimestamp = time.Time{}
}

// scrubbedFlowError masks every free-text and URL leaf of a structured OAuth
// error at the point it is BUILT (issue #1158, review round 2 finding B7).
//
// The struct is JSON-encoded straight to the REST caller by handleServerLogin
// and rendered by `mcpproxy auth status`, so every string on it is a published
// surface. The original fix scrubbed the leaves it could see one at a time and
// half of one struct got done: emptyClientIDFlowError masked
// `Details.ServerURL` and then set `Details.DCRStatus.Error = dcrErr.Error()`
// RAW on the same struct — a DCR failure quotes the registration endpoint URL,
// and mcp-go returns the provider's own response text there.
//
// Scrubbing per-field at eight construction sites is how that happens. This
// walks the whole struct instead, so a leaf added later is covered by
// construction rather than by whoever remembers.
//
// The rules are the package's own: URL leaves keep scheme/host/path through the
// deep audit renderer (the panel exists to say WHICH endpoint failed), and
// free text goes through ScrubUpstreamText, which is what an
// originated-outside-mcpproxy string gets everywhere else in the tree.
//
// Idempotent: every rule is a no-op on its own output, so wrapping a value that
// was already rendered safely (`c.logSafeURL()`) costs nothing.
func scrubbedFlowError(e *contracts.OAuthFlowError) *contracts.OAuthFlowError {
	if e == nil {
		return nil
	}
	e.Message = oauth.ScrubUpstreamText(e.Message)
	e.Suggestion = oauth.ScrubUpstreamText(e.Suggestion)
	e.DebugHint = oauth.ScrubUpstreamText(e.DebugHint)
	if d := e.Details; d != nil {
		d.ServerURL = oauth.LogSafeURL(d.ServerURL)
		scrubMetadataStatus(d.ProtectedResourceMetadata)
		scrubMetadataStatus(d.AuthorizationServerMetadata)
		if s := d.DCRStatus; s != nil {
			s.Error = oauth.ScrubUpstreamText(s.Error)
		}
	}
	return e
}

func scrubMetadataStatus(m *contracts.MetadataStatus) {
	if m == nil {
		return
	}
	m.URLChecked = oauth.LogSafeURL(m.URLChecked)
	m.Error = oauth.ScrubUpstreamText(m.Error)
	for i, u := range m.AuthorizationServers {
		m.AuthorizationServers[i] = oauth.LogSafeURL(u)
	}
}
