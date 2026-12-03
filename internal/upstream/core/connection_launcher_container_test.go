package core

import (
	"context"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/secureenv"
)

// A user's `docker run` launched for an HTTP URL carries no mcpproxy label or
// name, so only the cidfile says which container it started. Stopping the
// docker client alone left that container running: a disable or a removal
// (Disconnect) must stop and remove it, and the disconnect before the
// reconnect of a server waiting for sign-in must keep it.
func TestLauncherDockerRun_DisconnectRemovesTheContainer(t *testing.T) {
	const cid = "c0ffee" + "0123456789abcdef0123456789abcdef0123456789abcdef0123456789"
	fd := installFakeDocker(t, []fakeContainer{{ID: cid, Name: "users-own-name", Image: "mcp/example", Status: "Up 1 second"}})
	fd.runWritesCID(t, cid)

	// A free port nothing listens on yet: the port check before the launch
	// must pass. The test listens once `docker run` has started, standing in
	// for the container's published port.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := l.Addr().String()
	require.NoError(t, l.Close())
	go func() {
		for i := 0; i < 500; i++ {
			for _, line := range fd.invocations(t) {
				if strings.HasPrefix(line, "run ") {
					if ln, err := net.Listen("tcp", addr); err == nil {
						t.Cleanup(func() { _ = ln.Close() })
					}
					return
				}
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()

	c, _, _ := newOwnershipClient("docker-http", &config.ServerConfig{
		Protocol:            "http",
		URL:                 "http://" + addr + "/mcp",
		Command:             "docker",
		Args:                []string{"run", "--rm", "-p", addr + ":8000", "mcp/example"},
		LauncherWaitTimeout: config.Duration(10 * time.Second),
	})
	c.envManager = secureenv.NewManager(nil)

	c.mu.Lock()
	err = c.connectWithLauncher(context.Background())
	c.launcherKeptForSignIn = true
	h := c.launcherHandle
	c.mu.Unlock()
	require.NoError(t, err)
	require.NotNil(t, h)

	require.NoError(t, c.DisconnectForReconnect())
	assert.Empty(t, fd.mutationsOf(t, cid), "the container a sign-in talks to must survive the disconnect before the reconnect")

	require.NoError(t, c.Disconnect())
	assert.Equal(t, []string{"stop --time 3 " + cid, "rm -f " + cid}, fd.mutationsOf(t, cid),
		"Disconnect must stop and remove the container the cidfile names")
	select {
	case <-h.Done():
	case <-time.After(15 * time.Second):
		t.Fatal("Disconnect must stop the docker client")
	}
}
