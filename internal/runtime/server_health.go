package runtime

import (
	"time"

	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/health"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/oauth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime/stateview"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/stringutil"
)

// serverHealthFacts is what decides one server's health: its stored sign-in,
// its last error and the resulting status.
type serverHealthFacts struct {
	// oauthRequired covers a configured oauth block and an autodiscovered need.
	oauthRequired bool
	oauthStatus   string // "authenticated", "expired", "error", "none" or empty
	// authenticated means a stored access token exists; tokenValid that it has
	// not expired.
	authenticated bool
	tokenValid    bool
	// tokenExpiresAt is zero when no expiry is known.
	tokenExpiresAt  time.Time
	hasRefreshToken bool
	// registration is the stored OAuth record, a sign-in or a client
	// registration without one.
	registration *storage.OAuthTokenRecord
	// oauthUndecryptable is the coded error for a stored OAuth row the
	// configured key cannot decrypt (Spec 123 FR-031).
	oauthUndecryptable error
	lastError          string
	availableToolCount int
	userLoggedOut      bool
	health             *contracts.HealthStatus
}

// serverHealth computes one server's health. The server list and the outcomes
// an agent is given (Spec 128) both use it, so they cannot disagree. It only
// reads.
func (r *Runtime) serverHealth(serverStatus *stateview.ServerStatus, oauthExpiryWarningHours float64) serverHealthFacts {
	// Read once: concurrent tool
	// calls set this flag, and the stored-row probe and the health input
	// below must see the same value.
	callTimeOAuthRequired := r.callTimeOAuthRequired(serverStatus.Name)
	connected := serverStatus.Connected

	// Stored sign-in
	var url string
	var oauthServerKey string
	var oauthRequired, tokenValid bool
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
		url = serverStatus.Config.URL

		oauthRequired = serverStatus.Config.OAuth != nil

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
				oauthRequired = true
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

				oauthRequired = true
				// No expiration means the token is valid indefinitely.
				tokenValid = token.ExpiresAt.IsZero() || time.Now().Before(token.ExpiresAt)
				if tokenValid {
					oauthStatus = string(oauth.OAuthStatusAuthenticated)
				} else {
					oauthStatus = string(oauth.OAuthStatusExpired)
				}
			} else {
				// A DCR-only record still identifies an autodiscovered OAuth
				// server, but is not evidence of a completed login.
				if err == nil && token != nil {
					oauthRequired = true
					registration = token
				}
				// No access token - check if OAuth config exists to determine status
				if oauthRequired {
					oauthStatus = string(oauth.OAuthStatusNone)
				}
			}
		}
	}

	// Check for OAuth error in last_error - this indicates OAuth autodiscovery detected
	// an OAuth-required server that has no token (user needs to authenticate)
	if oauthStatus != string(oauth.OAuthStatusExpired) && serverStatus.LastError != "" {
		if oauth.IsOAuthError(serverStatus.LastError) && !health.IsConnectionFailure(serverStatus.LastError) {
			// Not known as an OAuth server yet: an autodiscovery server that needs OAuth
			if !oauthRequired {
				oauthRequired = true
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
	if !oauthRequired && r.signedOutOfDiscoveredOAuth(serverStatus.Name) {
		oauthRequired = true
		oauthStatus = string(oauth.OAuthStatusNone)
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

	// user_logged_out flag from the managed client
	// This indicates if the user explicitly logged out, which prevents auto-reconnection
	var userLoggedOut bool
	var signInURL, signInMessage string
	// MCP-2084: call-time OAuth requirement — set when an anonymously-connected
	// server rejected a tools/call with "authorization required". Drives a
	// proactive Sign-in CTA even though the server looks connected.
	if r.upstreamManager != nil {
		if client, exists := r.upstreamManager.GetClient(serverStatus.Name); exists && client != nil {
			userLoggedOut = client.IsUserLoggedOut()
			signInURL, signInMessage = client.PendingURLSignIn()
		}
	}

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
		OAuthRequired:         oauthRequired,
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
	return serverHealthFacts{
		oauthRequired:      oauthRequired,
		tokenValid:         tokenValid,
		oauthStatus:        oauthStatus,
		authenticated:      authenticated,
		tokenExpiresAt:     tokenExpiresAt,
		hasRefreshToken:    hasRefreshToken,
		registration:       registration,
		oauthUndecryptable: oauthUndecryptable,
		lastError:          lastError,
		availableToolCount: availableToolCount,
		userLoggedOut:      userLoggedOut,
		health:             healthStatus,
	}
}
