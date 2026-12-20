package server

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
)

// An admin MCP client, even one allowed to see secrets, gets neither the
// sign-in page nor the server's message: no MCP tool can open it.
func TestMCPListHealth_NoSignInForAnyCaller(t *testing.T) {
	canonical := &contracts.HealthStatus{
		Level:     "degraded",
		Summary:   "Sign-in required",
		Detail:    "Open this page to continue",
		SignInURL: "https://example.test/login?state=abc",
	}
	for _, tc := range []struct {
		name                  string
		revealHeaders, scoped bool
	}{{"admin revealing secrets", true, false}, {"admin", false, false}, {"agent token", false, true}} {
		t.Run(tc.name, func(t *testing.T) {
			got := mcpListHealth(canonical, tc.revealHeaders, tc.scoped)
			assert.Empty(t, got.SignInURL)
			assert.NotContains(t, got.Detail, "Open this page")
			assert.Equal(t, "https://example.test/login?state=abc", canonical.SignInURL, "runtime copy untouched")
		})
	}
}

// A service name is administrator-only: the upstream_servers list gives it to
// an admin MCP client and not to an agent token.
func TestMCPListHealth_ServiceNameForAdminOnly(t *testing.T) {
	canonical := &contracts.HealthStatus{
		Level:   "healthy",
		Status:  "connecting",
		Summary: "Waiting for service searxng",
		Detail:  "waiting for the service redis",
	}
	admin := mcpListHealth(canonical, false, false)
	assert.Equal(t, "Waiting for service searxng", admin.Summary)
	assert.Contains(t, admin.Detail, "redis")

	agent := mcpListHealth(canonical, false, true)
	assert.Equal(t, "Waiting for a service", agent.Summary)
	assert.Empty(t, agent.Detail)
	assert.Equal(t, "connecting", agent.Status)
}
