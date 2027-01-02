package core

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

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
		launchConfig: &config.Config{DataDir: t.TempDir()},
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

// A child that was kept for a sign-in started before the global mode changed.
// The connect after the sign-in must not go to that unconfined process.
func TestMXCReplacesAChildKeptForSignIn(t *testing.T) {
	t.Setenv("MXC_BIN_DIR", t.TempDir())
	port := strconv.Itoa(freeLoopbackPort(t))
	c := newRetireCoreClient(t, &config.ServerConfig{
		Name: "kept", Protocol: "http", Enabled: true, URL: "http://127.0.0.1:" + port + "/mcp",
		Command: os.Args[0], Args: []string{"-test.run=^TestLauncherOAuthServerHelper$"},
		Env: map[string]string{launcherOAuthHelperPort: port},
	}, nil)
	t.Cleanup(func() { _ = c.Disconnect() })
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	require.NoError(t, c.StartLauncherForSignIn(ctx))
	child := c.launcherHandle

	c.SetGlobalConfig(&config.Config{
		DataDir:         t.TempDir(),
		DockerIsolation: &config.DockerIsolationConfig{Mode: config.IsolationModeMXC, NetworkMode: "host"},
	})
	require.ErrorContains(t, c.Connect(ctx), "the server was not started")
	select {
	case <-child.Done():
	case <-time.After(15 * time.Second):
		t.Fatal("the unconfined child still runs")
	}
}

// A refused start must not change what is reported for another server.
func TestMXCStateBelongsToOneServer(t *testing.T) {
	running, _ := newMXCTestClient(t)
	refused, _ := newMXCTestClient(t)
	running.runsInMXC.Store(true)
	refused.runsInMXC.Store(true)
	require.Error(t, refused.connectStdio(context.Background()))
	assert.False(t, refused.RunsInMXC())
	assert.True(t, running.RunsInMXC())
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
		"unknown folders": {func(c *Client) { c.launchConfig = nil }, false, "own folders are not known"},
	} {
		t.Run(name, func(t *testing.T) {
			c, _ := newMXCTestClient(t)
			tc.change(c)
			_, err := c.mxcCommand(context.Background(), os.Environ(), tc.listens)
			require.ErrorContains(t, err, tc.want)
		})
	}
}

func TestMXCHidesFoldersAndKeys(t *testing.T) {
	data, custom, certs, audit := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
	key := filepath.Join(t.TempDir(), "tls.key")
	standard, err := logs.GetLogDir()
	require.NoError(t, err)
	home, err := os.UserHomeDir()
	require.NoError(t, err)
	hidden, err := mxcHidden(&config.Config{
		DataDir:  data,
		Logging:  &config.LogConfig{LogDir: custom},
		TLS:      &config.TLSConfig{CertsDir: certs, KeyFile: key},
		AuditLog: &config.AuditLogConfig{Path: filepath.Join(audit, "audit.log")},
	})
	require.NoError(t, err)
	assert.Subset(t, hidden, []string{
		data, filepath.Join(home, config.DefaultDataDir), standard, custom, certs, audit, key,
	})
}

// The logger expands "~/", so the rule must name the same folder.
func TestMXCHidesLogsInTheHomeFolder(t *testing.T) {
	home, err := os.UserHomeDir()
	require.NoError(t, err)
	hidden, err := mxcHidden(&config.Config{DataDir: t.TempDir(), Logging: &config.LogConfig{LogDir: "~/proxy-logs"}})
	require.NoError(t, err)
	assert.Contains(t, hidden, filepath.Join(home, "proxy-logs"))
}

// A client that is kept after a hot reload still writes to the old log folder.
// No server may read it, also one that was added after the change.
func TestMXCHidesTheOldLogFolderAfterAReload(t *testing.T) {
	before, after := t.TempDir(), t.TempDir()
	newClient := func(name, logDir string) *Client {
		global := &config.Config{DataDir: t.TempDir(), Logging: &config.LogConfig{LogDir: logDir, Level: "info"}}
		c, err := NewClient(name, &config.ServerConfig{Name: name, Protocol: "stdio", Command: "unused"},
			zap.NewNop(), global.Logging, global, nil, nil)
		require.NoError(t, err)
		t.Cleanup(func() { _ = c.upstreamLogCloser.Close() })
		return c
	}
	kept, added := newClient("kept", before), newClient("added", after)
	kept.SetGlobalConfig(added.globalConfig)
	kept.adoptLiveConfig()
	kept.upstreamLogger.Info("after the reload")
	require.FileExists(t, filepath.Join(before, logs.ServerLogFilename("kept")))

	for _, c := range []*Client{kept, added} {
		hidden, err := mxcHidden(c.launchConfig)
		require.NoError(t, err)
		assert.Subset(t, hidden, []string{before, after}, c.config.Name)
	}
}

// A dotfiles setup links the config file to a file in another folder.
func TestMXCHidesTheTargetOfALinkedConfig(t *testing.T) {
	data, dotfiles := t.TempDir(), t.TempDir()
	target := filepath.Join(dotfiles, "real.json")
	require.NoError(t, os.WriteFile(target, []byte("{}"), 0o600))
	if err := os.Symlink(target, filepath.Join(data, config.ConfigFileName)); err != nil {
		t.Skip("this user cannot create file links: ", err)
	}
	dotfiles, err := filepath.EvalSymlinks(dotfiles)
	require.NoError(t, err)
	hidden, err := mxcHidden(&config.Config{DataDir: data})
	require.NoError(t, err)
	assert.Subset(t, hidden, []string{data, dotfiles})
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
