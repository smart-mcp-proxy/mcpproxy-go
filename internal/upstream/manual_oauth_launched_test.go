package upstream

import (
	"context"
	"net"
	"os"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/oauth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/secret"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/core"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/types"
)

// A login on a server mcpproxy launches starts its command first, so the
// login can read the server's metadata, but never the command of a
// quarantined or disabled server; a command that fails to start is the
// login's error instead of the "connection refused" it would cause.
func TestStartManualOAuth_LaunchedServerCommand(t *testing.T) {
	t.Setenv("MCPPROXY_DISABLE_OAUTH", "")
	t.Setenv("HEADLESS", "1")
	db, err := storage.NewBoltDB(t.TempDir(), zap.NewNop().Sugar())
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	var launches atomic.Int32
	t.Cleanup(core.SetLaunchObserverForTest(func(string, string) { launches.Add(1) }))

	m := NewManager(zap.NewNop(), &config.Config{}, db, secret.NewTestWildcardResolver(), nil)
	t.Cleanup(func() { m.shutdownCancel() })

	for _, tc := range []struct {
		name                 string
		enabled, quarantined bool
		headers              map[string]string
	}{
		{"quarantined", true, true, nil},
		{"disabled", false, false, nil},
		// A login the guard refuses (a secret it cannot resolve) runs nothing.
		{"refused", true, false, map[string]string{"X-Token": "${env:LAUNCH_TEST_UNSET_LOGIN_SECRET_7F3A}"}},
		{"enabled", true, false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			launches.Store(0)
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			port := ln.Addr().(*net.TCPAddr).Port
			require.NoError(t, ln.Close())

			name := "launched-login-" + tc.name
			t.Cleanup(func() {
				if mgr := oauth.GetGlobalCallbackManager(); mgr != nil {
					_ = mgr.StopCallbackServer(name)
				}
			})
			// The command exits at once without serving.
			require.NoError(t, m.AddServerConfig(name, &config.ServerConfig{
				Name: name, Protocol: "http", Enabled: tc.enabled, Quarantined: tc.quarantined,
				URL:     "http://127.0.0.1:" + strconv.Itoa(port) + "/mcp",
				Command: os.Args[0], Args: []string{"-test.run=^$"}, Headers: tc.headers,
			}))

			_, err = m.StartManualOAuthQuick(name)
			if tc.name == "enabled" {
				assert.EqualValues(t, 1, launches.Load(), "the login starts the command first")
				require.Error(t, err)
				assert.True(t, core.IsLaunchError(err), "the launch failure must be the login's error: %v", err)
				assert.Contains(t, err.Error(), "the command exited")
				return
			}
			assert.Zero(t, launches.Load(), "a login must not run this server's command")
			assert.False(t, core.IsLaunchError(err), "%v", err)
			if tc.name == "refused" {
				require.Error(t, err)
			}
		})
	}
}

// No connect path starts the command of a quarantined server: not the config
// commit's (boot, add, edit), a restart's or the retry after a sign-in. The
// supervisor's connect of a server it exempted for inspection does.
func TestQuarantinedLaunchedServer_RunsOnlyForInspection(t *testing.T) {
	var launches atomic.Int32
	t.Cleanup(core.SetLaunchObserverForTest(func(string, string) { launches.Add(1) }))

	m := NewManager(zap.NewNop(), &config.Config{}, nil, secret.NewTestWildcardResolver(), nil)
	t.Cleanup(func() { m.shutdownCancel() })

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := ln.Addr().(*net.TCPAddr).Port
	require.NoError(t, ln.Close())

	cfg := &config.ServerConfig{Name: "quarantined-launch", Protocol: "http", Enabled: true, Quarantined: true,
		URL:     "http://127.0.0.1:" + strconv.Itoa(port) + "/mcp",
		Command: os.Args[0], Args: []string{"-test.run=^$"}}
	m.AdvanceGenerations([]GenerationChange{present(cfg.Name, 1, cfg)})
	require.NoError(t, m.AddServerAt(cfg.Name, cfg, 1))
	inst, ok := m.GetClient(cfg.Name)
	require.True(t, ok, "the instance is installed for review")
	assert.Zero(t, launches.Load(), "a quarantined server's command must not run")

	// A restart connects the instance it installed through ConnectInstance.
	require.NoError(t, m.ConnectInstance(cfg.Name, inst))
	assert.Zero(t, launches.Load(), "a restart must not run it either")
	assert.NotEqual(t, types.StateError, inst.GetConnectionInfo().State, "skipped, not failed: the server stays held for review")

	// The retry after a sign-in.
	require.NoError(t, m.retryConnection(cfg.Name, inst.CredentialBinding(), false))
	// The retry connects in the background.
	assert.Never(t, func() bool { return inst.GetConnectionInfo().State == types.StateError },
		time.Second, 20*time.Millisecond, "the retry must be skipped, not fail")
	assert.Zero(t, launches.Load(), "a retry must not run it either")

	// The supervisor's connect of a server it exempted for inspection does.
	_ = m.ConnectServerAt(context.Background(), cfg.Name, 1)
	assert.EqualValues(t, 1, launches.Load(), "an inspection connect runs it")
}
