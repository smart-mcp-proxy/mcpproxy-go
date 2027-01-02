package core

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
)

const mxcServerHelper = "MCPPROXY_TEST_MXC_SERVER"

// TestMXCServerHelper is the MCP server that the next test starts in MXC.
func TestMXCServerHelper(t *testing.T) {
	if os.Getenv(mxcServerHelper) == "" {
		t.Skip("helper process only")
	}
	_ = server.ServeStdio(server.NewMCPServer("mxc-helper", "1"))
	os.Exit(0) // the test summary would go to the MCP client
}

func TestMXCIsReportedForAConnectedServer(t *testing.T) {
	if os.Getenv("MXC_BIN_DIR") == "" {
		t.Skip("MXC is not set up; set MXC_BIN_DIR")
	}
	t.Setenv("LOCALAPPDATA", t.TempDir())
	mode := config.IsolationModeMXC
	c, err := NewClient("s", &config.ServerConfig{
		Name: "s", Protocol: "stdio", Enabled: true,
		Command: os.Args[0], Args: []string{"-test.run=^TestMXCServerHelper$"},
		Env:       map[string]string{mxcServerHelper: "1"},
		Isolation: &config.IsolationConfig{Mode: &mode},
	}, zap.NewNop(), nil, &config.Config{DataDir: t.TempDir()}, nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Disconnect() })
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	assert.False(t, c.RunsInMXC())
	err = c.Connect(ctx)
	if err != nil && strings.Contains(err.Error(), "too old for MXC") {
		t.Skip(err)
	}
	require.NoError(t, err)
	assert.True(t, c.RunsInMXC())
	require.NoError(t, c.Disconnect())

	// The next start is refused, so nothing runs in MXC any more.
	t.Setenv("MXC_BIN_DIR", t.TempDir())
	require.Error(t, c.Connect(ctx))
	assert.False(t, c.RunsInMXC())
}
