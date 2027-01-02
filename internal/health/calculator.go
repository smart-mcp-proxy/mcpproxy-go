// Package health provides unified health status calculation for upstream MCP servers.
package health

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/diagnostics"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/stringutil"
)

// RefreshState represents the current state of token refresh for health reporting.
// Mirrors oauth.RefreshState for decoupling.
type RefreshState int

const (
	// RefreshStateIdle means no refresh is pending or in progress.
	RefreshStateIdle RefreshState = iota
	// RefreshStateScheduled means a proactive refresh is scheduled at 80% lifetime.
	RefreshStateScheduled
	// RefreshStateRetrying means refresh failed and is retrying with exponential backoff.
	RefreshStateRetrying
	// RefreshStateFailed means refresh permanently failed (e.g., invalid_grant).
	RefreshStateFailed
)

// HealthCalculatorInput contains all fields needed to calculate health status.
// This struct normalizes data from different sources (StateView, storage, config).
type HealthCalculatorInput struct {
	// Server identification
	Name string

	// Admin state
	Enabled     bool
	Quarantined bool

	// Connection state
	State     string // "connected", "connecting", "error", "idle", "disconnected"
	Connected bool
	LastError string

	// HasEndpointURL reports whether this server is addressed by a configured
	// URL (an HTTP/SSE server) rather than by a spawned command (stdio). It
	// gates ActionEditURL: a stdio server can perfectly well emit "no such
	// host" — an npx/uvx install failing to reach its package registry does
	// exactly that — and offering "Edit URL" for it would point the user at a
	// field that does not exist.
	HasEndpointURL bool

	// OAuth state (only for OAuth-enabled servers)
	OAuthRequired   bool
	OAuthStatus     string     // "authenticated", "expired", "error", "none"
	TokenExpiresAt  *time.Time // When token expires
	HasRefreshToken bool       // True if refresh token exists
	UserLoggedOut   bool       // True if user explicitly logged out

	// CallTimeOAuthRequired is set when a server connected anonymously (no config
	// OAuth) and listed tools successfully, but a tool call returned an
	// "authorization required" / 401 — i.e. the endpoint enforces OAuth only at
	// tools/call time (e.g. Google's sqladmin MCP). The managed client records
	// this on a call-time auth failure so we can surface a proactive Sign-in CTA
	// instead of reporting the server as fully healthy. MCP-2084.
	CallTimeOAuthRequired bool

	// SignInURL is set when the server (stdio included) refused a tools/list or
	// tools/call with a URL elicitation (MCP URLElicitationRequiredError,
	// -32042): the user must open this page to sign in. SignInMessage is the
	// server's explanation. The login action opens the URL.
	SignInURL     string
	SignInMessage string

	// Secret/config detection
	MissingSecret  string // Secret name if unresolved (e.g., "GITHUB_TOKEN")
	OAuthConfigErr string // OAuth config error (e.g., "requires 'resource' parameter")
	// OAuthTokenUndecryptable is set when the server's stored OAuth row cannot
	// be decrypted with the configured key (Spec 123 FR-031): the detail
	// sentence ("stored OAuth token cannot be decrypted: <reason>"). The
	// connection error carries the same sentence, so it is also derived from
	// LastError (ExtractOAuthTokenUndecryptable). Never a login state.
	OAuthTokenUndecryptable string

	// Tool info
	ToolCount int

	// RetryStopped reports that automatic reconnection has been permanently
	// given up because the classifier proved the failure deterministic (GH
	// #1145). It is checked ahead of the generic connection-state branches: a
	// parked server IS in "error", but reporting it as an ordinary error hides
	// the one thing the user needs to know — that nothing will retry on its own.
	RetryStopped bool
	// RetryStoppedCode is the stable MCPX_* code that justified stopping.
	RetryStoppedCode string
	// RetryStoppedReason is the human-readable cause from the diagnostics catalog.
	RetryStoppedReason string
	// RetryCount is the number of consecutive failed connection attempts, used
	// only to say how many were made before giving up.
	RetryCount int

	// NetworkFailure reports that the server's current Error is a network
	// failure (DNS, dial, refused, timeout before any upstream answered):
	// mcpproxy retries it automatically and reconnects it as soon as the
	// network is back (GH #1929). NextRetryAt is when the next automatic
	// attempt is due, nil when unknown.
	NetworkFailure bool
	NextRetryAt    *time.Time
	// NetworkGaveUp: the client stopped its regular retries (20 failures) and
	// now probes every 30 minutes, besides reconnecting when the network is
	// back. The outage then stays an attention item (status error).
	NetworkGaveUp bool

	// Refresh state (for health status integration - Spec 023)
	RefreshState       RefreshState // Current refresh state from RefreshManager
	RefreshRetryCount  int          // Number of retry attempts
	RefreshLastError   string       // Human-readable error message
	RefreshNextAttempt *time.Time   // When next retry will occur

	// Rolling tool-call failure rate (Spec 113-d). CallsInWindow counts only
	// calls that say something about the upstream (successes and transport/
	// HTTP/JSON-RPC/timeout failures); isError tool results and proxy-side
	// refusals are excluded by the recorder. DominantCallFailureKind is a short
	// label ("timeout", "network", ...) used only in the detail text.
	CallsInWindow           int
	CallFailuresInWindow    int
	DominantCallFailureKind string

	// WaitingForService names the service (config mcpServers[].depends_on) this
	// server waits for before it connects; empty when it waits for none.
	// ServiceWaitDetail says what the service is doing, and
	// ServiceWaitProblem is set when the wait will not end on its own.
	WaitingForService  string
	ServiceWaitDetail  string
	ServiceWaitProblem bool
}

// Call failure rate thresholds (Spec 113 FR-065). Constants, not config.
const (
	// CallFailureWindow is the rolling window the recorder keeps.
	CallFailureWindow = 5 * time.Minute
	// CallFailureMinSamples is the minimum counted calls before the rate applies.
	CallFailureMinSamples = 5
	// CallFailureRatio is the failure ratio that must be exceeded (strictly).
	CallFailureRatio = 0.5
)

// HealthCalculatorConfig contains configurable thresholds for health calculation.
type HealthCalculatorConfig struct {
	// ExpiryWarningDuration is the duration before token expiry to show degraded status.
	// Default: 1 hour
	ExpiryWarningDuration time.Duration
}

// DefaultHealthConfig returns the default health calculator configuration.
func DefaultHealthConfig() *HealthCalculatorConfig {
	return &HealthCalculatorConfig{
		ExpiryWarningDuration: time.Hour,
	}
}

// CalculateHealth calculates the unified health status for a server.
// The algorithm uses a priority-based approach where admin state is checked first,
// followed by connection state, then OAuth state.
//
// A server that would otherwise report ready/healthy is downgraded to degraded
// when its rolling tool-call failure rate is high (Spec 113-d). Every other
// outcome (disabled, quarantined, connecting, unhealthy, OAuth, refresh) takes
// precedence and is returned untouched.
func CalculateHealth(input HealthCalculatorInput, cfg *HealthCalculatorConfig) *contracts.HealthStatus {
	return withSignInURL(applyCallFailureRate(applyConnectedUndecryptable(calculateHealthBase(input, cfg), input), input), input)
}

// withSignInURL names the page the login action opens when the server asked
// for its own sign-in: the login opens that page (and nothing else) while it
// is pending, so every surface can show the full URL before the user agrees.
// Only for a connected server whose own MCP sign-in is fine: otherwise the
// login is OAuth's.
func withSignInURL(h *contracts.HealthStatus, input HealthCalculatorInput) *contracts.HealthStatus {
	if h != nil && input.SignInURL != "" && input.Connected && !input.CallTimeOAuthRequired &&
		slices.Contains(h.Actions, ActionLogin) {
		h.SignInURL = input.SignInURL
	}
	return h
}

// applyConnectedUndecryptable is Spec 123 FR-031 for a connected server: one
// that connected anonymously (or on a still-valid session) and then needs a
// sign-in meets the undecryptable stored OAuth row, so `login` (which could
// not overwrite the row) is replaced by the unhealthy/configure outcome the
// disconnected branches already return. Only the explicit input field counts
// here (never LastError text), and only an outcome that was about to offer
// `login` changes: a connected server that needs no sign-in stays as it was.
func applyConnectedUndecryptable(status *contracts.HealthStatus, input HealthCalculatorInput) *contracts.HealthStatus {
	if status == nil || !input.Connected || input.OAuthTokenUndecryptable == "" || status.Action != ActionLogin {
		return status
	}
	status.Level = LevelUnhealthy
	status.Summary = oauthTokenUndecryptableSummary
	status.Detail = input.OAuthTokenUndecryptable
	status.Action = ActionConfigure
	status.Status = StatusNeedsConfig
	status.Usable = false
	status.Actions = []string{ActionConfigure}
	if status.AdminState == StateQuarantined {
		status.Actions = []string{ActionConfigure, ActionApprove}
	}
	return status
}

// applyCallFailureRate downgrades a ready, enabled, healthy result to degraded
// when failures/total over the window exceeds CallFailureRatio with at least
// CallFailureMinSamples counted calls. Applied to every healthy return,
// including the early one for an auto-refreshable OAuth token inside the
// expiry-warning window.
func applyCallFailureRate(status *contracts.HealthStatus, input HealthCalculatorInput) *contracts.HealthStatus {
	if status == nil || status.Level != LevelHealthy || status.AdminState != StateEnabled || status.Status != StatusReady {
		return status
	}
	if input.CallsInWindow < CallFailureMinSamples ||
		float64(input.CallFailuresInWindow)/float64(input.CallsInWindow) <= CallFailureRatio {
		return status
	}
	detail := "The server is connected but most recent tool calls failed."
	if input.DominantCallFailureKind != "" {
		detail = fmt.Sprintf("The server is connected but most recent tool calls failed; the most common failure is %s.", input.DominantCallFailureKind)
	}
	status.Level = LevelDegraded
	status.Summary = fmt.Sprintf("%d of %d tool calls failed in the last %d min",
		input.CallFailuresInWindow, input.CallsInWindow, int(CallFailureWindow/time.Minute))
	status.Detail = detail
	status.Action = ActionViewLogs
	status.Actions = []string{ActionViewLogs}
	return status
}

func calculateHealthBase(input HealthCalculatorInput, cfg *HealthCalculatorConfig) *contracts.HealthStatus {
	if cfg == nil {
		cfg = DefaultHealthConfig()
	}

	// 1. Admin state checks - these short-circuit health calculation
	if !input.Enabled {
		return &contracts.HealthStatus{
			Level:      LevelHealthy, // Disabled is intentional, not broken
			AdminState: StateDisabled,
			Summary:    "Disabled",
			Action:     ActionEnable,
			Status:     StatusDisabled,
			Usable:     false,
			Actions:    []string{ActionEnable},
		}
	}

	// Spec 123 FR-031: an undecryptable stored OAuth row. Checked ahead of
	// every OAuth/login branch: a login cannot overwrite the row, so "log in"
	// is never the fix; the operator restores the key or discards the row.
	undecryptable := ""
	if !input.Connected {
		undecryptable = input.OAuthTokenUndecryptable
		if undecryptable == "" {
			undecryptable = ExtractOAuthTokenUndecryptable(input.LastError)
		}
	}
	needsConfigSummary, needsConfigDetail := oauthTokenUndecryptableSummary, undecryptable
	// Spec 135 FR-006: refused authorization server metadata. A login meets
	// the same document, so the fix is the server or its configuration.
	if !input.Connected && needsConfigDetail == "" && isOAuthMetadataRefusal(input.LastError) {
		needsConfigSummary, needsConfigDetail = oauthMetadataRefusedSummary, input.LastError
	}
	// Spec 135 FR-009: the changed server would also get a configured client
	// credential, which a login does not replace.
	if !input.Connected && needsConfigDetail == "" && issuerChangedNeedsConfig(input.LastError) {
		needsConfigSummary, needsConfigDetail = oauthIssuerChangedSummary, input.LastError
	}

	if input.Quarantined {
		state := strings.ToLower(input.State)

		if needsConfigDetail != "" {
			return &contracts.HealthStatus{
				Level:      LevelUnhealthy,
				AdminState: StateQuarantined,
				Summary:    needsConfigSummary,
				Detail:     needsConfigDetail,
				Action:     ActionConfigure,
				Status:     StatusNeedsConfig,
				Usable:     false,
				Actions:    []string{ActionConfigure, ActionApprove},
			}
		}

		// FR-010: a quarantined server that ALSO needs OAuth sign-in reports
		// `login` (was `approve`) — the quarantined branch now checks the same
		// OAuth-login-required inputs the later OAuth branches use, before it
		// short-circuits on the admin state alone. Checked first because
		// signing in is the operator's actual next step; approval alone would
		// leave the server unable to connect.
		if needsLogin, level, summary, detail := quarantinedOAuthLoginState(input, state); needsLogin {
			return &contracts.HealthStatus{
				Level:      level,
				AdminState: StateQuarantined,
				Summary:    summary,
				Detail:     detail,
				Action:     ActionLogin,
				Status:     StatusSignInRequired,
				Usable:     false,
				Actions:    []string{ActionLogin, ActionApprove},
			}
		}

		status := &contracts.HealthStatus{
			Level:      LevelHealthy, // Quarantined is intentional, not broken
			AdminState: StateQuarantined,
			Summary:    "Quarantined for review",
			Action:     ActionApprove,
			Status:     StatusNeedsReview,
			Usable:     false,
			Actions:    []string{ActionApprove},
		}
		// ...but a quarantined server that cannot START is broken, and this
		// early return used to discard that. Being disconnected is NOT the
		// signal: the supervisor deliberately disconnects a quarantined server
		// and refuses to dial it (ActionDisconnect on
		// `Quarantined && !IsInspectionExempted`), so `connected: false` is the
		// designed state. A transport FAULT is different — the scanner dials
		// quarantined servers under an inspection exemption, so a missing
		// binary or a dead host is genuinely observable.
		//
		// Observed live: a quarantined stdio server pointed at a nonexistent
		// command reported state="error" with a full spawn failure, while this
		// function answered healthy/approve. Approving it hands the user a
		// second failure.
		//
		// Round-6 review finding: this upgrade originally checked
		// `state == "error"` only, even though this function's own doc comment
		// (above) says "disconnected" is the DESIGNED state a quarantined
		// server settles into — and the round-4 regression test
		// (TestCalculateHealth_QuarantinedDisconnectedOAuthError) already
		// proves "disconnected" can carry a genuine LastError. A quarantined,
		// OAuth-configured server whose inspection-exempt dial fails for a
		// non-OAuth reason (e.g. "dial tcp: no route to host") and settles
		// into state="disconnected" must upgrade exactly like its "error"
		// twin, not stay "Quarantined for review" and hand the user a
		// still-dead server on approval.
		//
		// The admin contract is unchanged — still quarantined, and approval is
		// still the operator's next step — so the review flow and the tray's
		// quarantine handling keep working. Only the level and the summary
		// stop claiming the server is fine.
		// An OAuth server awaiting sign-in is the same story: it cannot connect
		// until the user signs in, so it is an attention item, not healthy — but
		// that case is caught above by quarantinedOAuthLoginState (which now
		// folds in quarantinedAwaitingSignIn's autodetected-OAuth markers, see
		// its own comment) and returns before this point with the fuller
		// Action/Status/Actions triple (FR-010: `login`/StatusSignInRequired),
		// not just an upgraded Level/Summary. Reaching here means that check
		// already said no, so only the non-OAuth transport fault remains.
		if (state == "error" || state == "disconnected") && input.LastError != "" {
			status.Level = LevelUnhealthy
			status.Summary = "Quarantined — " + formatErrorSummary(input.LastError)
			status.Detail = input.LastError
			status.Status = StatusError
			status.Actions = []string{ActionApprove, ActionViewLogs}
		}
		return status
	}

	// 2. Missing secret check
	if input.MissingSecret != "" {
		return &contracts.HealthStatus{
			Level:      LevelUnhealthy,
			AdminState: StateEnabled,
			Summary:    "Missing secret",
			Detail:     input.MissingSecret,
			Action:     ActionSetSecret,
			Status:     StatusNeedsSecret,
			Usable:     false,
			Actions:    []string{ActionSetSecret},
		}
	}

	// 3. OAuth config error check
	if input.OAuthConfigErr != "" {
		return &contracts.HealthStatus{
			Level:      LevelUnhealthy,
			AdminState: StateEnabled,
			Summary:    "OAuth configuration error",
			Detail:     input.OAuthConfigErr,
			Action:     ActionConfigure,
			Status:     StatusNeedsConfig,
			Usable:     false,
			Actions:    []string{ActionConfigure},
		}
	}

	// 3a. Undecryptable stored OAuth row (Spec 123 FR-031), ahead of the park
	// and connection-state branches, which would offer restart or login.
	if needsConfigDetail != "" {
		return &contracts.HealthStatus{
			Level:      LevelUnhealthy,
			AdminState: StateEnabled,
			Summary:    needsConfigSummary,
			Detail:     needsConfigDetail,
			Action:     ActionConfigure,
			Status:     StatusNeedsConfig,
			Usable:     false,
			Actions:    []string{ActionConfigure},
		}
	}

	// 3b. Automatic reconnection permanently given up (GH #1145). Checked before
	// the connection-state switch because a parked server sits in "error" and
	// would otherwise render as a generic "Connection error" that looks like it
	// is still retrying. Restart is the correct CTA: once the config is fixed it
	// is the explicit user action that un-parks the server.
	if input.RetryStopped {
		summary := input.RetryStoppedReason
		if summary == "" {
			summary = formatErrorSummary(input.LastError)
		}
		detail := fmt.Sprintf("Automatic reconnection stopped after %s because this failure cannot be fixed by retrying.",
			pluralAttempts(input.RetryCount))
		if input.RetryStoppedCode != "" {
			// The stable code is what the user pastes into a bug report and what
			// docs.mcpproxy.app/errors/<CODE> is keyed on.
			detail += " Diagnostic code: " + input.RetryStoppedCode + "."
		}
		if input.LastError != "" {
			detail += " Last error: " + input.LastError
		}
		return &contracts.HealthStatus{
			Level:      LevelUnhealthy,
			AdminState: StateEnabled,
			Summary:    summary,
			Detail:     detail,
			Action:     ActionRestart,
			Status:     StatusError,
			Usable:     false,
			Actions:    []string{ActionRestart, ActionViewLogs},
		}
	}

	// 3c. Waiting for a service (config mcpServers[].depends_on): the server is
	// held until the service is ready, so its own connection state says
	// nothing. A starting service resolves on its own; a disabled or failing
	// one is reported, and the fix is on the service, not on this server.
	if input.WaitingForService != "" && !input.Connected {
		status := &contracts.HealthStatus{
			Level:      LevelHealthy,
			AdminState: StateEnabled,
			Summary:    serviceWaitSummaryPrefix + input.WaitingForService,
			Detail:     input.ServiceWaitDetail,
			Action:     ActionNone,
			Status:     StatusConnecting,
			Usable:     false,
			Actions:    []string{},
		}
		if input.ServiceWaitProblem {
			status.Level = LevelDegraded
			status.Status = StatusError
		}
		return status
	}

	// 4. Connection state checks
	// Normalize state to lowercase for consistent matching
	// (ConnectionState.String() returns "Error", "Disconnected", etc.)
	state := strings.ToLower(input.State)
	switch state {
	case "error":
		// For OAuth-required servers with OAuth-related errors, suggest login instead of restart
		level := LevelUnhealthy
		action := ActionRestart
		summary := formatErrorSummary(input.LastError)
		if input.HasEndpointURL && isEndpointAddressError(input.LastError) {
			action = ActionEditURL
		}
		detail := input.LastError
		if oauthActionApplies(input) {
			level, action, summary = oauthAttentionState(input.LastError)
		} else if input.NetworkFailure {
			// GH #1929: a network failure is temporary from mcpproxy's side —
			// it retries on its own and reconnects as soon as the network is
			// back — so it reads as amber "Reconnecting", with when the next
			// attempt is due. Restart / Edit URL stay offered.
			level, summary, detail = networkFailureState(summary, input)
		}
		statusVal, usable, actions := connectionErrorStatus(action)
		if input.NetworkFailure && !input.NetworkGaveUp && action == ActionRestart && !oauthActionApplies(input) {
			// Still retrying on its own: "Connecting" (CLI STATUS, tray, Web
			// UI), not an attention item. After give-up it stays "error".
			statusVal = StatusConnecting
		}
		return &contracts.HealthStatus{
			Level:      level,
			AdminState: StateEnabled,
			Summary:    summary,
			Detail:     detail,
			Action:     action,
			Status:     statusVal,
			Usable:     usable,
			Actions:    actions,
		}
	case "disconnected":
		// A logout disconnects the server and stops it reconnecting, so this
		// is the state it stays in: signing in is the way back, not a restart
		// (issue #2488).
		if input.OAuthRequired && input.UserLoggedOut {
			return loggedOutStatus()
		}
		level := LevelUnhealthy
		summary := "Disconnected"
		action := ActionRestart
		if input.LastError != "" {
			summary = formatErrorSummary(input.LastError)
			if input.HasEndpointURL && isEndpointAddressError(input.LastError) {
				action = ActionEditURL
			}
			// For OAuth-required servers with OAuth-related errors, suggest login
			if oauthActionApplies(input) {
				level, action, summary = oauthAttentionState(input.LastError)
			}
		}
		statusVal, usable, actions := connectionErrorStatus(action)
		return &contracts.HealthStatus{
			Level:      level,
			AdminState: StateEnabled,
			Summary:    summary,
			Detail:     input.LastError,
			Action:     action,
			Status:     statusVal,
			Usable:     usable,
			Actions:    actions,
		}
	case "pending auth", "pending_auth":
		// Parked awaiting user login (#1013): the client stopped redialing on
		// purpose, so this never "resolves on its own" — it is always an
		// attention item with a Sign-in CTA, regardless of OAuthRequired (a
		// header-auth server whose token expired is parked the same way).
		level, action, summary := oauthAttentionState(input.LastError)
		return &contracts.HealthStatus{
			Level:      level,
			AdminState: StateEnabled,
			Summary:    summary,
			Detail:     input.LastError,
			Action:     action,
			Status:     StatusSignInRequired,
			Usable:     false,
			Actions:    []string{ActionLogin},
		}
	case "connecting", "idle":
		return &contracts.HealthStatus{
			Level:      LevelHealthy,
			AdminState: StateEnabled,
			Summary:    "Connecting...",
			Action:     ActionNone, // Will resolve on its own — not an attention item
			Status:     StatusConnecting,
			Usable:     false,
			Actions:    []string{},
		}
	}

	// 4b. Call-time OAuth requirement (MCP-2084). A server that connects
	// anonymously and lists tools fine, but whose tools/call returns
	// "authorization required", never sets OAuthRequired (no config OAuth) or a
	// connection LastError, so it would otherwise fall through to the healthy
	// branch below and look fully Ready. Surface a proactive amber Sign-in CTA
	// instead. Placed after the connection-state switch so genuine error/
	// disconnected/connecting states (which return above) always take priority.
	if input.CallTimeOAuthRequired || input.SignInURL != "" {
		return &contracts.HealthStatus{
			Level:      LevelDegraded,
			AdminState: StateEnabled,
			Summary:    "Sign-in required",
			Detail:     signInDetail(input),
			Action:     ActionLogin,
			Status:     StatusSignInRequired,
			Usable:     false,
			Actions:    []string{ActionLogin},
		}
	}

	// 5. OAuth state checks (only for servers that require OAuth)
	if input.OAuthRequired {
		// User explicitly logged out - needs re-authentication
		if input.UserLoggedOut {
			return loggedOutStatus()
		}

		// Spec 135 FR-009: a refresh found another authorization server.
		if input.RefreshState == RefreshStateFailed && isOAuthIssuerChanged(input.RefreshLastError) {
			action, status := ActionLogin, StatusSignInRequired
			if issuerChangedNeedsConfig(input.RefreshLastError) {
				action, status = ActionConfigure, StatusNeedsConfig
			}
			return &contracts.HealthStatus{
				Level:      LevelUnhealthy,
				AdminState: StateEnabled,
				Summary:    oauthIssuerChangedSummary,
				Detail:     input.RefreshLastError,
				Action:     action,
				Status:     status,
				Usable:     false,
				Actions:    []string{action},
			}
		}

		// Token expired
		if input.OAuthStatus == "expired" {
			// GH #1929: an expired token whose refresh is being retried after a
			// temporary failure (offline, provider 5xx) needs no sign-in — the
			// refresh succeeds once the network or provider is back. Offering
			// "Sign in" here sent operators through a browser login for an
			// outage. A refresh that failed for good (invalid_grant) is
			// RefreshStateFailed and keeps the sign-in action below.
			if input.HasRefreshToken && input.RefreshState == RefreshStateRetrying {
				return &contracts.HealthStatus{
					Level:      LevelDegraded,
					AdminState: StateEnabled,
					Summary:    "Token refresh pending",
					Detail: "The access token expired and refreshing it failed temporarily; MCPProxy retries automatically. " +
						formatRefreshRetryDetail(input.RefreshRetryCount, input.RefreshNextAttempt, input.RefreshLastError),
					Action:  ActionViewLogs,
					Status:  StatusConnecting,
					Usable:  false,
					Actions: []string{ActionViewLogs},
				}
			}
			return &contracts.HealthStatus{
				Level:      LevelUnhealthy,
				AdminState: StateEnabled,
				Summary:    "Token expired",
				Action:     ActionLogin,
				Status:     StatusSignInRequired,
				Usable:     false,
				Actions:    []string{ActionLogin},
			}
		}

		// OAuth error (but not expired)
		if input.OAuthStatus == "error" {
			return &contracts.HealthStatus{
				Level:      LevelUnhealthy,
				AdminState: StateEnabled,
				Summary:    "Authentication error",
				Detail:     input.LastError,
				Action:     ActionLogin,
				Status:     StatusSignInRequired,
				Usable:     false,
				Actions:    []string{ActionLogin},
			}
		}

		// Token expiring soon (only degraded if no refresh token for auto-refresh)
		if input.TokenExpiresAt != nil && !input.TokenExpiresAt.IsZero() {
			timeUntilExpiry := time.Until(*input.TokenExpiresAt)
			if timeUntilExpiry > 0 && timeUntilExpiry <= cfg.ExpiryWarningDuration {
				// If we have a refresh token, the system can auto-refresh - stay healthy
				if input.HasRefreshToken {
					// Token will be auto-refreshed, show healthy with tool count
					return &contracts.HealthStatus{
						Level:      LevelHealthy,
						AdminState: StateEnabled,
						Summary:    formatConnectedSummary(input.ToolCount),
						Action:     ActionNone,
						Status:     StatusReady,
						Usable:     true,
						Actions:    []string{},
					}
				}
				// No refresh token - user needs to re-authenticate soon. Still
				// `ready`/usable: the current token works, so this is a proactive
				// "Sign in" nudge, never an attention item (which keys on status,
				// not level) — the amber `level` is the badge/tray signal.
				// M-002: Include exact expiration time in Detail field
				return &contracts.HealthStatus{
					Level:      LevelDegraded,
					AdminState: StateEnabled,
					Summary:    formatExpiringTokenSummary(timeUntilExpiry),
					Detail:     fmt.Sprintf("Token expires at %s", input.TokenExpiresAt.Format(time.RFC3339)),
					Action:     ActionLogin,
					Status:     StatusReady,
					Usable:     true,
					Actions:    []string{ActionLogin},
				}
			}
		}

		// Token is not authenticated yet (none status)
		if input.OAuthStatus == "none" || input.OAuthStatus == "" {
			// Server requires OAuth but no token - needs login
			return &contracts.HealthStatus{
				Level:      LevelUnhealthy,
				AdminState: StateEnabled,
				Summary:    "Authentication required",
				Action:     ActionLogin,
				Status:     StatusSignInRequired,
				Usable:     false,
				Actions:    []string{ActionLogin},
			}
		}
	}

	// 6. Refresh state checks (Spec 023)
	// Check if refresh is in a degraded or failed state
	switch input.RefreshState {
	case RefreshStateRetrying:
		// Refresh failed but retrying - degraded status. Still `ready`/usable:
		// the connection is up on the current token, so this is not an
		// attention item — only View logs is offered, as a diagnostic, not a
		// blocking remedy.
		detail := formatRefreshRetryDetail(input.RefreshRetryCount, input.RefreshNextAttempt, input.RefreshLastError)
		return &contracts.HealthStatus{
			Level:      LevelDegraded,
			AdminState: StateEnabled,
			Summary:    "Token refresh pending",
			Detail:     detail,
			Action:     ActionViewLogs,
			Status:     StatusReady,
			Usable:     true,
			Actions:    []string{ActionViewLogs},
		}
	case RefreshStateFailed:
		// Refresh permanently failed - unhealthy status
		detail := "Re-authentication required"
		if input.RefreshLastError != "" {
			detail = fmt.Sprintf("Re-authentication required: %s", input.RefreshLastError)
		}
		return &contracts.HealthStatus{
			Level:      LevelUnhealthy,
			AdminState: StateEnabled,
			Summary:    "Refresh token expired",
			Detail:     detail,
			Action:     ActionLogin,
			Status:     StatusSignInRequired,
			Usable:     false,
			Actions:    []string{ActionLogin},
		}
	}

	// 7. Healthy state - connected with valid authentication (if required)
	return &contracts.HealthStatus{
		Level:      LevelHealthy,
		AdminState: StateEnabled,
		Summary:    formatConnectedSummary(input.ToolCount),
		Action:     ActionNone,
		Status:     StatusReady,
		Usable:     true,
		Actions:    []string{},
	}
}

// connectionErrorStatus derives the `status`/`usable`/`actions` triple from
// the final `action` a connection-state branch (error/disconnected) settled
// on, after its EditURL/OAuth overrides. Deriving from the final action
// (rather than re-testing the same conditions) keeps this in lockstep with
// whichever override wins when more than one applies.
//
// The default case is deliberately a safe fallback, not a silent acceptance
// of an unrecognized value: both call sites only ever pass ActionRestart
// (their own starting value), ActionEditURL, or ActionLogin, so today
// `default` means exactly "the generic restart-and-view-logs case" — pinned
// by TestConnectionErrorStatus below. It intentionally does not panic on an
// unexpected action, because this function runs on every health render for
// every server; failing loudly here would turn one bad caller into an outage
// for every server's health tile rather than one wrong-but-visible row.
func connectionErrorStatus(action string) (status string, usable bool, actions []string) {
	switch action {
	case ActionEditURL:
		return StatusNeedsConfig, false, []string{ActionEditURL}
	case ActionLogin:
		return StatusSignInRequired, false, []string{ActionLogin}
	default:
		return StatusError, false, []string{ActionRestart, ActionViewLogs}
	}
}

// loggedOutStatus is the health of an enabled OAuth server the user signed out.
func loggedOutStatus() *contracts.HealthStatus {
	return &contracts.HealthStatus{
		Level:      LevelUnhealthy,
		AdminState: StateEnabled,
		Summary:    "Logged out",
		Action:     ActionLogin,
		Status:     StatusSignInRequired,
		Usable:     false,
		Actions:    []string{ActionLogin},
	}
}

// quarantinedOAuthLoginState reports whether a quarantined server also needs
// OAuth sign-in (FR-010), and if so the level/summary/detail to report. It
// mirrors the OAuth-login signals the non-quarantined branches below use —
// the parked "pending auth" state (#1013), an OAuth-related error while
// connecting or disconnected, the call-time OAuth requirement (MCP-2084), an
// explicit UserLoggedOut, and OAuthStatus of "expired"/"error"/"none"/"" —
// because a quarantined server is still dialed under the scanner's
// inspection exemption (or was OAuth-configured and never signed in at all)
// and can hit any of them; these inputs are populated for quarantined
// servers the same way they are for enabled ones. It also mirrors section
// 4's "genuine connecting states always take priority" invariant: a
// connecting/idle server never returns needsLogin, even with a stale OAuth
// signal, so it is free to resolve on its own like the non-quarantined path.
func quarantinedOAuthLoginState(input HealthCalculatorInput, state string) (needsLogin bool, level, summary, detail string) {
	// Mirror section 4's "genuine connecting states always take priority"
	// invariant (calculator.go, the CallTimeOAuthRequired comment): a
	// quarantined server mid-dial resolves the connecting state on its own,
	// so a stale OAuthRequired/OAuthStatus pair must not pre-empt it with a
	// login CTA that may flap away moments later. Checked first, ahead of
	// every OAuth-login signal below.
	if state == "connecting" || state == "idle" {
		return false, "", "", ""
	}
	switch state {
	case "pending auth", "pending_auth":
		level, _, summary = oauthAttentionState(input.LastError)
		return true, level, summary, input.LastError
	case "error", "disconnected":
		// Mirror the non-quarantined "error"/"disconnected" branches
		// (calculator.go section 4), which apply the same isOAuthRelatedError
		// override to both states. Checked here, ahead of the OAuthStatus
		// fallback below, so a stale OAuthStatus (still "authenticated" while
		// the connection has already failed with an OAuth-shaped error) does
		// not mask the sign-in verdict.
		//
		// quarantinedAwaitingSignIn (not just `input.OAuthRequired &&
		// isOAuthRelatedError`) so autodetected OAuth (OAuthRequired=false)
		// gets the same verdict as configured OAuth when the error text
		// itself is an unambiguous login-required or reauth marker — the
		// same trust the non-quarantined oauthActionApplies gives those two
		// markers. It also keeps this branch's own "error"-state generic-match
		// exclusion (below), so a merely OAuth-shaped but non-specific string
		// in "error" state (e.g. mcp-go's "authentication strategies failed"
		// wrapper) still defers to the transport-fault branch, not just any
		// quarantined server whose LastError happens to mention OAuth.
		if quarantinedAwaitingSignIn(input) {
			level, _, summary = oauthAttentionState(input.LastError)
			return true, level, summary, input.LastError
		}
		// A genuine, non-OAuth-shaped transport fault (e.g. "dial tcp: ...
		// no route to host") must outrank a stale OAuthStatus below, exactly
		// like the non-quarantined "error"/"disconnected" branches, which
		// always return before OAuthStatus is ever consulted — a connection
		// error takes priority over any OAuth signal. Without this, a
		// quarantined server whose dial fails for a reason unrelated to
		// OAuth (a dead host, a missing binary) fell through to the
		// OAuthStatus checks and reported sign-in-required off a token
		// status that has nothing to do with the actual fault, instead of
		// the transport-fault branch CalculateHealth's own admin-state
		// section (`(state == "error" || state == "disconnected") &&
		// LastError != ""`) reports.
		//
		// Round-6 review finding: the round-5 fix above only closed this gap
		// when LastError is non-empty. The non-quarantined "error"/
		// "disconnected" branches (section 4) never consult OAuthStatus at
		// all while in those states, even with an empty LastError — being in
		// a connection-error state is itself the answer, full stop. Return
		// unconditionally so a quarantined server with a stale OAuthStatus
		// (e.g. "expired") and no LastError text does not fall through to the
		// generic OAuthStatus checks below and report a misleading
		// sign-in-required; it falls through to the (still healthy, absent an
		// actual LastError) "Quarantined for review" default instead, mirroring
		// the non-quarantined twin's refusal to consult OAuthStatus here.
		return false, "", "", ""
	}
	if input.CallTimeOAuthRequired || input.SignInURL != "" {
		return true, LevelDegraded, "Sign-in required", signInDetail(input)
	}
	// The signals above only fire while the connection state itself surfaces
	// an OAuth problem (parked pending-auth, an OAuth-shaped error string, or
	// a call-time 401). A quarantined server that is OAuth-configured but was
	// simply never signed in, logged out, or let its token expire/error never
	// reaches "error"/"pending auth" — the scanner's inspection-exempt dial
	// still succeeds at the transport level — so it fell through to the
	// generic "Quarantined for review" summary. Mirror the non-quarantined
	// OAuth-state checks (section 5 below) so the same inputs produce the
	// same sign-in verdict regardless of admin state.
	if input.OAuthRequired {
		if input.UserLoggedOut {
			return true, LevelUnhealthy, "Logged out", ""
		}
		switch input.OAuthStatus {
		case "expired":
			return true, LevelUnhealthy, "Token expired", ""
		case "error":
			return true, LevelUnhealthy, "Authentication error", input.LastError
		case "none", "":
			return true, LevelUnhealthy, "Authentication required", ""
		}
	}
	return false, "", "", ""
}

// formatConnectedSummary formats the summary for a healthy connected server.
func formatConnectedSummary(toolCount int) string {
	if toolCount == 0 {
		return "Connected"
	}
	if toolCount == 1 {
		return "Connected (1 tool)"
	}
	return fmt.Sprintf("Connected (%d tools)", toolCount)
}

// formatErrorSummary formats an error message for the summary field.
// It truncates long errors and makes them more user-friendly.
func formatErrorSummary(lastError string) string {
	if lastError == "" {
		return "Connection error"
	}

	// A launched command that exited (core.launcherExitError) is summarised by
	// its exit line alone: any output it printed follows "; its last output:" and
	// stays in detail, and its words must not pick a friendly message. The real
	// error wraps that line ("failed to launch local upstream: launcher
	// wait-for-url: the command exited (exit status 3) before http://... accepted
	// connections"), so the summary starts at the exit and stops before the URL
	// or the connect suffix. A command that printed nothing has no marker.
	if i := strings.Index(lastError, "the command exited"); i >= 0 {
		head := lastError[i:]
		for _, sep := range []string{"; its last output:", " before ", " while mcpproxy was connecting"} {
			if j := strings.Index(head, sep); j > 0 {
				head = head[:j]
			}
		}
		if len(head) > 50 {
			head = stringutil.UTF8Prefix(head, 47) + "..."
		}
		return head
	}

	// Common error patterns to friendly messages.
	// Order matters: more specific patterns must come before generic ones.
	// For example, "no such host" must be checked before "dial tcp" since
	// DNS errors often appear as "dial tcp: no such host".
	errorMappings := []struct {
		pattern  string
		friendly string
	}{
		// Specific patterns first
		{"no such host", "Host not found"},
		{"connection refused", "Connection refused"},
		{"actively refused", "Connection refused"},
		{"forcibly closed by the remote host", "Connection reset"},
		{"connection reset", "Connection reset"},
		{"timeout", "Connection timeout"},
		{"EOF", "Connection closed"},
		{"authentication failed", "Authentication failed"},
		{"unauthorized", "Unauthorized"},
		{"forbidden", "Access forbidden"},
		{"oauth", "OAuth error"},
		{"certificate", "Certificate error"},
		// Generic patterns last
		{"dial tcp", "Cannot connect"},
	}

	// Check for known patterns (in order)
	for _, mapping := range errorMappings {
		if stringutil.ContainsIgnoreCase(lastError, mapping.pattern) {
			return mapping.friendly
		}
	}

	// Truncate if too long (max 50 chars for summary)
	if len(lastError) > 50 {
		return stringutil.UTF8Prefix(lastError, 47) + "..."
	}
	return lastError
}

// formatExpiringTokenSummary formats the summary for an expiring token.
func formatExpiringTokenSummary(timeUntilExpiry time.Duration) string {
	if timeUntilExpiry < time.Minute {
		return "Token expiring now"
	}
	if timeUntilExpiry < time.Hour {
		minutes := int(timeUntilExpiry.Minutes())
		if minutes == 1 {
			return "Token expiring in 1m"
		}
		return fmt.Sprintf("Token expiring in %dm", minutes)
	}
	hours := int(timeUntilExpiry.Hours())
	if hours == 1 {
		return "Token expiring in 1h"
	}
	return fmt.Sprintf("Token expiring in %dh", hours)
}

// networkFailureState renders a network failure as temporary: amber, a
// "Reconnecting" summary naming the cause, and a detail saying that mcpproxy
// retries on its own, when the next attempt is due, and the last error.
func networkFailureState(cause string, input HealthCalculatorInput) (level, summary, detail string) {
	if cause == "" {
		cause = "Network unreachable"
	}
	summary = "Reconnecting: " + strings.ToLower(cause[:1]) + cause[1:]
	detail = "MCPProxy could not reach the server and retries automatically; it reconnects as soon as the network is back."
	if input.NextRetryAt != nil && !input.NextRetryAt.IsZero() {
		if until := time.Until(*input.NextRetryAt); until > 0 {
			detail += fmt.Sprintf(" Next scheduled attempt in about %s (%s).", formatRetryWait(until), input.NextRetryAt.Format(time.RFC3339))
		} else {
			detail += " Next attempt: at the next health check."
		}
	}
	if input.NetworkGaveUp {
		detail += " Regular retries stopped after repeated failures; it is probed every 30 minutes and reconnected at once when the network changes or comes back."
	}
	if input.LastError != "" {
		detail += " Last error: " + input.LastError
	}
	return LevelDegraded, summary, detail
}

// formatRetryWait renders a wait as whole seconds or minutes.
func formatRetryWait(d time.Duration) string {
	if d < time.Minute {
		return fmt.Sprintf("%ds", int(d.Round(time.Second)/time.Second))
	}
	return fmt.Sprintf("%dm", int(d.Round(time.Minute)/time.Minute))
}

// formatRefreshRetryDetail formats the detail message for a refresh retry state.
func formatRefreshRetryDetail(retryCount int, nextAttempt *time.Time, lastError string) string {
	var detail string

	// Start with retry count and next attempt time
	if nextAttempt != nil && !nextAttempt.IsZero() {
		detail = fmt.Sprintf("Refresh retry %d scheduled for %s", retryCount, nextAttempt.Format(time.RFC3339))
	} else {
		detail = fmt.Sprintf("Refresh retry %d pending", retryCount)
	}

	// Add last error if available
	if lastError != "" {
		// Truncate error if too long
		errorMsg := lastError
		if len(errorMsg) > 100 {
			errorMsg = stringutil.UTF8Prefix(errorMsg, 97) + "..."
		}
		detail = fmt.Sprintf("%s: %s", detail, errorMsg)
	}

	return detail
}

// isEndpointAddressError reports whether a connection failure is caused by the
// configured address itself rather than by a transient outage. DNS resolution
// failures, unsupported/absent schemes and unparseable URLs cannot be fixed by
// restarting the server — offering "Restart" for them sends the user in a loop
// (audit F11). "connection refused" is deliberately NOT in this set: the host
// resolved, so the address is plausibly right and the peer merely down.
//
// Callers MUST gate this behind HasEndpointURL: the same phrases appear in the
// output of a stdio server's own failed network calls, and a stdio server has
// no URL field to send the user to.
func isEndpointAddressError(err string) bool {
	if err == "" {
		return false
	}
	addressPatterns := []string{
		"no such host",
		"unsupported protocol scheme",
		"missing protocol scheme",
		"invalid url",
		"invalid uri",
		"first path segment in url",
	}
	for _, pattern := range addressPatterns {
		if stringutil.ContainsIgnoreCase(err, pattern) {
			return true
		}
	}
	return false
}

// IsConnectionFailure reports whether the error text says the server could not
// be reached. Such an error is never the server refusing a credential, whatever
// else its text mentions ("token" in the URL, "authentication strategies
// failed" around it).
func IsConnectionFailure(err string) bool {
	for _, pattern := range []string{
		"connection refused",
		"connection reset",
		"no such host",
		"network is unreachable",
		"dial tcp",
		"i/o timeout",
		"context deadline exceeded",
		"no route to host",
		// Windows wordings (GH #1929 CI)
		"actively refused",
		"forcibly closed by the remote host",
		"aborted by the software in your host machine",
		// The TLS session was never established: no credential was looked at.
		"x509:",
		"tls: ",
		"tls handshake",
	} {
		if stringutil.ContainsIgnoreCase(err, pattern) {
			return true
		}
	}
	return false
}

// isOAuthRelatedError checks if the error message indicates an OAuth issue.
// Connection errors take precedence — when a server is simply offline,
// the mcp-go client wraps the connection error inside "authentication strategies failed",
// which would incorrectly trigger OAuth-related detection.
func isOAuthRelatedError(err string) bool {
	if err == "" {
		return false
	}
	// Connection errors take precedence - these are NOT OAuth issues
	// even if the error message also contains OAuth-related text
	if IsConnectionFailure(err) {
		return false
	}
	// Check for common OAuth-related error patterns
	oauthPatterns := []string{
		"oauth",
		"authentication required",
		"authentication strategies failed",
		"unauthorized",
		"login required",
		"token expired",
		"invalid_grant",
		"access_denied",
	}
	for _, pattern := range oauthPatterns {
		if stringutil.ContainsIgnoreCase(err, pattern) {
			return true
		}
	}
	return false
}

// quarantinedAwaitingSignIn reports whether a quarantined server in the
// "error"/"disconnected" state is waiting on an OAuth sign-in: its last error
// is OAuth-related and either a first-time login-required error, a re-auth
// error (a previously-working stored token that broke), or (for configured
// OAuth) any other OAuth error outside the "error" state. In the "error" state a
// non-login, non-reauth OAuth match is left to the transport-fault branch,
// because mcp-go wraps transport failures in "authentication strategies
// failed" and the fault summary names the real cause.
//
// The Pending Auth state is deliberately NOT handled here: the only caller,
// quarantinedOAuthLoginState, resolves "pending auth"/"pending_auth" in its own
// preceding switch case, so this helper never sees it.
//
// Login-required and re-auth markers are both checked without gating on
// OAuthRequired or state: OAuthRequired is deliberately false for autodetected
// OAuth (see the comment at the call site), and the marker text itself (e.g.
// "re-login available", "server error with stored token") is specific enough
// to trust on its own, exactly like the login markers. Without this, a
// quarantined server with autodetected OAuth whose stored token broke fell
// through to the default healthy/"Quarantined for review", hiding a broken
// token behind a green health level.
func quarantinedAwaitingSignIn(input HealthCalculatorInput) bool {
	state := strings.ToLower(input.State)
	if !isOAuthRelatedError(input.LastError) {
		return false
	}
	if isOAuthLoginRequiredError(input.LastError) {
		return true
	}
	if isOAuthReauthError(input.LastError) {
		return true
	}
	return input.OAuthRequired && state != "error"
}

// oauthAttentionState maps an OAuth-related error into the health level, action,
// and summary the user should see. A first-time sign-in (ErrOAuthPending) is an
// expected setup step, so it surfaces as degraded/amber with "Sign-in required".
// A previously-working token that broke (re-auth) stays unhealthy/red because it
// is a regression from a working state. Both suggest the login action. MCP-1820.
//
// Callers MUST gate this behind isOAuthRelatedError so genuine connection
// failures (which mcp-go wraps in "authentication strategies failed" noise) are
// not downgraded to amber.
func oauthAttentionState(lastError string) (level, action, summary string) {
	if isOAuthIssuerChanged(lastError) {
		return LevelUnhealthy, ActionLogin, oauthIssuerChangedSummary
	}
	// Only a first-time deferred sign-in (ErrOAuthPending) is amber. Re-auth and
	// every other genuine OAuth error (revoked token, invalid_grant, …) stays red
	// because the server was — or should have been — working.
	if isOAuthLoginRequiredError(lastError) {
		return LevelDegraded, ActionLogin, "Sign-in required"
	}
	return LevelUnhealthy, ActionLogin, "Authentication required"
}

// isOAuthLoginRequiredError reports whether an OAuth-related error is a
// first-time deferred sign-in (ErrOAuthPending). The user has never signed in,
// so it is an expected setup step (amber) rather than a broken state (red).
// Re-auth ("stored token broke") is explicitly excluded so it stays red. The
// markers mirror diagnostics.classifyOAuth's login backstops. MCP-1820.
func isOAuthLoginRequiredError(err string) bool {
	if isOAuthReauthError(err) {
		return false
	}
	loginPatterns := []string{
		"oauth authentication required",
		"login available",
		"mcpproxy auth login",
	}
	for _, pattern := range loginPatterns {
		if stringutil.ContainsIgnoreCase(err, pattern) {
			return true
		}
	}
	return false
}

// isOAuthReauthError reports whether an OAuth-related error indicates that a
// previously-working stored token broke and must be refreshed by signing in
// again (as opposed to a first-time sign-in). Matched against the ErrOAuthPending
// "stored token" / "re-login available" message text. MCP-1820.
func isOAuthReauthError(err string) bool {
	reauthPatterns := []string{
		"re-login available",
		"re-authentication required",
		"server error with stored token",
		"stored token may be invalid",
	}
	for _, pattern := range reauthPatterns {
		if stringutil.ContainsIgnoreCase(err, pattern) {
			return true
		}
	}
	return false
}

// oauthActionApplies reports whether an enabled (non-quarantined) server's
// "error"/"disconnected" last error should surface the OAuth Login CTA
// instead of the generic Restart. Configured OAuth (OAuthRequired) trusts any
// OAuth-related error, matching the pre-existing behaviour. Autodetected
// OAuth (OAuthRequired=false) additionally trusts the two specific,
// unambiguous markers — first-time login-required and re-auth (a
// previously-working stored token that broke) — mirroring
// quarantinedAwaitingSignIn's rationale: OAuthRequired is deliberately false
// for autodetected OAuth, and the marker text itself (e.g. "re-login
// available", "server error with stored token") is specific enough to trust
// on its own. A looser generic OAuth-related match (e.g. mcp-go's
// "authentication strategies failed" transport-fault wrapper) is NOT
// promoted without OAuthRequired, since that generic text can also mean an
// unrelated transport failure — see isOAuthRelatedError's own connection
// exclusions.
//
// Without this, diagnostics.classifyOAuth (which has no OAuthRequired hint
// at all) still assigned MCPX_OAUTH_REAUTH_REQUIRED / MCPX_OAUTH_LOGIN_REQUIRED
// from the same error text, so the Web UI's ServerCard showed a Login button
// (driven by the diagnostic code) alongside a Restart button (driven by
// health.action) at once, with the explanatory error alert suppressed
// because a Login CTA was present.
func oauthActionApplies(input HealthCalculatorInput) bool {
	// isOAuthRelatedError is the general gate: it excludes connection-fault
	// text (e.g. mcp-go's "authentication strategies failed" wrapper around a
	// plain "dial tcp ... connection refused") BEFORE the OAuth patterns are
	// checked. Both branches below rely on that exclusion having already run,
	// exactly like quarantinedAwaitingSignIn.
	if !isOAuthRelatedError(input.LastError) {
		return false
	}
	if input.OAuthRequired {
		return true
	}
	return isOAuthLoginRequiredError(input.LastError) || isOAuthReauthError(input.LastError)
}

// ExtractMissingSecret extracts the secret name from an error message if the error
// indicates a missing secret reference (e.g., unresolved environment variable).
// Returns the secret name or empty string if the error is not about missing secrets.
func ExtractMissingSecret(lastError string) string {
	if lastError == "" {
		return ""
	}

	// Pattern: "unresolved secret reference ${keyring:NAME} in Headers[...]"
	// (core.UnresolvedSecretError, release QA F9): the connection was refused
	// before any request, for any secret type.
	const unresolvedPrefix = "unresolved secret reference ${"
	if idx := findSubstring(lastError, unresolvedPrefix); idx >= 0 {
		start := idx + len(unresolvedPrefix)
		if end := findChar(lastError[start:], '}'); end > 0 {
			ref := lastError[start : start+end]
			if colon := findChar(ref, ':'); colon >= 0 && colon+1 < len(ref) {
				return ref[colon+1:]
			}
		}
	}

	// Pattern: "environment variable VARNAME not found or empty"
	const prefix = "environment variable "
	const suffix = " not found or empty"
	if idx := findSubstring(lastError, prefix); idx >= 0 {
		start := idx + len(prefix)
		if endIdx := findSubstring(lastError[start:], suffix); endIdx > 0 {
			return lastError[start : start+endIdx]
		}
	}

	// Pattern: "${env:VARNAME}" unresolved
	const envPrefix = "${env:"
	if idx := findSubstring(lastError, envPrefix); idx >= 0 {
		start := idx + len(envPrefix)
		if endIdx := findChar(lastError[start:], '}'); endIdx > 0 {
			return lastError[start : start+endIdx]
		}
	}

	return ""
}

// oauthTokenUndecryptableSummary is the health summary of a server whose
// stored OAuth row cannot be decrypted (Spec 123).
const oauthTokenUndecryptableSummary = "Stored sign-in cannot be decrypted"

// oauthMetadataRefusedSummary is the health summary of a server whose
// authorization server metadata was refused.
const oauthMetadataRefusedSummary = "Authorization server metadata refused"

// isOAuthMetadataRefusal reports whether lastError is a
// MCPX_OAUTH_METADATA_ISSUER_MISMATCH refusal (the producer's own sentence, so
// a text that only mentions the code is not taken for one).
func isOAuthMetadataRefusal(lastError string) bool {
	return strings.Contains(lastError, "MCPX_OAUTH_METADATA_ISSUER_MISMATCH: the authorization server metadata could not be confirmed")
}

// oauthIssuerChangedSummary is the health summary of a server that names
// another authorization server than its stored sign-in belongs to.
const oauthIssuerChangedSummary = "Authorization server changed"

// isOAuthIssuerChanged reports whether text is a MCPX_OAUTH_ISSUER_CHANGED
// refusal.
func isOAuthIssuerChanged(text string) bool {
	return strings.Contains(text, diagnostics.OAuthIssuerChangedText)
}

// issuerChangedNeedsConfig reports whether that refusal is about a configured
// client credential (oauth.IssuerChangedError.ConfiguredSecret).
func issuerChangedNeedsConfig(text string) bool {
	return isOAuthIssuerChanged(text) && strings.Contains(text, "The configured client credentials belong to")
}

// IsOAuthTokenUndecryptable reports whether hs is the undecryptable-row outcome.
func IsOAuthTokenUndecryptable(hs *contracts.HealthStatus) bool {
	return hs != nil && hs.Summary == oauthTokenUndecryptableSummary
}

// oauthTokenUndecryptableMarker starts the detail sentence the OAuth layer
// writes for an undecryptable row (oauth.TokenUndecryptableError).
const oauthTokenUndecryptableMarker = "stored OAuth token cannot be decrypted:"

// ExtractOAuthTokenUndecryptable returns the "stored OAuth token cannot be
// decrypted: <reason>" sentence from a connection error, or "" when the error
// is about something else. The sentence ends at the first ';' or newline (the
// producer appends the ways out after it).
func ExtractOAuthTokenUndecryptable(lastError string) string {
	i := strings.Index(lastError, oauthTokenUndecryptableMarker)
	if i < 0 {
		return ""
	}
	detail := lastError[i:]
	if j := strings.IndexAny(detail, ";\n"); j >= 0 {
		detail = detail[:j]
	}
	return strings.TrimSpace(detail)
}

// ExtractOAuthConfigError extracts an OAuth configuration error from the error message.
// Returns the config error description or empty string if not an OAuth config issue.
func ExtractOAuthConfigError(lastError string) string {
	if lastError == "" {
		return ""
	}

	// OAuth config issues typically mention "resource" parameter or config validation
	configPatterns := []string{
		"requires 'resource' parameter",
		"missing client_id",
		"oauth config validation failed",
		"invalid oauth configuration",
	}

	for _, pattern := range configPatterns {
		if stringutil.ContainsIgnoreCase(lastError, pattern) {
			return lastError
		}
	}

	return ""
}

// findSubstring returns the index of substr in s, or -1 if not found.
func findSubstring(s, substr string) int {
	for i := 0; i <= len(s)-len(substr); i++ {
		if s[i:i+len(substr)] == substr {
			return i
		}
	}
	return -1
}

// findChar returns the index of ch in s, or -1 if not found.
func findChar(s string, ch byte) int {
	for i := 0; i < len(s); i++ {
		if s[i] == ch {
			return i
		}
	}
	return -1
}

// pluralAttempts renders the attempt count for the retry-stopped detail line.
func pluralAttempts(n int) string {
	if n == 1 {
		return "1 attempt"
	}
	return fmt.Sprintf("%d attempts", n)
}

// signInDetail explains a call-time sign-in: the server's own message for a
// URL sign-in (the URL itself is HealthStatus.SignInURL, kept out of this
// free text so the message cannot pose as it).
func signInDetail(input HealthCalculatorInput) string {
	// The message goes with the URL: only where withSignInURL attaches it,
	// so ForScopedCaller, which keys on the URL, also drops the message.
	if msg := strings.TrimSpace(input.SignInMessage); msg != "" && input.SignInURL != "" && input.Connected && !input.CallTimeOAuthRequired {
		return msg
	}
	return genericSignInDetail
}

const genericSignInDetail = "This server requires sign-in before its tools can be called."

// serviceWaitSummaryPrefix starts the summary of a server held for a service
// (rule 3c); the service's name follows it.
const serviceWaitSummaryPrefix = "Waiting for service "

// scopedServiceWaitSummary is what a scoped caller reads in its place.
const scopedServiceWaitSummary = "Waiting for a service"

// WithoutSignIn drops a URL sign-in's page and the server's own message about
// it (which may hold a link too): they are for the user's surfaces only, so
// the copy says the generic sign-in text instead. Health without one is
// returned as is; h is never changed in place (it is shared with other
// callers).
func WithoutSignIn(h *contracts.HealthStatus) *contracts.HealthStatus {
	if h == nil || h.SignInURL == "" {
		return h
	}
	c := *h
	c.SignInURL = ""
	c.Detail = genericSignInDetail
	return &c
}

// ForScopedCaller is the health an agent token may see: WithoutSignIn, and
// no service name. Services are administrator-only config, and the summary
// and detail of a server held for one name it and the services it waits for
// in turn, so the copy says only that the server waits for a service. Level
// and status stay. h is never changed in place.
func ForScopedCaller(h *contracts.HealthStatus) *contracts.HealthStatus {
	h = WithoutSignIn(h)
	if h == nil || !strings.HasPrefix(h.Summary, serviceWaitSummaryPrefix) {
		return h
	}
	c := *h
	c.Summary = scopedServiceWaitSummary
	c.Detail = ""
	return &c
}
