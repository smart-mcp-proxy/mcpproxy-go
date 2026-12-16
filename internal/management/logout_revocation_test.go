package management

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
)

// Issue #2281: a logout reports the upstream token revocation outcome.
func TestTriggerOAuthLogout_ReturnsRevocation(t *testing.T) {
	svc := NewService(newMockRuntime(), &config.Config{}, "", &mockEventEmitter{}, nil, zap.NewNop().Sugar())
	rev, err := svc.TriggerOAuthLogout(context.Background(), "gh")
	require.NoError(t, err)
	assert.Equal(t, &contracts.TokenRevocation{Status: contracts.TokenRevocationRevoked, Endpoint: "gh.example.com"}, rev)
}

func TestLogoutAllOAuth_ReportsRevocationPerServer(t *testing.T) {
	rt := newMockRuntime()
	rt.servers = []map[string]interface{}{
		{"name": "a", "oauth": map[string]any{}},
		{"name": "b", "oauth": map[string]any{}},
		{"name": "no-oauth"},
	}
	rt.failOnServer = "b"
	svc := NewService(rt, &config.Config{}, "", &mockEventEmitter{}, nil, zap.NewNop().Sugar())
	res, err := svc.LogoutAllOAuth(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 2, res.Total)
	assert.Equal(t, 1, res.Successful)
	assert.Equal(t, map[string]*contracts.TokenRevocation{
		"a": {Status: contracts.TokenRevocationRevoked, Endpoint: "a.example.com"},
	}, res.Revocations)
	assert.Contains(t, res.Errors, "b")
}
