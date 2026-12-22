package upstream

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/types"
)

// TestWakeRefusedWhileServiceNotReady is Spec 144 FR-043: a wake that meets a
// service gate is refused, not failed. Nothing is launched, the server stays
// Sleeping (its marker is untouched) and no backoff starts; the wait is
// carried so the caller can word the refusal for its audience (FR-044a).
func TestWakeRefusedWhileServiceNotReady(t *testing.T) {
	m := newTestManager(t)
	const server = "dep"
	cfg := &config.ServerConfig{
		Name: server, Command: "/nonexistent/never-run", Protocol: "stdio",
		Enabled: true, DependsOn: []string{"backend"},
	}
	require.NoError(t, m.AddServerConfig(server, cfg))
	client, ok := m.GetClient(server)
	require.True(t, ok)
	m.SetSleepingChecker(func(name string) bool { return name == server })
	m.SetServiceGate(func(dependsOn []string) *types.ServiceWait {
		return &types.ServiceWait{Service: dependsOn[0], Detail: "the service is starting"}
	})

	before := client.LastActivity()
	epoch, woke, err := m.WakeToolIfSleeping(context.Background(), server, "echo", nil)
	assert.True(t, woke)
	assert.Zero(t, epoch)

	var refusal *WakeWaitingForServiceError
	require.ErrorAs(t, err, &refusal)
	assert.Equal(t, server, refusal.Server)
	assert.Equal(t, "backend", refusal.Wait.Service)
	var wait *types.ServiceWait
	require.ErrorAs(t, err, &wait, "the wait stays reachable through Unwrap")

	// Not a failed wake: no connect, no error state, no backoff, and the
	// refusal does not even stamp activity (that would clear the sleep
	// marker on the next reconcile).
	assert.False(t, client.IsConnected())
	assert.Equal(t, types.StateDisconnected, client.GetState())
	assert.Zero(t, client.GetConnectionInfo().RetryCount)
	assert.Equal(t, before, client.LastActivity())
}
