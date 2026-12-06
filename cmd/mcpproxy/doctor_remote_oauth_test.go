package main

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Spec 145 FR-035: doctor prints the remote sign-in section only when the
// daemon reports it, and names the reset command while tunnel traffic is
// refused after remote mode was turned off.
func TestRemoteOAuthLines(t *testing.T) {
	_, ok := remoteOAuthReport(map[string]interface{}{})
	assert.False(t, ok, "never used, older daemon or scoped caller: no section")

	rep, ok := remoteOAuthReport(map[string]interface{}{"remote_oauth": map[string]interface{}{
		"enabled": true, "public_origin": "https://mcp.example.com", "marker_present": true,
		"remote_clients": 2, "active_logins": 1, "pending_requests": 0,
		"allow_remote_profiles": []interface{}{"phone"},
		"classified_last_24h":   map[string]interface{}{"host": 5},
		"refused_last_24h":      map[string]interface{}{"no_token/host": 2},
		"warnings": []interface{}{
			map[string]interface{}{"code": "listen_not_loopback", "message": "mcpproxy listens beyond loopback"},
			map[string]interface{}{"code": "profile_allows_writes", "message": "profile phone allows writes", "informational": true},
		},
	}})
	require.True(t, ok)
	out := strings.Join(remoteOAuthLines(rep), "\n")
	assert.Contains(t, out, "on, public address https://mcp.example.com")
	assert.Contains(t, out, "Remote clients: 2 · active sign-ins: 1")
	assert.Contains(t, out, "Profiles open to remote clients: phone")
	assert.Contains(t, out, "5 remote requests, 2 refused")
	assert.Contains(t, out, "classified by: host 5")
	assert.Contains(t, out, "refused (reason/signal): no_token/host 2")
	assert.Contains(t, out, "⚠️  mcpproxy listens beyond loopback")
	assert.Contains(t, out, "ℹ️  profile phone allows writes")

	off, ok := remoteOAuthReport(map[string]interface{}{"remote_oauth": map[string]interface{}{"enabled": false, "marker_present": true, "public_origin": "https://mcp.example.com"}})
	require.True(t, ok)
	out = strings.Join(remoteOAuthLines(off), "\n")
	assert.Contains(t, out, "Tunnel requests get 404")
	assert.Contains(t, out, "Configured public address: https://mcp.example.com")
	assert.Contains(t, out, "mcpproxy oauth remote reset")
}
