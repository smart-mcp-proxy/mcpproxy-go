package runtime

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/oauth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime/stateview"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

type healthCase struct {
	name, status, action string
	url                  bool
	set                  func(*stateview.ServerStatus)
	token                *storage.OAuthTokenRecord
	sealed               bool
}

// healthCases covers the states whose status the server list and the agent
// outcomes (Spec 128) must agree on.
func healthCases() []healthCase {
	hour := time.Hour
	return []healthCase{
		{name: "ready", status: "ready", set: func(s *stateview.ServerStatus) { s.Connected, s.State = true, "connected" }},
		{name: "connecting", status: "connecting", set: func(s *stateview.ServerStatus) { s.State = "connecting" }},
		{name: "signin-missing", url: true, status: "sign_in_required", action: "login",
			set: func(s *stateview.ServerStatus) { s.State, s.LastError = "error", "OAuth authentication required" }},
		{name: "signin-expired", url: true, status: "sign_in_required", action: "login",
			set:   func(s *stateview.ServerStatus) { s.Connected, s.State = true, "connected" },
			token: &storage.OAuthTokenRecord{AccessToken: "a", ExpiresAt: time.Now().Add(-hour)}},
		{name: "undecryptable", url: true, sealed: true, status: "needs_config", action: "configure",
			set: func(s *stateview.ServerStatus) { s.State = "disconnected" }},
		{name: "quarantined", status: "needs_review", action: "approve",
			set: func(s *stateview.ServerStatus) { s.Quarantined, s.Connected, s.State = true, true, "connected" }},
		{name: "quarantined-signin", url: true, status: "sign_in_required", action: "login",
			set: func(s *stateview.ServerStatus) {
				s.Quarantined, s.State, s.LastError = true, "error", "OAuth authentication required"
			}},
		{name: "disabled", status: "disabled", action: "enable",
			set: func(s *stateview.ServerStatus) { s.Enabled, s.State = false, "disabled" }},
		{name: "secret", status: "needs_secret", action: "set_secret",
			set: func(s *stateview.ServerStatus) {
				s.State, s.LastError = "error", "failed to resolve secret: environment variable FX_TOKEN not found or empty"
			}},
		{name: "stopped", status: "error", action: "restart",
			set: func(s *stateview.ServerStatus) {
				s.State, s.LastError = "error", "exit status 1"
				s.RetryStopped, s.RetryStoppedCode, s.RetryStoppedReason = true, "X", "gave up"
			}},
	}
}

func healthCaseRuntime(t *testing.T) *Runtime {
	t.Helper()
	spec123ClearEnv(t)
	rt := newStaleTokenRuntime(t)
	for _, c := range healthCases() {
		sc := &config.ServerConfig{Name: c.name, Enabled: true, Protocol: "stdio", Command: "true"}
		if c.url {
			sc = &config.ServerConfig{Name: c.name, Enabled: true, Protocol: "http", URL: "https://" + c.name + ".example.invalid/mcp"}
		}
		key := oauth.GenerateServerKey(sc.Name, sc.URL)
		if c.token != nil {
			c.token.ServerName, c.token.DisplayName = key, c.name
			require.NoError(t, rt.storageManager.GetBoltDB().SaveOAuthToken(c.token))
		}
		if c.sealed {
			putForeignSealedRow(t, rt, key)
		}
		rt.Supervisor().StateView().UpdateServer(c.name, func(s *stateview.ServerStatus) {
			s.Name, s.Config, s.Enabled = c.name, sc, true
			c.set(s)
		})
	}
	return rt
}

func TestGetAllServers_HealthByState(t *testing.T) {
	rt := healthCaseRuntime(t)
	for _, c := range healthCases() {
		h, ok := findServer(t, rt, c.name)["health"].(*contracts.HealthStatus)
		require.True(t, ok, c.name)
		assert.Equal(t, []string{c.status, c.action}, []string{h.Status, h.Action}, "%s: %s", c.name, h.Summary)
	}
}
