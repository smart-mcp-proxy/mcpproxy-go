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

// failedLaunchWait is how long a launch whose URL never answers is given. The
// fake docker must have written its --cidfile by then, also on a loaded
// machine.
const failedLaunchWait = 2 * time.Second

// deadAddr is the address of a launch that must fail because nothing answers.
// Unlike a freeAddr port, a port below the ephemeral range is not handed to
// another test process while the launch waits, which would make it succeed.
const deadAddr = "127.0.0.1:1"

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

// listenOnceRunStarts listens on addr once `docker run` runs its container,
// standing in for the container's published port: the port check before the
// launch sees it free, and, as with Docker, the port answers only after the
// --cidfile was written. Needs runWritesCID. Receive the listener on the test goroutine.
func listenOnceRunStarts(fd *fakeDocker, addr string) <-chan net.Listener {
	return listenOnceRunsStart(fd, addr, 1)
}

// listenOnceRunsStart is listenOnceRunStarts for the n-th `docker run`.
func listenOnceRunsStart(fd *fakeDocker, addr string, n int) <-chan net.Listener {
	ch := make(chan net.Listener, 1)
	go func() {
		defer close(ch)
		// A loaded machine can be slow to start the fake docker, and the
		// address can be briefly busy: wait and retry on a deadline, not a
		// fixed number of polls.
		for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); {
			raw, _ := os.ReadFile(fd.runCIDPath + ".ready")
			if strings.Count(string(raw), "\n") >= n {
				if ln, err := net.Listen("tcp", addr); err == nil {
					ch <- ln
					return
				}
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
	c, _ := newLaunchedDockerClient(t, deadAddr, failedLaunchWait)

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
	c, _ := newLaunchedDockerClient(t, deadAddr, failedLaunchWait)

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
	c, logs := newLaunchedDockerClient(t, deadAddr, failedLaunchWait)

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
	c, logs := newLaunchedDockerClient(t, deadAddr, failedLaunchWait)

	c.mu.Lock()
	err := c.connectWithLauncher(context.Background())
	c.mu.Unlock()
	require.Error(t, err)
	assert.Empty(t, fd.mutationsOf(t, foreignCID))
	assert.Equal(t, 1, logs.FilterMessage("the container id file of the server's command names a container it did not start; leaving it alone").Len())
}

// launcherDirForTest points the data directory at a fresh one and returns
// its launcher directory, created.
func launcherDirForTest(t *testing.T) string {
	t.Helper()
	dataDirMu.Lock()
	prev := dataDir
	dataDirMu.Unlock()
	SetInstanceDataDir(t.TempDir())
	t.Cleanup(func() { SetInstanceDataDir(prev) })
	dir := launcherRecordDir()
	require.NoError(t, os.MkdirAll(dir, 0o700))
	return dir
}

// writeLauncherRecord writes rec as the record of server docker-http in dir.
func writeLauncherRecord(t *testing.T, dir string, rec launcher.OrphanRecord) string {
	t.Helper()
	b, err := json.Marshal(rec)
	require.NoError(t, err)
	path := filepath.Join(dir, "docker-http.json")
	require.NoError(t, os.WriteFile(path, b, 0o600))
	return path
}

// mcpproxy died while a `docker run` server ran: the next start removes the
// container along with the docker client, unless its owner still runs.
func TestReapLauncherRecord_RemovesTheContainerOfADeadRun(t *testing.T) {
	fd := installFakeDocker(t, nil)
	dir := launcherDirForTest(t)
	cidFile := filepath.Join(dir, launcherCIDPrefix+"1.txt")
	require.NoError(t, os.WriteFile(cidFile, []byte(launchedCID), 0o600))
	fd.created(t, launchedCID, cidFile)

	live, ok := launcher.RecordFor(os.Getpid()) // its owner (this process) still runs
	require.True(t, ok)
	live.CIDFile = cidFile
	path := writeLauncherRecord(t, dir, live)
	reapLauncherRecord(path, zap.NewNop())
	assert.Empty(t, fd.mutationsOf(t, launchedCID), "a live owner still manages the container")
	assert.FileExists(t, cidFile)

	path = writeLauncherRecord(t, dir, launcher.OrphanRecord{CIDFile: cidFile}) // no child: spent
	reapLauncherRecord(path, zap.NewNop())
	assert.Equal(t, removedLaunchedContainer, fd.mutationsOf(t, launchedCID))
	assert.NoFileExists(t, cidFile)
	assert.NoFileExists(t, path)
}

// The record lives where a container that mounts the directory could write
// it: a cidfile path pointing anywhere but our own cidfiles is ignored, and
// nothing it names is read, touched or deleted.
func TestReapLauncherRecord_IgnoresACidfileNotOurs(t *testing.T) {
	fd := installFakeDocker(t, nil)
	dir := launcherDirForTest(t)
	elsewhere := filepath.Join(t.TempDir(), launcherCIDPrefix+"1.txt")
	wrongName := filepath.Join(dir, "precious.txt")
	for _, f := range []string{elsewhere, wrongName} {
		require.NoError(t, os.WriteFile(f, []byte(launchedCID), 0o600))
		fd.created(t, launchedCID, f)

		path := writeLauncherRecord(t, dir, launcher.OrphanRecord{CIDFile: f})
		reapLauncherRecord(path, zap.NewNop())
		assert.FileExists(t, f, "a file the record names outside our cidfiles is never deleted")
		assert.NoFileExists(t, path, "the spent record goes")
	}
	assert.Empty(t, fd.invocations(t), "docker is never run for such a record")
}

// When Docker cannot say what became of the container (a deadline, a daemon
// that is down), the cidfile is the only handle on it: teardown keeps it, and
// so does the next start's sweep, record included, for a later try.
func TestLaunchedContainer_UncheckedContainerKeepsItsCidfile(t *testing.T) {
	fd := installFakeDocker(t, nil)
	fd.runWritesCID(t, launchedCID)
	fd.failVerbs(t, "inspect")
	c, logs := newLaunchedDockerClient(t, deadAddr, failedLaunchWait)

	c.mu.Lock()
	err := c.connectWithLauncher(context.Background())
	c.mu.Unlock()
	require.Error(t, err)
	assert.Empty(t, fd.mutationsOf(t, launchedCID))
	assert.Equal(t, 2, logs.FilterMessage("could not check the container of the server's command; will try again").FilterLevelExact(zap.WarnLevel).Len(),
		"tried before the docker client stopped, and again after")
	cidFiles, _ := filepath.Glob(filepath.Join(launcherRecordDir(), launcherCIDPrefix+"*"))
	require.Len(t, cidFiles, 1, "the cidfile stays for the next start")

	path := writeLauncherRecord(t, launcherRecordDir(), launcher.OrphanRecord{CIDFile: cidFiles[0]})
	reapLauncherRecord(path, zap.NewNop())
	assert.FileExists(t, cidFiles[0])
	assert.FileExists(t, path, "the record stays too, so the next start tries again")

	require.NoError(t, os.Remove(fd.failPath)) // Docker answers again
	reapLauncherRecord(path, zap.NewNop())
	assert.Equal(t, removedLaunchedContainer, fd.mutationsOf(t, launchedCID))
	assert.NoFileExists(t, cidFiles[0])
	assert.NoFileExists(t, path)
}

func TestIsFullContainerID(t *testing.T) {
	assert.True(t, isFullContainerID(launchedCID))
	for _, s := range []string{"", "--help", launchedCID[:63], strings.ToUpper(launchedCID), launchedCID + "0", "g" + launchedCID[1:], "users-own-name"} {
		assert.False(t, isFullContainerID(s), "%q", s)
	}
}

// A cidfile holding anything but a container id (here a name, as a container
// that rewrote it could) makes docker run with nothing: not even inspect.
func TestLauncherDockerRun_NonIDCidfileRunsNoDocker(t *testing.T) {
	fd := installFakeDocker(t, nil)
	fd.runWritesCID(t, "users-own-name")
	c, logs := newLaunchedDockerClient(t, deadAddr, failedLaunchWait)

	c.mu.Lock()
	err := c.connectWithLauncher(context.Background())
	c.mu.Unlock()
	require.Error(t, err)
	for _, line := range fd.invocations(t) {
		assert.False(t, strings.HasPrefix(line, "inspect ") || strings.HasPrefix(line, "stop ") || strings.HasPrefix(line, "rm "), "docker ran: %s", line)
	}
	assert.Equal(t, 1, logs.FilterMessage("the container id file of the server's command holds no container id; leaving containers alone").Len())
}
