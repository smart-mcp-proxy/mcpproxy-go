package core

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/secureenv"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/launcher"
)

// A user's `docker run` launched for an HTTP URL carries no mcpproxy label or
// name, so only the cidfile says which container it started. Stopping the
// docker client alone left that container running. Every teardown of the
// launched child must stop and remove it, and only it.

const (
	launchedCID = "c0ffee0123456789abcdef0123456789abcdef0123456789abcdef0123456789"
	foreignCID  = "f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0"
)

// newLaunchedDockerClient returns a client for a user's `docker run` behind
// an HTTP URL on a free port, with its main log observed, and a private
// launcher directory (the cidfile lives there).
func newLaunchedDockerClient(t *testing.T, addr string, wait time.Duration) (*Client, *observer.ObservedLogs) {
	t.Helper()
	dataDirMu.Lock()
	prev := dataDir
	dataDirMu.Unlock()
	SetInstanceDataDir(t.TempDir())
	t.Cleanup(func() { SetInstanceDataDir(prev) })
	c, mainLogs, _ := newOwnershipClient("docker-http", &config.ServerConfig{
		Protocol:            "http",
		URL:                 "http://" + addr + "/mcp",
		Command:             "docker",
		Args:                []string{"run", "--rm", "-p", addr + ":8000", "mcp/example"},
		Env:                 map[string]string{"MCPPROXY_FAKE_DOCKER_MARK": "server-env"},
		LauncherWaitTimeout: config.Duration(wait),
	})
	c.envManager = secureenv.NewManager(nil)
	return c, mainLogs
}

// freeAddr returns a loopback address nothing listens on.
func freeAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := l.Addr().String()
	require.NoError(t, l.Close())
	return addr
}

// listenOnceRunStarts listens on addr once `docker run` has started, standing
// in for the container's published port: the port check before the launch
// sees it free. Receive the listener on the test goroutine.
func listenOnceRunStarts(fd *fakeDocker, addr string) <-chan net.Listener {
	ch := make(chan net.Listener, 1)
	go func() {
		defer close(ch)
		for i := 0; i < 1000; i++ {
			raw, _ := os.ReadFile(fd.logPath)
			if strings.Contains(string(raw), "run ") {
				if ln, err := net.Listen("tcp", addr); err == nil {
					ch <- ln
				}
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	return ch
}

// launchReachable launches c and waits until its URL answers.
func launchReachable(t *testing.T, c *Client, fd *fakeDocker, addr string) launcher.Handle {
	t.Helper()
	lnCh := listenOnceRunStarts(fd, addr)
	c.mu.Lock()
	err := c.connectWithLauncher(context.Background())
	h := c.launcherHandle
	c.mu.Unlock()
	if ln := <-lnCh; ln != nil {
		t.Cleanup(func() { _ = ln.Close() })
	}
	require.NoError(t, err)
	require.NotNil(t, h)
	return h
}

// indexOf returns the position of the first invocation line equal to line.
func indexOf(lines []string, line string) int {
	for i, l := range lines {
		if l == line {
			return i
		}
	}
	return -1
}

var removedLaunchedContainer = []string{"stop --time 3 " + launchedCID, "rm -f " + launchedCID}

func TestLauncherDockerRun_DisconnectRemovesTheContainer(t *testing.T) {
	fd := installFakeDocker(t, nil)
	fd.runWritesCID(t, launchedCID)
	addr := freeAddr(t)
	c, _ := newLaunchedDockerClient(t, addr, 10*time.Second)
	h := launchReachable(t, c, fd, addr)

	c.mu.Lock()
	c.launcherKeptForSignIn = true
	cidFile := c.launcherCIDFile
	c.mu.Unlock()
	assert.Equal(t, launcherRecordDir(), filepath.Dir(cidFile), "the cidfile lives in the private launcher directory")

	require.NoError(t, c.DisconnectForReconnect())
	assert.Empty(t, fd.mutationsOf(t, launchedCID), "the container a sign-in talks to must survive the disconnect before the reconnect")

	require.NoError(t, c.Disconnect())
	assert.Equal(t, removedLaunchedContainer, fd.mutationsOf(t, launchedCID))
	lines := fd.invocations(t)
	assert.Less(t, indexOf(lines, "stop --time 3 "+launchedCID), indexOf(lines, "TERM"),
		"the container is stopped before the docker client:\n%s", strings.Join(lines, "\n"))
	assert.Equal(t, []string{"server-env"}, fd.stopEnv(t), "docker stop runs with the launch's environment")
	assert.NoFileExists(t, cidFile)
	select {
	case <-h.Done():
	case <-time.After(15 * time.Second):
		t.Fatal("Disconnect must stop the docker client")
	}
}

func TestLauncherDockerRun_FailedLaunchRemovesTheContainer(t *testing.T) {
	fd := installFakeDocker(t, nil)
	fd.runWritesCID(t, launchedCID)
	c, _ := newLaunchedDockerClient(t, freeAddr(t), 300*time.Millisecond)

	c.mu.Lock()
	err := c.connectWithLauncher(context.Background())
	c.mu.Unlock()
	require.Error(t, err, "nothing answers on the URL")
	assert.Equal(t, removedLaunchedContainer, fd.mutationsOf(t, launchedCID))
}

// The docker client wrote the cidfile only while it was being stopped (it
// created the container then): the container is removed all the same.
func TestLauncherDockerRun_LateCidfileStillRemoved(t *testing.T) {
	fd := installFakeDocker(t, nil)
	fd.runWritesCID(t, launchedCID)
	fd.runWritesCIDLate(t)
	c, _ := newLaunchedDockerClient(t, freeAddr(t), 300*time.Millisecond)

	c.mu.Lock()
	err := c.connectWithLauncher(context.Background())
	c.mu.Unlock()
	require.Error(t, err)
	assert.Equal(t, removedLaunchedContainer, fd.mutationsOf(t, launchedCID))
}

func TestLauncherDockerRun_FailedStopStillRemoves(t *testing.T) {
	fd := installFakeDocker(t, nil)
	fd.runWritesCID(t, launchedCID)
	fd.failVerbs(t, "stop")
	c, logs := newLaunchedDockerClient(t, freeAddr(t), 300*time.Millisecond)

	c.mu.Lock()
	err := c.connectWithLauncher(context.Background())
	c.mu.Unlock()
	require.Error(t, err)
	assert.Equal(t, removedLaunchedContainer, fd.mutationsOf(t, launchedCID))
	assert.Equal(t, 1, logs.FilterMessage("could not stop the container of the server's command").FilterLevelExact(zap.WarnLevel).Len())
}

// A sign-in child whose docker client exited: the next connect removes its
// container before it launches again.
func TestLauncherDockerRun_ExitedSignInChildContainerRemovedOnReconnect(t *testing.T) {
	fd := installFakeDocker(t, nil)
	fd.runWritesCID(t, launchedCID)
	addr := freeAddr(t)
	c, _ := newLaunchedDockerClient(t, addr, 10*time.Second)
	h := launchReachable(t, c, fd, addr)
	c.mu.Lock()
	c.launcherKeptForSignIn = true
	c.mu.Unlock()

	require.NoError(t, h.Kill()) // SIGKILL: the client exits, the container stays
	<-h.Done()
	fd.runWritesCID(t, foreignCID)

	c.mu.Lock()
	_ = c.connectWithLauncher(context.Background()) // the test still holds the port: this launch fails
	c.mu.Unlock()
	assert.Equal(t, removedLaunchedContainer, fd.mutationsOf(t, launchedCID))
}

// Code in the container could rewrite the cidfile with another container's
// id: that container is left alone.
func TestLauncherDockerRun_ForgedCidfileLeavesOtherContainerAlone(t *testing.T) {
	fd := installFakeDocker(t, nil)
	fd.runWritesCID(t, launchedCID)
	fd.runForgesCID(t, foreignCID, "/elsewhere/other.cid")
	c, logs := newLaunchedDockerClient(t, freeAddr(t), 300*time.Millisecond)

	c.mu.Lock()
	err := c.connectWithLauncher(context.Background())
	c.mu.Unlock()
	require.Error(t, err)
	assert.Empty(t, fd.mutationsOf(t, foreignCID))
	assert.Equal(t, 1, logs.FilterMessage("the container id file of the server's command names a container it did not start; leaving it alone").Len())
}

// mcpproxy died while a `docker run` server ran: the next start removes the
// container along with the docker client, unless its owner still runs.
func TestReapLauncherRecord_RemovesTheContainerOfADeadRun(t *testing.T) {
	fd := installFakeDocker(t, nil)
	dir := t.TempDir()
	cidFile := filepath.Join(dir, "mcpproxy-cid-1.txt")
	require.NoError(t, os.WriteFile(cidFile, []byte(launchedCID), 0o600))
	fd.created(t, launchedCID, cidFile)

	live, ok := launcher.RecordFor(os.Getpid()) // its owner (this process) still runs
	require.True(t, ok)
	live.CIDFile = cidFile
	writeRecord := func(rec launcher.OrphanRecord) string {
		b, err := json.Marshal(rec)
		require.NoError(t, err)
		path := filepath.Join(dir, "docker-http.json")
		require.NoError(t, os.WriteFile(path, b, 0o600))
		return path
	}
	path := writeRecord(live)
	reapLauncherRecord(path, zap.NewNop())
	assert.Empty(t, fd.mutationsOf(t, launchedCID), "a live owner still manages the container")
	assert.FileExists(t, cidFile)

	path = writeRecord(launcher.OrphanRecord{CIDFile: cidFile}) // no child: spent
	reapLauncherRecord(path, zap.NewNop())
	assert.Equal(t, removedLaunchedContainer, fd.mutationsOf(t, launchedCID))
	assert.NoFileExists(t, cidFile)
	assert.NoFileExists(t, path)
}

func TestSameFileName(t *testing.T) {
	ours := `C:\Users\me\.mcpproxy\launcher\mcpproxy-cid-123.txt`
	assert.True(t, sameFileName("/mnt/c/Users/me/.mcpproxy/launcher/mcpproxy-cid-123.txt", ours), "a WSL docker reports the path translated")
	assert.True(t, sameFileName(ours, ours))
	assert.False(t, sameFileName("/tmp/mcpproxy-cid-124.txt", ours))
	assert.False(t, sameFileName("", ours))
	assert.False(t, sameFileName("/a/", "/b/"))
}
