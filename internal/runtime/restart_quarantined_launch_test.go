package runtime

import (
	"net"
	"os"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/core"
)

// A restart of a quarantined server whose command mcpproxy launches (REST
// /servers/{id}/restart, management, MCP upstream_servers restart) must not
// run that command.
func TestRestartServer_DoesNotLaunchAQuarantinedServer(t *testing.T) {
	// The observer is process-wide: a server another test started may still
	// launch here, so count only this test's server.
	var launches atomic.Int32
	t.Cleanup(core.SetLaunchObserverForTest(func(server, _ string) {
		if server == "launched-q" {
			launches.Add(1)
		}
	}))

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := ln.Addr().(*net.TCPAddr).Port
	require.NoError(t, ln.Close())

	rt, _ := newSpec116Runtime(t, nil)
	sc := explicitServer(&config.ServerConfig{Name: "launched-q", Protocol: "http", Enabled: true, Quarantined: true,
		URL:     "http://127.0.0.1:" + strconv.Itoa(port) + "/mcp",
		Command: os.Args[0], Args: []string{"-test.run=^$"}})
	pr3Create(t, rt, sc)
	require.Eventually(t, func() bool { _, ok := rt.upstreamManager.GetClient("launched-q"); return ok },
		10*time.Second, 5*time.Millisecond)

	done := make(chan struct{}, 1)
	rt.SetWorkerActHooksForTest(nil, func(name string, _ int64) {
		if name == "launched-q" {
			select {
			case done <- struct{}{}:
			default:
			}
		}
	})
	t.Cleanup(func() { rt.SetWorkerActHooksForTest(nil, nil) })
	require.NoError(t, rt.RestartServer("launched-q"))
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the restart worker never ran")
	}
	assert.Zero(t, launches.Load(), "a restart must not run a quarantined server's command")
}
