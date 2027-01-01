package core

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/logs"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/sandbox"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/secureenv"
)

func newMXCTestClient(t *testing.T) (c *Client, marker string) {
	t.Helper()
	// MXC is missing here: it never runs outside Windows, and the folder is empty.
	t.Setenv("MXC_BIN_DIR", t.TempDir())
	mode := config.IsolationModeMXC
	marker = filepath.Join(t.TempDir(), "started")
	return &Client{
		config: &config.ServerConfig{
			Name: "s", Command: "mkdir", Args: []string{marker},
			Isolation: &config.IsolationConfig{Mode: &mode, NetworkMode: "host"},
		},
		globalConfig: &config.Config{DataDir: t.TempDir()},
		logger:       zap.NewNop(),
		envManager:   secureenv.NewManager(nil),
	}, marker
}

// Without MXC the server must not start on either launch path. There is no
// isolationManager here, as in a config without a docker_isolation block.
func TestMXCNeverFallsBack(t *testing.T) {
	t.Run("stdio", func(t *testing.T) {
		c, marker := newMXCTestClient(t)
		err := c.connectStdio(context.Background())
		require.ErrorContains(t, err, "the server was not started")
		assert.NoDirExists(t, marker)
	})
	t.Run("launcher", func(t *testing.T) {
		c, _ := newMXCTestClient(t)
		cmd, _, _, err := c.buildLauncherCmd(context.Background(), false)
		require.ErrorContains(t, err, "the server was not started")
		assert.Nil(t, cmd)
	})
}

func TestMXCCommandRefuses(t *testing.T) {
	for name, tc := range map[string]struct {
		change  func(*Client)
		listens bool
		want    string
	}{
		"docker run": {func(c *Client) {
			c.config.Command, c.config.Args = "docker", []string{"run", "image"}
		}, false, "docker command cannot run in MXC"},
		"unknown network": {func(c *Client) { c.config.Isolation.NetworkMode = "my-net" }, false, "is not supported"},
		"local port without host network": {func(c *Client) {
			c.config.Isolation.NetworkMode = ""
		}, true, "over a local port"},
		"unknown folders": {func(c *Client) { c.globalConfig = nil }, false, "own folders are not known"},
	} {
		t.Run(name, func(t *testing.T) {
			c, _ := newMXCTestClient(t)
			tc.change(c)
			_, err := c.mxcCommand(context.Background(), os.Environ(), tc.listens)
			require.ErrorContains(t, err, tc.want)
		})
	}
}

func TestMXCHidesDefaultAndConfiguredLogs(t *testing.T) {
	data, custom := t.TempDir(), t.TempDir()
	standard, err := logs.GetLogDir()
	require.NoError(t, err)
	hidden, err := mxcHidden(&config.Config{DataDir: data, Logging: &config.LogConfig{LogDir: custom}})
	require.NoError(t, err)
	assert.Subset(t, hidden, []string{data, standard, custom})
}

func TestMXCNetworkMode(t *testing.T) {
	for mode, want := range map[string]sandbox.MXCNetwork{
		"": sandbox.MXCNetworkNoLoopback, "bridge": sandbox.MXCNetworkNoLoopback,
		"host": sandbox.MXCNetworkHost, "none": sandbox.MXCNetworkNone,
	} {
		got, err := mxcNetworkMode(&config.DockerIsolationConfig{NetworkMode: mode}, &config.ServerConfig{})
		require.NoError(t, err)
		assert.Equal(t, want, got, mode)
	}
	got, err := mxcNetworkMode(&config.DockerIsolationConfig{NetworkMode: "host"},
		&config.ServerConfig{Isolation: &config.IsolationConfig{NetworkMode: "none"}})
	require.NoError(t, err)
	assert.Equal(t, sandbox.MXCNetworkNone, got, "the server's own setting wins")
}
