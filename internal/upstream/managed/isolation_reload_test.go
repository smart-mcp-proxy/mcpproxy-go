package managed

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
)

// An automatic reconnect uses the same client. After a hot reload it must
// start the server with the new isolation, not with the one it was built with.
func TestReconnectUsesTheNewGlobalIsolation(t *testing.T) {
	t.Setenv("MXC_BIN_DIR", t.TempDir()) // MXC is missing, so "mxc" refuses the start
	marker := filepath.Join(t.TempDir(), "started")
	server := &config.ServerConfig{Name: "s", Enabled: true, Protocol: "stdio", Command: "mkdir", Args: []string{marker}}
	global := func(mode config.IsolationMode) *config.Config {
		return &config.Config{DataDir: t.TempDir(), DockerIsolation: &config.DockerIsolationConfig{Mode: mode}}
	}
	mc, err := NewClient("s", server, zap.NewNop(), nil, global(config.IsolationModeNone), nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = mc.Disconnect() })
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	require.Error(t, mc.Connect(ctx), "mkdir is not an MCP server")
	require.DirExists(t, marker)
	require.NoError(t, os.Remove(marker))

	mc.SetGlobalConfig(global(config.IsolationModeMXC))
	require.ErrorContains(t, mc.Connect(ctx), "the server was not started")
	require.NoDirExists(t, marker)
}
