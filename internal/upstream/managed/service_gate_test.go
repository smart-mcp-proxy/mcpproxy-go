package managed

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	mcpserver "github.com/mark3labs/mcp-go/server"
	servertest "github.com/mark3labs/mcp-go/server/servertest"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/secret"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/types"
)

// A server that uses a service does not connect while the service is not
// ready, and connects normally once the gate lets it through.
func TestConnect_WaitsForTheServiceGate(t *testing.T) {
	t.Setenv("MCPPROXY_DISABLE_OAUTH", "true")
	upstream := mcpserver.NewMCPServer("gated", "0.0.1", mcpserver.WithToolCapabilities(true))
	ts := servertest.NewTestStreamableHTTPServer(upstream)
	t.Cleanup(func() { closeHTTPFixture(ts) })

	cfg := &config.ServerConfig{Name: "gated", Protocol: "streamable-http", URL: ts.URL, Enabled: true}
	mc, err := NewClient("gated", cfg, zap.NewNop(), nil, nil, nil, secret.NewTestWildcardResolver())
	require.NoError(t, err)
	t.Cleanup(func() { _ = mc.Disconnect() })

	var open atomic.Bool
	var asked atomic.Value
	mc.SetConnectGate(func(name string) *types.ServiceWait {
		asked.Store(name)
		if open.Load() {
			return nil
		}
		return &types.ServiceWait{Service: "backend", Detail: "the service is starting"}
	})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err = mc.Connect(ctx)
	var wait *types.ServiceWait
	require.True(t, errors.As(err, &wait), "Connect = %v, want a *types.ServiceWait", err)
	require.Equal(t, "backend", wait.Service)
	require.Equal(t, "gated", asked.Load())
	require.False(t, mc.IsConnected())

	open.Store(true)
	require.NoError(t, mc.Connect(ctx))
	require.True(t, mc.IsConnected())
}
