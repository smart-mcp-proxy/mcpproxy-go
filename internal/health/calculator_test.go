package health

import (
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/oauth"
)

func TestCalculateHealth_DisabledServer(t *testing.T) {
	input := HealthCalculatorInput{
		Name:    "test-server",
		Enabled: false,
	}

	result := CalculateHealth(input, nil)

	assert.Equal(t, LevelHealthy, result.Level)
	assert.Equal(t, StateDisabled, result.AdminState)
	assert.Equal(t, "Disabled", result.Summary)
	assert.Equal(t, ActionEnable, result.Action)
}

func TestCalculateHealth_QuarantinedServer(t *testing.T) {
	input := HealthCalculatorInput{
		Name:        "test-server",
		Enabled:     true,
		Quarantined: true,
	}

	result := CalculateHealth(input, nil)

	assert.Equal(t, LevelHealthy, result.Level)
	assert.Equal(t, StateQuarantined, result.AdminState)
	assert.Equal(t, "Quarantined for review", result.Summary)
	assert.Equal(t, ActionApprove, result.Action)
}

// TestCalculateHealth_Sleeping is Spec 144 FR-025: a sleeping server is
// healthy, `sleeping`, usable and has no action; disabled and quarantined
// still win over sleeping; and a server that is not sleeping keeps its error.
func TestCalculateHealth_Sleeping(t *testing.T) {
	t.Run("sleeping is healthy, sleeping, usable, with no action", func(t *testing.T) {
		// Deliberately carries the disconnected state and an error: the stop
		// leaves both behind, and neither may leak into the result.
		result := CalculateHealth(HealthCalculatorInput{
			Name:      "sleepy",
			Enabled:   true,
			Sleeping:  true,
			State:     "error",
			LastError: "connection refused",
		}, nil)

		assert.Equal(t, LevelHealthy, result.Level)
		assert.Equal(t, StateEnabled, result.AdminState)
		assert.Equal(t, StatusSleeping, result.Status)
		assert.Equal(t, "Sleeping — starts on the next call", result.Summary)
		assert.Equal(t, ActionNone, result.Action)
		assert.NotNil(t, result.Actions)
		assert.Empty(t, result.Actions)
		assert.True(t, result.Usable)
	})

	t.Run("a failed wake is reported as a failure, not as sleeping", func(t *testing.T) {
		result := CalculateHealth(HealthCalculatorInput{
			Name:       "sleepy",
			Enabled:    true,
			Sleeping:   true,
			State:      "error",
			LastError:  "connection refused",
			RetryCount: 1,
		}, nil)

		assert.NotEqual(t, StatusSleeping, result.Status, "a failed wake must not read as sleeping")
		assert.NotEqual(t, LevelHealthy, result.Level, "a failed wake is unhealthy")
		assert.NotEqual(t, ActionNone, result.Action, "a failed wake offers a remedy")
	})

	t.Run("disabled wins over sleeping", func(t *testing.T) {
		result := CalculateHealth(HealthCalculatorInput{
			Name:     "sleepy",
			Enabled:  false,
			Sleeping: true,
		}, nil)

		assert.Equal(t, StateDisabled, result.AdminState)
		assert.Equal(t, StatusDisabled, result.Status)
	})

	t.Run("quarantined wins over sleeping", func(t *testing.T) {
		result := CalculateHealth(HealthCalculatorInput{
			Name:        "sleepy",
			Enabled:     true,
			Quarantined: true,
			Sleeping:    true,
		}, nil)

		assert.Equal(t, StateQuarantined, result.AdminState)
		assert.Equal(t, StatusNeedsReview, result.Status)
	})

	t.Run("a non-sleeping error is still an error", func(t *testing.T) {
		result := CalculateHealth(HealthCalculatorInput{
			Name:      "broken",
			Enabled:   true,
			State:     "error",
			LastError: "connection refused",
		}, nil)

		assert.Equal(t, LevelUnhealthy, result.Level)
		assert.Equal(t, StatusError, result.Status)
	})
}

func TestCalculateHealth_ErrorState(t *testing.T) {
	input := HealthCalculatorInput{
		Name:      "test-server",
		Enabled:   true,
		State:     "error",
		LastError: "connection refused",
	}

	result := CalculateHealth(input, nil)

	assert.Equal(t, LevelUnhealthy, result.Level)
	assert.Equal(t, StateEnabled, result.AdminState)
	assert.Equal(t, "Connection refused", result.Summary)
	assert.Equal(t, ActionRestart, result.Action)
}

func TestCalculateHealth_DisconnectedState(t *testing.T) {
	input := HealthCalculatorInput{
		Name:           "test-server",
		Enabled:        true,
		State:          "disconnected",
		LastError:      "no such host",
		HasEndpointURL: true,
	}

	result := CalculateHealth(input, nil)

	assert.Equal(t, LevelUnhealthy, result.Level)
	assert.Equal(t, StateEnabled, result.AdminState)
	assert.Equal(t, "Host not found", result.Summary)
	assert.Equal(t, ActionEditURL, result.Action,
		"A name that does not resolve is an address problem, not a restartable outage (audit F11)")
}

func TestCalculateHealth_ConnectingState(t *testing.T) {
	input := HealthCalculatorInput{
		Name:    "test-server",
		Enabled: true,
		State:   "connecting",
	}

	result := CalculateHealth(input, nil)

	assert.Equal(t, LevelHealthy, result.Level, "connecting is a normal transient state, not degraded")
	assert.Equal(t, StateEnabled, result.AdminState)
	assert.Equal(t, "Connecting...", result.Summary)
	assert.Equal(t, ActionNone, result.Action)
}

func TestCalculateHealth_IdleState(t *testing.T) {
	input := HealthCalculatorInput{
		Name:    "test-server",
		Enabled: true,
		State:   "idle",
	}

	result := CalculateHealth(input, nil)

	assert.Equal(t, LevelHealthy, result.Level, "idle is a normal transient state, not degraded")
	assert.Equal(t, StateEnabled, result.AdminState)
	assert.Equal(t, "Connecting...", result.Summary)
	assert.Equal(t, ActionNone, result.Action)
}

func TestCalculateHealth_HealthyConnected(t *testing.T) {
	input := HealthCalculatorInput{
		Name:      "test-server",
		Enabled:   true,
		State:     "connected",
		Connected: true,
		ToolCount: 5,
	}

	result := CalculateHealth(input, nil)

	assert.Equal(t, LevelHealthy, result.Level)
	assert.Equal(t, StateEnabled, result.AdminState)
	assert.Equal(t, "Connected (5 tools)", result.Summary)
	assert.Equal(t, ActionNone, result.Action)
}

func TestCalculateHealth_HealthyConnectedSingleTool(t *testing.T) {
	input := HealthCalculatorInput{
		Name:      "test-server",
		Enabled:   true,
		State:     "connected",
		Connected: true,
		ToolCount: 1,
	}

	result := CalculateHealth(input, nil)

	assert.Equal(t, "Connected (1 tool)", result.Summary)
}

func TestCalculateHealth_HealthyConnectedNoTools(t *testing.T) {
	input := HealthCalculatorInput{
		Name:      "test-server",
		Enabled:   true,
		State:     "connected",
		Connected: true,
		ToolCount: 0,
	}

	result := CalculateHealth(input, nil)

	assert.Equal(t, "Connected", result.Summary)
}

func TestCalculateHealth_OAuthExpired(t *testing.T) {
	input := HealthCalculatorInput{
		Name:          "test-server",
		Enabled:       true,
		State:         "connected",
		Connected:     true,
		OAuthRequired: true,
		OAuthStatus:   "expired",
	}

	result := CalculateHealth(input, nil)

	assert.Equal(t, LevelUnhealthy, result.Level)
	assert.Equal(t, StateEnabled, result.AdminState)
	assert.Equal(t, "Token expired", result.Summary)
	assert.Equal(t, ActionLogin, result.Action)
}

func TestCalculateHealth_OAuthError(t *testing.T) {
	input := HealthCalculatorInput{
		Name:          "test-server",
		Enabled:       true,
		State:         "connected",
		OAuthRequired: true,
		OAuthStatus:   "error",
		LastError:     "invalid_grant",
	}

	result := CalculateHealth(input, nil)

	assert.Equal(t, LevelUnhealthy, result.Level)
	assert.Equal(t, "Authentication error", result.Summary)
	assert.Equal(t, ActionLogin, result.Action)
}

func TestCalculateHealth_OAuthNone(t *testing.T) {
	input := HealthCalculatorInput{
		Name:          "test-server",
		Enabled:       true,
		State:         "connected",
		OAuthRequired: true,
		OAuthStatus:   "none",
	}

	result := CalculateHealth(input, nil)

	assert.Equal(t, LevelUnhealthy, result.Level)
	assert.Equal(t, "Authentication required", result.Summary)
	assert.Equal(t, ActionLogin, result.Action)
}

// TestCalculateHealth_OAuthLoginRequired verifies that a server awaiting a
// first-time OAuth sign-in (ErrOAuthPending deferred for tray/CLI) is reported
// as degraded/amber with a login action — NOT unhealthy/red (MCP-1820).
func TestCalculateHealth_OAuthLoginRequired(t *testing.T) {
	loginErrors := []string{
		"OAuth authentication required for slack - use 'mcpproxy auth login --server=slack' or tray menu",
		"OAuth authentication required for github: login available via Web UI, system tray menu, or 'mcpproxy auth login' CLI command",
	}
	for _, state := range []string{"error", "disconnected"} {
		for _, lastErr := range loginErrors {
			input := HealthCalculatorInput{
				Name:          "test-server",
				Enabled:       true,
				State:         state,
				OAuthRequired: true,
				LastError:     lastErr,
			}
			result := CalculateHealth(input, nil)
			assert.Equal(t, LevelDegraded, result.Level, "state=%s err=%q", state, lastErr)
			assert.Equal(t, "Sign-in required", result.Summary, "state=%s err=%q", state, lastErr)
			assert.Equal(t, ActionLogin, result.Action, "state=%s err=%q", state, lastErr)
		}
	}
}

// TestCalculateHealth_PendingAuthParked verifies that a server parked in
// PendingAuth (the client stopped redialing until a human signs in, #1013) is an
// attention item with a Sign-in CTA — not a silently healthy server. The state
// string arrives as ConnectionState.String() ("Pending Auth"), possibly
// lowercased by the supervisor's stateview.
func TestCalculateHealth_PendingAuthParked(t *testing.T) {
	loginErr := "OAuth authentication required for github: login available via Web UI, system tray menu, or 'mcpproxy auth login' CLI command"

	for _, state := range []string{"Pending Auth", "pending auth", "pending_auth"} {
		// First-time sign-in: amber, actionable.
		result := CalculateHealth(HealthCalculatorInput{
			Name:      "test-server",
			Enabled:   true,
			State:     state,
			LastError: loginErr,
		}, nil)
		assert.Equal(t, LevelDegraded, result.Level, "state=%s", state)
		assert.Equal(t, "Sign-in required", result.Summary, "state=%s", state)
		assert.Equal(t, ActionLogin, result.Action, "state=%s", state)

		// A broken stored token stays red.
		reauth := CalculateHealth(HealthCalculatorInput{
			Name:      "test-server",
			Enabled:   true,
			State:     state,
			LastError: "OAuth authentication required for slack: server error with stored token - re-login available via Web UI",
		}, nil)
		assert.Equal(t, LevelUnhealthy, reauth.Level, "state=%s", state)
		assert.Equal(t, ActionLogin, reauth.Action, "state=%s", state)
	}
}

// TestCalculateHealth_OAuthReauthRequired verifies that a server whose stored
// token broke (re-auth needed) stays unhealthy/red with a login action — it was
// working before, so this is a regression the user should treat as red (MCP-1820).
func TestCalculateHealth_OAuthReauthRequired(t *testing.T) {
	reauthErr := "OAuth authentication required for slack: server error with stored token - re-login available via Web UI, system tray menu, or 'mcpproxy auth login' CLI command"
	for _, state := range []string{"error", "disconnected"} {
		input := HealthCalculatorInput{
			Name:          "test-server",
			Enabled:       true,
			State:         state,
			OAuthRequired: true,
			LastError:     reauthErr,
		}
		result := CalculateHealth(input, nil)
		assert.Equal(t, LevelUnhealthy, result.Level, "state=%s", state)
		assert.Equal(t, ActionLogin, result.Action, "state=%s", state)
	}
}

// TestCalculateHealth_CallTimeOAuthRequired verifies the MCP-2084 path: a server
// that connects anonymously and lists tools fine, but whose tool calls fail with
// "authorization required", must surface a proactive Sign-in CTA instead of
// looking fully healthy. The signal is CallTimeOAuthRequired (set by the managed
// client on a call-time 401), NOT the config-derived OAuthRequired flag.
func TestCalculateHealth_CallTimeOAuthRequired(t *testing.T) {
	input := HealthCalculatorInput{
		Name:                  "com.googleapis.sqladmin/mcp",
		Enabled:               true,
		State:                 "ready",
		Connected:             true,
		ToolCount:             15,
		OAuthRequired:         false, // no config OAuth — connected anonymously
		CallTimeOAuthRequired: true,  // but a tool call returned "authorization required"
	}

	result := CalculateHealth(input, nil)

	assert.Equal(t, LevelDegraded, result.Level)
	assert.Equal(t, StateEnabled, result.AdminState)
	assert.Equal(t, "Sign-in required", result.Summary)
	assert.Equal(t, ActionLogin, result.Action)
}

// TestCalculateHealth_CallTimeOAuthRequired_NotOverridingErrors verifies the
// call-time flag does not mask a genuine connection error: error/disconnected
// states short-circuit earlier, so the flag only applies to connected servers.
func TestCalculateHealth_CallTimeOAuthRequired_NotOverridingErrors(t *testing.T) {
	input := HealthCalculatorInput{
		Name:                  "test-server",
		Enabled:               true,
		State:                 "error",
		LastError:             "dial tcp: connection refused",
		CallTimeOAuthRequired: true,
	}

	result := CalculateHealth(input, nil)

	// Connection error wins — not downgraded to a sign-in prompt.
	assert.Equal(t, LevelUnhealthy, result.Level)
	assert.Equal(t, ActionRestart, result.Action)
}

func TestCalculateHealth_UserLoggedOut(t *testing.T) {
	input := HealthCalculatorInput{
		Name:          "test-server",
		Enabled:       true,
		State:         "connected",
		OAuthRequired: true,
		OAuthStatus:   "authenticated",
		UserLoggedOut: true,
	}

	result := CalculateHealth(input, nil)

	assert.Equal(t, LevelUnhealthy, result.Level)
	assert.Equal(t, "Logged out", result.Summary)
	assert.Equal(t, ActionLogin, result.Action)
}

func TestCalculateHealth_TokenExpiringSoonNoRefresh(t *testing.T) {
	expiresAt := time.Now().Add(30 * time.Minute)
	input := HealthCalculatorInput{
		Name:            "test-server",
		Enabled:         true,
		State:           "connected",
		Connected:       true,
		OAuthRequired:   true,
		OAuthStatus:     "authenticated",
		TokenExpiresAt:  &expiresAt,
		HasRefreshToken: false,
		ToolCount:       5,
	}

	result := CalculateHealth(input, nil)

	assert.Equal(t, LevelDegraded, result.Level)
	assert.Equal(t, StateEnabled, result.AdminState)
	assert.Contains(t, result.Summary, "Token expiring")
	assert.Equal(t, ActionLogin, result.Action)
}

// T039a: Test that token with working auto-refresh returns healthy (FR-016)
func TestCalculateHealth_TokenExpiringSoonWithRefresh(t *testing.T) {
	expiresAt := time.Now().Add(30 * time.Minute)
	input := HealthCalculatorInput{
		Name:            "test-server",
		Enabled:         true,
		State:           "connected",
		Connected:       true,
		OAuthRequired:   true,
		OAuthStatus:     "authenticated",
		TokenExpiresAt:  &expiresAt,
		HasRefreshToken: true, // Has refresh token - will auto-refresh
		ToolCount:       5,
	}

	result := CalculateHealth(input, nil)

	// FR-016: Token with working auto-refresh should return healthy
	assert.Equal(t, LevelHealthy, result.Level, "Server with refresh token should be healthy")
	assert.Equal(t, StateEnabled, result.AdminState)
	assert.Equal(t, "Connected (5 tools)", result.Summary)
	assert.Equal(t, ActionNone, result.Action, "No action needed when auto-refresh is available")
}

func TestCalculateHealth_TokenNotExpiringSoon(t *testing.T) {
	expiresAt := time.Now().Add(2 * time.Hour) // More than 1 hour
	input := HealthCalculatorInput{
		Name:            "test-server",
		Enabled:         true,
		State:           "connected",
		Connected:       true,
		OAuthRequired:   true,
		OAuthStatus:     "authenticated",
		TokenExpiresAt:  &expiresAt,
		HasRefreshToken: false,
		ToolCount:       5,
	}

	result := CalculateHealth(input, nil)

	assert.Equal(t, LevelHealthy, result.Level)
	assert.Equal(t, "Connected (5 tools)", result.Summary)
	assert.Equal(t, ActionNone, result.Action)
}

func TestCalculateHealth_CustomExpiryWarningDuration(t *testing.T) {
	expiresAt := time.Now().Add(45 * time.Minute)
	cfg := &HealthCalculatorConfig{
		ExpiryWarningDuration: 30 * time.Minute, // Shorter than default 1 hour
	}
	input := HealthCalculatorInput{
		Name:            "test-server",
		Enabled:         true,
		State:           "connected",
		Connected:       true,
		OAuthRequired:   true,
		OAuthStatus:     "authenticated",
		TokenExpiresAt:  &expiresAt,
		HasRefreshToken: false,
		ToolCount:       5,
	}

	result := CalculateHealth(input, cfg)

	// 45 minutes is beyond the 30-minute warning threshold
	assert.Equal(t, LevelHealthy, result.Level)
}

func TestCalculateHealth_ErrorSummaryTruncation(t *testing.T) {
	longError := "This is a very long error message that exceeds the maximum length allowed for the summary field and should be truncated"
	input := HealthCalculatorInput{
		Name:      "test-server",
		Enabled:   true,
		State:     "error",
		LastError: longError,
	}

	result := CalculateHealth(input, nil)

	assert.LessOrEqual(t, len(result.Summary), 50)
	assert.True(t, len(result.Detail) > len(result.Summary))
}

func TestFormatExpiringTokenSummary(t *testing.T) {
	tests := []struct {
		duration time.Duration
		expected string
	}{
		{30 * time.Second, "Token expiring now"},
		{5 * time.Minute, "Token expiring in 5m"},
		{1 * time.Minute, "Token expiring in 1m"},
		{45 * time.Minute, "Token expiring in 45m"},
		{1 * time.Hour, "Token expiring in 1h"},
		{2 * time.Hour, "Token expiring in 2h"},
	}

	for _, tt := range tests {
		t.Run(tt.expected, func(t *testing.T) {
			result := formatExpiringTokenSummary(tt.duration)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestFormatConnectedSummary(t *testing.T) {
	assert.Equal(t, "Connected", formatConnectedSummary(0))
	assert.Equal(t, "Connected (1 tool)", formatConnectedSummary(1))
	assert.Equal(t, "Connected (5 tools)", formatConnectedSummary(5))
	assert.Equal(t, "Connected (100 tools)", formatConnectedSummary(100))
}

func TestFormatErrorSummary(t *testing.T) {
	tests := []struct {
		error    string
		expected string
	}{
		{"", "Connection error"},
		{"connection refused", "Connection refused"},
		{"dial tcp: no such host", "Host not found"},
		{"connection reset by peer", "Connection reset"},
		{"context deadline exceeded (timeout)", "Connection timeout"},
		{"unexpected EOF", "Connection closed"},
		{"oauth: invalid_grant", "OAuth error"},
		{"x509: certificate signed by unknown authority", "Certificate error"},
		{"dial tcp 127.0.0.1:8080", "Cannot connect"},
	}

	for _, tt := range tests {
		t.Run(tt.error, func(t *testing.T) {
			result := formatErrorSummary(tt.error)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestDefaultHealthConfig(t *testing.T) {
	cfg := DefaultHealthConfig()

	assert.NotNil(t, cfg)
	assert.Equal(t, time.Hour, cfg.ExpiryWarningDuration)
}

// I-002: Test FR-004 - All health status responses must include non-empty summary
func TestCalculateHealth_AlwaysIncludesSummary(t *testing.T) {
	expiresAt := time.Now().Add(30 * time.Minute)

	testCases := []struct {
		name  string
		input HealthCalculatorInput
	}{
		{"disabled server", HealthCalculatorInput{Name: "test", Enabled: false}},
		{"quarantined server", HealthCalculatorInput{Name: "test", Enabled: true, Quarantined: true}},
		{"sleeping server", HealthCalculatorInput{Name: "test", Enabled: true, Sleeping: true}},
		{"error state", HealthCalculatorInput{Name: "test", Enabled: true, State: "error", LastError: "connection refused"}},
		{"error state no message", HealthCalculatorInput{Name: "test", Enabled: true, State: "error", LastError: ""}},
		{"disconnected state", HealthCalculatorInput{Name: "test", Enabled: true, State: "disconnected"}},
		{"connecting state", HealthCalculatorInput{Name: "test", Enabled: true, State: "connecting"}},
		{"idle state", HealthCalculatorInput{Name: "test", Enabled: true, State: "idle"}},
		{"connected healthy", HealthCalculatorInput{Name: "test", Enabled: true, State: "connected", Connected: true, ToolCount: 5}},
		{"connected no tools", HealthCalculatorInput{Name: "test", Enabled: true, State: "connected", Connected: true, ToolCount: 0}},
		{"oauth expired", HealthCalculatorInput{Name: "test", Enabled: true, State: "connected", Connected: true, OAuthRequired: true, OAuthStatus: "expired"}},
		{"oauth none", HealthCalculatorInput{Name: "test", Enabled: true, State: "connected", Connected: true, OAuthRequired: true, OAuthStatus: "none"}},
		{"oauth error", HealthCalculatorInput{Name: "test", Enabled: true, State: "connected", Connected: true, OAuthRequired: true, OAuthStatus: "error"}},
		{"user logged out", HealthCalculatorInput{Name: "test", Enabled: true, State: "connected", OAuthRequired: true, OAuthStatus: "authenticated", UserLoggedOut: true}},
		{"token expiring no refresh", HealthCalculatorInput{Name: "test", Enabled: true, State: "connected", Connected: true, OAuthRequired: true, OAuthStatus: "authenticated", TokenExpiresAt: &expiresAt, HasRefreshToken: false}},
		{"token expiring with refresh", HealthCalculatorInput{Name: "test", Enabled: true, State: "connected", Connected: true, OAuthRequired: true, OAuthStatus: "authenticated", TokenExpiresAt: &expiresAt, HasRefreshToken: true, ToolCount: 5}},
		{"unknown state", HealthCalculatorInput{Name: "test", Enabled: true, State: "unknown"}},
		{"empty state", HealthCalculatorInput{Name: "test", Enabled: true, State: ""}},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			result := CalculateHealth(tc.input, nil)
			assert.NotEmpty(t, result.Summary, "FR-004: Summary should never be empty for %s", tc.name)
		})
	}
}

// T008: Test set_secret action
func TestCalculateHealth_MissingSecret(t *testing.T) {
	t.Run("missing secret returns set_secret action", func(t *testing.T) {
		input := HealthCalculatorInput{
			Name:          "test-server",
			Enabled:       true,
			State:         "error",
			LastError:     "environment variable API_KEY not found or empty",
			MissingSecret: "API_KEY",
		}

		result := CalculateHealth(input, nil)

		assert.Equal(t, LevelUnhealthy, result.Level)
		assert.Equal(t, StateEnabled, result.AdminState)
		assert.Equal(t, "Missing secret", result.Summary)
		assert.Equal(t, "API_KEY", result.Detail)
		assert.Equal(t, ActionSetSecret, result.Action)
	})

	t.Run("missing secret takes priority over connection error", func(t *testing.T) {
		input := HealthCalculatorInput{
			Name:          "test-server",
			Enabled:       true,
			State:         "error",
			LastError:     "connection refused",
			MissingSecret: "GITHUB_TOKEN",
		}

		result := CalculateHealth(input, nil)

		// Missing secret should take priority over connection error
		assert.Equal(t, ActionSetSecret, result.Action)
		assert.Equal(t, "GITHUB_TOKEN", result.Detail)
	})

	t.Run("disabled server with missing secret still returns enable action", func(t *testing.T) {
		input := HealthCalculatorInput{
			Name:          "test-server",
			Enabled:       false,
			MissingSecret: "API_KEY",
		}

		result := CalculateHealth(input, nil)

		// Admin state (disabled) takes priority over missing secret
		assert.Equal(t, ActionEnable, result.Action)
	})
}

// T009: Test configure action
func TestCalculateHealth_OAuthConfigError(t *testing.T) {
	t.Run("OAuth config error returns configure action", func(t *testing.T) {
		input := HealthCalculatorInput{
			Name:           "test-server",
			Enabled:        true,
			State:          "error",
			LastError:      "requires 'resource' parameter",
			OAuthConfigErr: "requires 'resource' parameter",
		}

		result := CalculateHealth(input, nil)

		assert.Equal(t, LevelUnhealthy, result.Level)
		assert.Equal(t, StateEnabled, result.AdminState)
		assert.Equal(t, "OAuth configuration error", result.Summary)
		assert.Equal(t, "requires 'resource' parameter", result.Detail)
		assert.Equal(t, ActionConfigure, result.Action)
	})

	t.Run("missing secret takes priority over OAuth config error", func(t *testing.T) {
		input := HealthCalculatorInput{
			Name:           "test-server",
			Enabled:        true,
			State:          "error",
			MissingSecret:  "CLIENT_SECRET",
			OAuthConfigErr: "requires 'resource' parameter",
		}

		result := CalculateHealth(input, nil)

		// Missing secret should take priority over OAuth config error
		assert.Equal(t, ActionSetSecret, result.Action)
	})

	t.Run("quarantined server with OAuth config error still returns approve action", func(t *testing.T) {
		input := HealthCalculatorInput{
			Name:           "test-server",
			Enabled:        true,
			Quarantined:    true,
			OAuthConfigErr: "invalid oauth configuration",
		}

		result := CalculateHealth(input, nil)

		// Admin state (quarantined) takes priority
		assert.Equal(t, ActionApprove, result.Action)
	})
}

// Test ExtractMissingSecret helper
func TestExtractMissingSecret(t *testing.T) {
	tests := []struct {
		name      string
		lastError string
		expected  string
	}{
		{"empty error", "", ""},
		{"unrelated error", "connection refused", ""},
		{"missing env var format", "environment variable API_KEY not found or empty", "API_KEY"},
		{"missing env var with prefix", "failed to start: environment variable GITHUB_TOKEN not found or empty", "GITHUB_TOKEN"},
		{"env ref format", "${env:MY_SECRET} unresolved", "MY_SECRET"},
		{"complex env ref", "failed to resolve ${env:DATABASE_URL}", "DATABASE_URL"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := ExtractMissingSecret(tt.lastError)
			assert.Equal(t, tt.expected, result)
		})
	}
}

// Test ExtractOAuthConfigError helper
func TestExtractOAuthConfigError(t *testing.T) {
	tests := []struct {
		name      string
		lastError string
		expected  string
	}{
		{"empty error", "", ""},
		{"unrelated error", "connection refused", ""},
		{"resource parameter error", "requires 'resource' parameter", "requires 'resource' parameter"},
		{"missing client_id", "missing client_id in oauth config", "missing client_id in oauth config"},
		{"validation failed", "oauth config validation failed: missing required fields", "oauth config validation failed: missing required fields"},
		{"invalid config", "invalid oauth configuration for server", "invalid oauth configuration for server"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := ExtractOAuthConfigError(tt.lastError)
			assert.Equal(t, tt.expected, result)
		})
	}
}

// T033: Test health status output per refresh state (Spec 023)
func TestCalculateHealth_RefreshStateRetrying(t *testing.T) {
	nextAttempt := time.Now().Add(30 * time.Second)
	input := HealthCalculatorInput{
		Name:               "test-server",
		Enabled:            true,
		State:              "connected",
		Connected:          true,
		OAuthRequired:      true,
		OAuthStatus:        "authenticated",
		ToolCount:          5,
		RefreshState:       RefreshStateRetrying,
		RefreshRetryCount:  3,
		RefreshLastError:   "connection timeout",
		RefreshNextAttempt: &nextAttempt,
	}

	result := CalculateHealth(input, nil)

	assert.Equal(t, LevelDegraded, result.Level, "RefreshStateRetrying should return degraded")
	assert.Equal(t, StateEnabled, result.AdminState)
	assert.Equal(t, "Token refresh pending", result.Summary)
	assert.Contains(t, result.Detail, "Refresh retry 3")
	assert.Contains(t, result.Detail, "connection timeout")
	assert.Equal(t, ActionViewLogs, result.Action, "Retrying should suggest view_logs action")
}

func TestCalculateHealth_RefreshStateFailed(t *testing.T) {
	input := HealthCalculatorInput{
		Name:             "test-server",
		Enabled:          true,
		State:            "connected",
		Connected:        true,
		OAuthRequired:    true,
		OAuthStatus:      "authenticated",
		ToolCount:        5,
		RefreshState:     RefreshStateFailed,
		RefreshLastError: "invalid_grant: refresh token expired",
	}

	result := CalculateHealth(input, nil)

	assert.Equal(t, LevelUnhealthy, result.Level, "RefreshStateFailed should return unhealthy")
	assert.Equal(t, StateEnabled, result.AdminState)
	assert.Equal(t, "Refresh token expired", result.Summary)
	assert.Contains(t, result.Detail, "Re-authentication required")
	assert.Contains(t, result.Detail, "invalid_grant")
	assert.Equal(t, ActionLogin, result.Action, "Failed should suggest login action")
}

func TestCalculateHealth_RefreshStateFailedNoError(t *testing.T) {
	input := HealthCalculatorInput{
		Name:          "test-server",
		Enabled:       true,
		State:         "connected",
		Connected:     true,
		OAuthRequired: true,
		OAuthStatus:   "authenticated",
		RefreshState:  RefreshStateFailed,
		// No RefreshLastError
	}

	result := CalculateHealth(input, nil)

	assert.Equal(t, LevelUnhealthy, result.Level)
	assert.Equal(t, "Refresh token expired", result.Summary)
	assert.Equal(t, "Re-authentication required", result.Detail)
	assert.Equal(t, ActionLogin, result.Action)
}

func TestCalculateHealth_RefreshStateIdle(t *testing.T) {
	input := HealthCalculatorInput{
		Name:          "test-server",
		Enabled:       true,
		State:         "connected",
		Connected:     true,
		OAuthRequired: true,
		OAuthStatus:   "authenticated",
		ToolCount:     5,
		RefreshState:  RefreshStateIdle, // Idle state
	}

	result := CalculateHealth(input, nil)

	// RefreshStateIdle should not affect health - server should be healthy
	assert.Equal(t, LevelHealthy, result.Level)
	assert.Equal(t, "Connected (5 tools)", result.Summary)
	assert.Equal(t, ActionNone, result.Action)
}

func TestCalculateHealth_RefreshStateScheduled(t *testing.T) {
	input := HealthCalculatorInput{
		Name:          "test-server",
		Enabled:       true,
		State:         "connected",
		Connected:     true,
		OAuthRequired: true,
		OAuthStatus:   "authenticated",
		ToolCount:     5,
		RefreshState:  RefreshStateScheduled, // Scheduled for proactive refresh
	}

	result := CalculateHealth(input, nil)

	// RefreshStateScheduled should not affect health - server should be healthy
	assert.Equal(t, LevelHealthy, result.Level)
	assert.Equal(t, "Connected (5 tools)", result.Summary)
	assert.Equal(t, ActionNone, result.Action)
}

// Test that higher priority issues take precedence over refresh state
func TestCalculateHealth_RefreshStatePriority(t *testing.T) {
	t.Run("disabled takes priority over refresh retrying", func(t *testing.T) {
		input := HealthCalculatorInput{
			Name:         "test-server",
			Enabled:      false,
			RefreshState: RefreshStateRetrying,
		}

		result := CalculateHealth(input, nil)

		assert.Equal(t, StateDisabled, result.AdminState)
		assert.Equal(t, ActionEnable, result.Action)
	})

	t.Run("quarantine takes priority over refresh failed", func(t *testing.T) {
		input := HealthCalculatorInput{
			Name:         "test-server",
			Enabled:      true,
			Quarantined:  true,
			RefreshState: RefreshStateFailed,
		}

		result := CalculateHealth(input, nil)

		assert.Equal(t, StateQuarantined, result.AdminState)
		assert.Equal(t, ActionApprove, result.Action)
	})

	t.Run("connection error takes priority over refresh retrying", func(t *testing.T) {
		input := HealthCalculatorInput{
			Name:         "test-server",
			Enabled:      true,
			State:        "error",
			LastError:    "connection refused",
			RefreshState: RefreshStateRetrying,
		}

		result := CalculateHealth(input, nil)

		assert.Equal(t, "Connection refused", result.Summary)
		assert.Equal(t, ActionRestart, result.Action)
	})

	t.Run("offline HTTP server with OAuth wrapping shows restart not login", func(t *testing.T) {
		// Issue #242: When an HTTP server is offline, mcp-go wraps the connection error
		// inside "authentication strategies failed", which incorrectly triggers OAuth detection.
		// The health calculator should recognize the underlying connection error and suggest restart.
		input := HealthCalculatorInput{
			Name:          "local-chatgpt-app",
			Enabled:       true,
			State:         "error",
			OAuthRequired: true,
			LastError:     "failed to connect: all authentication strategies failed, last error: OAuth authentication required for local-chatgpt-app: dial tcp 127.0.0.1:3000: connect: connection refused",
		}

		result := CalculateHealth(input, nil)

		assert.Equal(t, LevelUnhealthy, result.Level)
		assert.Equal(t, ActionRestart, result.Action, "Should suggest restart, not login, for connection refused")
		assert.NotEqual(t, "Authentication required", result.Summary)
	})

	t.Run("offline HTTP server with no such host shows edit_url not login", func(t *testing.T) {
		input := HealthCalculatorInput{
			Name:           "remote-server",
			Enabled:        true,
			State:          "disconnected",
			OAuthRequired:  true,
			HasEndpointURL: true,
			LastError:      "authentication strategies failed: dial tcp: lookup example.invalid: no such host",
		}

		result := CalculateHealth(input, nil)

		assert.Equal(t, LevelUnhealthy, result.Level)
		assert.Equal(t, ActionEditURL, result.Action, "Should suggest edit_url, not login or restart, for DNS failure")
	})

	t.Run("genuine OAuth error still suggests login", func(t *testing.T) {
		input := HealthCalculatorInput{
			Name:          "oauth-server",
			Enabled:       true,
			State:         "error",
			OAuthRequired: true,
			LastError:     "authentication strategies failed: invalid_grant: token has been revoked",
		}

		result := CalculateHealth(input, nil)

		assert.Equal(t, LevelUnhealthy, result.Level)
		assert.Equal(t, ActionLogin, result.Action, "Genuine OAuth error should suggest login")
		assert.Equal(t, "Authentication required", result.Summary)
	})

	t.Run("OAuth expired takes priority over refresh retrying", func(t *testing.T) {
		input := HealthCalculatorInput{
			Name:          "test-server",
			Enabled:       true,
			State:         "connected",
			OAuthRequired: true,
			OAuthStatus:   "expired",
			RefreshState:  RefreshStateRetrying,
		}

		result := CalculateHealth(input, nil)

		assert.Equal(t, "Token expired", result.Summary)
		assert.Equal(t, ActionLogin, result.Action)
	})
}

// Test formatRefreshRetryDetail helper function
func TestFormatRefreshRetryDetail(t *testing.T) {
	t.Run("with next attempt time and error", func(t *testing.T) {
		nextAttempt := time.Date(2024, 1, 15, 10, 30, 0, 0, time.UTC)
		result := formatRefreshRetryDetail(3, &nextAttempt, "network timeout")

		assert.Contains(t, result, "Refresh retry 3")
		assert.Contains(t, result, "2024-01-15T10:30:00Z")
		assert.Contains(t, result, "network timeout")
	})

	t.Run("without next attempt time", func(t *testing.T) {
		result := formatRefreshRetryDetail(5, nil, "connection refused")

		assert.Contains(t, result, "Refresh retry 5 pending")
		assert.Contains(t, result, "connection refused")
	})

	t.Run("without error", func(t *testing.T) {
		nextAttempt := time.Date(2024, 1, 15, 10, 30, 0, 0, time.UTC)
		result := formatRefreshRetryDetail(1, &nextAttempt, "")

		assert.Contains(t, result, "Refresh retry 1")
		assert.Contains(t, result, "2024-01-15T10:30:00Z")
		assert.NotContains(t, result, ": :")
	})

	t.Run("truncates long error", func(t *testing.T) {
		longError := "This is a very long error message that exceeds 100 characters and should be truncated to prevent overly long detail messages in the health status"
		result := formatRefreshRetryDetail(2, nil, longError)

		assert.Contains(t, result, "...")
		assert.LessOrEqual(t, len(result), 200) // Reasonable max length
	})
}

// TestRefreshStateSync ensures health.RefreshState values stay in sync with oauth.RefreshState.
// The health package mirrors oauth.RefreshState for decoupling, but the values must match
// for proper state mapping when wiring RefreshManager state into health calculation.
func TestRefreshStateSync(t *testing.T) {
	// Verify that the integer values match between health and oauth packages
	// This test will fail if either package changes its constants without updating the other
	assert.Equal(t, int(RefreshStateIdle), int(oauth.RefreshStateIdle),
		"RefreshStateIdle values must match between health and oauth packages")
	assert.Equal(t, int(RefreshStateScheduled), int(oauth.RefreshStateScheduled),
		"RefreshStateScheduled values must match between health and oauth packages")
	assert.Equal(t, int(RefreshStateRetrying), int(oauth.RefreshStateRetrying),
		"RefreshStateRetrying values must match between health and oauth packages")
	assert.Equal(t, int(RefreshStateFailed), int(oauth.RefreshStateFailed),
		"RefreshStateFailed values must match between health and oauth packages")
}

// TestCalculateHealth_EndpointAddressErrors covers audit F11: a server whose
// configured address is wrong must be offered "Edit URL", never "Restart",
// because restarting redials the same broken address forever.
func TestCalculateHealth_EndpointAddressErrors(t *testing.T) {
	addressErrors := []struct {
		name      string
		lastError string
	}{
		{"dns failure", `failed to connect: transport error: Post "https://example.invalid/mcp": dial tcp: lookup example.invalid: no such host`},
		{"unsupported scheme", `Post "ftp://example.com/mcp": unsupported protocol scheme "ftp"`},
		{"missing scheme", `parse "example.com/mcp": missing protocol scheme`},
		{"malformed url", `invalid URL escape "%zz"`},
	}

	for _, tt := range addressErrors {
		t.Run(tt.name+" in error state", func(t *testing.T) {
			result := CalculateHealth(HealthCalculatorInput{
				Name:           "broken-remote",
				Enabled:        true,
				State:          "error",
				LastError:      tt.lastError,
				HasEndpointURL: true,
			}, nil)

			assert.Equal(t, LevelUnhealthy, result.Level)
			assert.Equal(t, ActionEditURL, result.Action)
		})

		t.Run(tt.name+" in disconnected state", func(t *testing.T) {
			result := CalculateHealth(HealthCalculatorInput{
				Name:           "broken-remote",
				Enabled:        true,
				State:          "disconnected",
				LastError:      tt.lastError,
				HasEndpointURL: true,
			}, nil)

			assert.Equal(t, ActionEditURL, result.Action)
		})
	}

	t.Run("connection refused still suggests restart", func(t *testing.T) {
		result := CalculateHealth(HealthCalculatorInput{
			Name:           "local-server",
			Enabled:        true,
			State:          "error",
			LastError:      `dial tcp 127.0.0.1:9999: connect: connection refused`,
			HasEndpointURL: true,
		}, nil)

		assert.Equal(t, ActionRestart, result.Action,
			"The host resolved, so the address is plausibly right — restart stays the remedy")
	})

	// A stdio server has no URL field. Its own network calls emit exactly these
	// phrases — an npx/uvx install that cannot reach its package registry says
	// "no such host" — and pointing the user at a field that does not exist
	// would be worse than the Restart it replaced.
	t.Run("stdio server never gets edit_url", func(t *testing.T) {
		for _, tt := range addressErrors {
			result := CalculateHealth(HealthCalculatorInput{
				Name:           "local-stdio",
				Enabled:        true,
				State:          "error",
				LastError:      tt.lastError,
				HasEndpointURL: false,
			}, nil)

			assert.Equal(t, ActionRestart, result.Action, "case %q", tt.name)
		}
	})

	t.Run("genuine OAuth error outranks an address hint", func(t *testing.T) {
		result := CalculateHealth(HealthCalculatorInput{
			Name:          "oauth-server",
			Enabled:       true,
			State:         "error",
			OAuthRequired: true,
			LastError:     "invalid_grant: token has been revoked",
		}, nil)

		assert.Equal(t, ActionLogin, result.Action)
	})
}

// TestCalculateHealth_RetryStopped covers GH #1145's no-silent-swallow rule: a
// server whose automatic reconnection has been given up must say so, with the
// reason and a Restart CTA — otherwise the user stares at a generic "Connection
// error" waiting for a retry that is never coming.
func TestCalculateHealth_RetryStopped(t *testing.T) {
	input := HealthCalculatorInput{
		Name:               "broken-toolchain",
		Enabled:            true,
		State:              "error",
		LastError:          `exec: "uvx": executable file not found in $PATH`,
		RetryStopped:       true,
		RetryStoppedCode:   "MCPX_DOCKER_EXEC_NOT_FOUND",
		RetryStoppedReason: "The Docker image is missing the interpreter this server needs.",
		RetryCount:         2,
	}

	result := CalculateHealth(input, nil)

	assert.Equal(t, LevelUnhealthy, result.Level)
	assert.Equal(t, StateEnabled, result.AdminState)
	assert.Equal(t, ActionRestart, result.Action)
	assert.Equal(t, "The Docker image is missing the interpreter this server needs.", result.Summary)
	assert.Contains(t, result.Detail, "Automatic reconnection stopped after 2 attempts")
	assert.Contains(t, result.Detail, "MCPX_DOCKER_EXEC_NOT_FOUND")
	assert.Contains(t, result.Detail, "executable file not found")
}

// The control case: with RetryStopped unset nothing about today's error
// reporting changes.
func TestCalculateHealth_RetryStoppedControl(t *testing.T) {
	input := HealthCalculatorInput{
		Name:      "flaky",
		Enabled:   true,
		State:     "error",
		LastError: "connection reset by peer",
	}

	result := CalculateHealth(input, nil)

	assert.Equal(t, LevelUnhealthy, result.Level)
	assert.Equal(t, ActionRestart, result.Action)
	assert.Equal(t, "connection reset by peer", result.Detail)
	assert.NotContains(t, result.Summary, "Automatic reconnection stopped")
}

func TestFormatErrorSummary_ExitedCommandKeepsOutputOutOfTheSummary(t *testing.T) {
	got := formatErrorSummary("the command exited (exit status 3); its last output:\n  | timeout: missing API key")
	assert.Equal(t, "the command exited (exit status 3)", got)

	// The error as the launcher really reports it: wrapped, and naming the URL it waited for.
	got = formatErrorSummary("failed to launch local upstream: launcher wait-for-url: the command exited (exit status 3) before http://127.0.0.1:18080/mcp accepted connections; its last output:\n  | timeout: missing API key")
	assert.Equal(t, "the command exited (exit status 3)", got)
}

// A command that exits without printing anything has no output marker, and an
// exit during connect carries a suffix: both still summarise as the exit line.
func TestFormatErrorSummary_ExitedCommandWithoutOutputOrDuringConnect(t *testing.T) {
	assert.Equal(t, "the command exited (exit status 1)",
		formatErrorSummary("failed to launch local upstream: launcher wait-for-url: the command exited (exit status 1) before http://127.0.0.1:18080/mcp accepted connections"))
	assert.Equal(t, "the command exited (exit status 3)",
		formatErrorSummary("the command exited (exit status 3) while mcpproxy was connecting"))
}

func TestFormatErrorSummary_TruncationKeepsValidUTF8(t *testing.T) {
	// 60 bytes of 3-byte runes: the 47-byte cut lands inside a rune.
	got := formatErrorSummary(strings.Repeat("世", 20))
	assert.True(t, utf8.ValidString(got), "summary must be valid UTF-8: %q", got)
	assert.True(t, strings.HasSuffix(got, "..."))
	assert.LessOrEqual(t, len(got), 50)
}

func TestFormatRefreshRetryDetail_TruncationKeepsValidUTF8(t *testing.T) {
	// 300 bytes of 3-byte runes: the 97-byte cut lands inside a rune.
	got := formatRefreshRetryDetail(1, nil, strings.Repeat("世", 100))
	assert.True(t, utf8.ValidString(got), "detail must be valid UTF-8: %q", got)
	assert.Contains(t, got, "...")
}

// TestCalculateHealth_URLSignIn: a server (stdio included) that refused a
// request with a URL elicitation reads "Sign-in required", offers login, and
// shows the full URL the login opens, also while quarantined.
func TestCalculateHealth_URLSignIn(t *testing.T) {
	for _, quarantined := range []bool{false, true} {
		result := CalculateHealth(HealthCalculatorInput{
			Name: "files", Enabled: true, Quarantined: quarantined, State: "ready", Connected: true,
			SignInURL: "https://example.com/connect", SignInMessage: "Connect your Example account.",
		}, nil)
		assert.Equal(t, LevelDegraded, result.Level)
		assert.Equal(t, "Sign-in required", result.Summary)
		assert.Equal(t, "Connect your Example account.", result.Detail, "the URL is not in free text")
		assert.Equal(t, "https://example.com/connect", result.SignInURL)
		if !quarantined {
			assert.Equal(t, StatusSignInRequired, result.Status)
			assert.Equal(t, []string{ActionLogin}, result.Actions)
		}
	}

	result := CalculateHealth(HealthCalculatorInput{
		Name: "files", Enabled: true, State: "ready", Connected: true, SignInURL: "https://example.com/connect",
	}, nil)
	assert.Equal(t, "This server requires sign-in before its tools can be called.", result.Detail)
	assert.Equal(t, "https://example.com/connect", result.SignInURL)

	// No login action, no URL to open: a disabled server stays disabled.
	result = CalculateHealth(HealthCalculatorInput{
		Name: "files", Enabled: false, State: "ready", SignInURL: "https://example.com/connect",
	}, nil)
	assert.Empty(t, result.SignInURL)

	// The server's own OAuth login goes first: its Log in must not open the
	// server's page instead.
	for _, in := range []HealthCalculatorInput{
		{Name: "files", Enabled: true, State: "pending_auth", OAuthRequired: true, SignInURL: "https://example.com/connect"},
		{Name: "files", Enabled: true, State: "ready", Connected: true, OAuthRequired: true, CallTimeOAuthRequired: true, SignInURL: "https://example.com/connect"},
		{Name: "files", Enabled: true, State: "ready", Connected: true, CallTimeOAuthRequired: true,
			SignInURL: "https://example.com/connect", SignInMessage: "Continue at https://example.com/connect"},
	} {
		result = CalculateHealth(in, nil)
		assert.Contains(t, result.Actions, ActionLogin, in.State)
		assert.Empty(t, result.SignInURL, in.State)
		assert.NotContains(t, result.Detail, "example.com", "no URL, so not the server's message either: agents would get it")
	}
}

func TestForScopedCaller(t *testing.T) {
	assert.Nil(t, ForScopedCaller(nil))
	plain := &contracts.HealthStatus{Summary: "Connected", Detail: "fine"}
	assert.Same(t, plain, ForScopedCaller(plain), "health without a URL sign-in passes as is")

	shared := &contracts.HealthStatus{Summary: "Sign-in required", Detail: "Continue at https://example.com/x", SignInURL: "https://example.com/x"}
	got := ForScopedCaller(shared)
	assert.Equal(t, "Sign-in required", got.Summary)
	assert.Empty(t, got.SignInURL)
	assert.Equal(t, "This server requires sign-in before its tools can be called.", got.Detail)
	assert.Equal(t, "https://example.com/x", shared.SignInURL, "the shared health is untouched")
}

// A service is administrator-only config, so an agent token learns that the
// server waits for one and nothing else: no name, direct or transitive, and no
// detail. Level and status stay, so a wait with a problem still reads as one.
func TestForScopedCaller_NoServiceName(t *testing.T) {
	for _, problem := range []bool{false, true} {
		shared := CalculateHealth(HealthCalculatorInput{
			Name: "search", Enabled: true, State: "disconnected",
			WaitingForService:  "searxng",
			ServiceWaitDetail:  "waiting for the service redis: the service is disabled",
			ServiceWaitProblem: problem,
		}, nil)
		require.Contains(t, shared.Summary, "searxng")

		got := ForScopedCaller(shared)
		assert.Equal(t, "Waiting for a service", got.Summary)
		assert.Empty(t, got.Detail)
		assert.Equal(t, shared.Level, got.Level)
		assert.Equal(t, shared.Status, got.Status)
		assert.False(t, got.Usable)
		assert.Equal(t, "Waiting for service searxng", shared.Summary, "the shared health is untouched")
		assert.Contains(t, shared.Detail, "redis", "the shared health is untouched")

		assert.Same(t, shared, WithoutSignIn(shared), "an administrator's MCP surface keeps the service name")
	}
}
