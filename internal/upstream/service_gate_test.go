package upstream

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/secret"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/types"
)

// Every client the manager builds asks the manager's service gate before it
// connects, including a gate installed after the client was created.
func TestManager_ClientsAskTheServiceGate(t *testing.T) {
	var nilManager *Manager
	require.Nil(t, nilManager.ServiceWait("x"), "a nil manager waits for nothing")

	m := NewManager(zap.NewNop(), &config.Config{}, nil, secret.NewTestWildcardResolver(), nil)
	require.Nil(t, m.ServiceWait("fx"), "no gate: nothing to wait for")

	sc := &config.ServerConfig{Name: "fx", Command: "/nonexistent/never-run", Protocol: "stdio", Enabled: true, DependsOn: []string{"backend"}}
	require.NoError(t, m.AddServerConfig("fx", sc))
	client, ok := m.GetClient("fx")
	require.True(t, ok)
	require.NoError(t, m.AddServerConfig("free", &config.ServerConfig{Name: "free", Command: "/nonexistent/never-run", Protocol: "stdio", Enabled: true}))

	m.SetServiceGate(func(dependsOn []string) *types.ServiceWait {
		return &types.ServiceWait{Service: dependsOn[0], Detail: "the service is starting"}
	})
	require.Equal(t, "backend", m.ServiceWait("fx").Service)
	require.Nil(t, m.ServiceWait("free"), "a server without depends_on never asks the gate")
	require.Nil(t, m.ServiceWait("missing"))

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var wait *types.ServiceWait
	require.True(t, errors.As(client.Connect(ctx), &wait), "the client must refuse to start the command while it waits")

	m.SetServiceGate(nil)
	require.Nil(t, m.ServiceWait("fx"))
}
