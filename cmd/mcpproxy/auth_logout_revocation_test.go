package main

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
)

// Issue #2281: the CLI says whether the provider confirmed the revocation.
func TestFormatLogoutRevocation(t *testing.T) {
	assert.Empty(t, formatLogoutRevocation(nil), "an older daemon reports nothing")
	assert.Contains(t, formatLogoutRevocation(&contracts.TokenRevocation{Status: "revoked", Endpoint: "as.example.com"}),
		"Upstream revocation: confirmed at as.example.com")
	assert.Contains(t, formatLogoutRevocation(&contracts.TokenRevocation{Status: "unsupported", Detail: "no_revocation_endpoint"}),
		"not supported")
	failed := formatLogoutRevocation(&contracts.TokenRevocation{Status: "failed", Detail: "refresh_token: timeout", Endpoint: "as.example.com"})
	assert.Contains(t, failed, "Upstream revocation failed at as.example.com (refresh_token: timeout)")
	assert.Contains(t, failed, "local logout is complete")
	assert.Contains(t, formatLogoutRevocation(&contracts.TokenRevocation{Status: "skipped", Detail: "token_unreadable"}), "could not be read")
	unresolved := formatLogoutRevocation(&contracts.TokenRevocation{Status: "skipped", Detail: "unresolved_secret"})
	assert.Contains(t, unresolved, "could not be resolved")
	assert.Contains(t, unresolved, "may stay valid")
	assert.NotContains(t, unresolved, "no token to revoke")
	assert.Contains(t, formatLogoutRevocation(&contracts.TokenRevocation{Status: "skipped", Detail: "no_token"}), "no token to revoke")
}
