//go:build linux || darwin

package core

import (
	"context"
	"net"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// blockInspect makes the next `docker inspect` wait until release is called.
// blocked is closed once it waits.
func (fd *fakeDocker) blockInspect(t *testing.T) (blocked <-chan struct{}, release func()) {
	t.Helper()
	blockedPath, releasePath := fd.runCIDPath+".blocked", fd.runCIDPath+".release"
	require.NoError(t, syscall.Mkfifo(blockedPath, 0o600))
	require.NoError(t, syscall.Mkfifo(releasePath, 0o600))
	ch := make(chan struct{})
	go func() {
		_, _ = os.ReadFile(blockedPath) // returns once inspect has written to it
		_ = os.Remove(blockedPath)      // later inspects do not wait
		close(ch)
	}()
	return ch, func() { _ = os.WriteFile(releasePath, []byte("go\n"), 0o600) }
}

// signInStartDuringCleanup leaves c with a kept sign-in child that died, its
// port free, and runs StartLauncherForSignIn. While the start checks the
// dead child's container (with c.mu released), it calls during, then lets the
// start go on, and returns the start's result.
func signInStartDuringCleanup(t *testing.T, during func(c *Client, fd *fakeDocker, addr string)) (*Client, *fakeDocker, error) {
	t.Helper()
	fd := installFakeDocker(t, nil)
	fd.runWritesCID(t, launchedCID)
	addr := freeAddr(t)
	c, _ := newLaunchedDockerClient(t, addr, 20*time.Second) // a loaded macOS runner needs more than 5 s
	c.config.Enabled = true

	lnCh := listenOnceRunStarts(fd, addr)
	c.mu.Lock()
	err := c.connectWithLauncher(context.Background())
	h := c.launcherHandle
	cidFile := c.launcherCIDFile
	c.launcherKeptForSignIn = true
	c.mu.Unlock()
	ln := <-lnCh
	require.NotNil(t, ln)
	require.NoError(t, err)
	// The URL answers as soon as `docker run` has started, which can be
	// before it has written its --cidfile. Killed in that gap, the child
	// leaves no container to check and the start relaunches at once (#2258).
	require.Eventually(t, func() bool {
		raw, _ := os.ReadFile(cidFile)
		return len(raw) > 0
	}, 30*time.Second, 10*time.Millisecond, "docker run never wrote its cidfile")

	require.NoError(t, h.Kill()) // the kept child dies; its container stays
	<-h.Done()
	require.NoError(t, ln.Close()) // the port is free: a relaunch would go ahead

	blocked, release := fd.blockInspect(t)
	started := make(chan error, 1)
	go func() { started <- c.StartLauncherForSignIn(context.Background()) }()
	select {
	case <-blocked:
	case <-time.After(30 * time.Second):
		t.Fatal("the sign-in start never checked the dead child's container")
	}
	during(c, fd, addr)
	release()

	select {
	case err = <-started:
	case <-time.After(30 * time.Second):
		t.Fatal("the sign-in start did not return")
	}
	assert.Equal(t, removedLaunchedContainer, fd.mutationsOf(t, launchedCID), "the dead child's container is removed")
	return c, fd, err
}

func runCount(t *testing.T, fd *fakeDocker) int {
	t.Helper()
	runs := 0
	for _, line := range fd.invocations(t) {
		if strings.HasPrefix(line, "run ") {
			runs++
		}
	}
	return runs
}

// A disconnect in that window has nothing to stop, so the start must not
// launch the command again afterwards: the user disconnected the server.
func TestStartLauncherForSignIn_DisconnectDuringCleanupCancelsRelaunch(t *testing.T) {
	c, fd, err := signInStartDuringCleanup(t, func(c *Client, _ *fakeDocker, _ string) { require.NoError(t, c.Disconnect()) })
	require.ErrorIs(t, err, errLaunchAbandoned)
	assert.Equal(t, 1, runCount(t, fd), "the command must not run again after the disconnect")
	c.mu.RLock()
	assert.Nil(t, c.launcherHandle)
	c.mu.RUnlock()
}

// A reconnect's disconnect (the 60 s connect sweep, a retry) in that window
// is followed by a connect anyway: the sign-in start still relaunches.
func TestStartLauncherForSignIn_DisconnectForReconnectDuringCleanupRelaunches(t *testing.T) {
	var lnCh <-chan net.Listener
	c, fd, err := signInStartDuringCleanup(t, func(c *Client, fd *fakeDocker, addr string) {
		require.NoError(t, c.DisconnectForReconnect())
		lnCh = listenOnceRunsStart(fd, addr, 2)
	})
	ln := <-lnCh
	if ln != nil {
		t.Cleanup(func() { _ = ln.Close() })
	}
	if err != nil {
		t.Logf("relaunch failed; test listener up: %v; docker invocations:\n%s", ln != nil, strings.Join(fd.invocations(t), "\n"))
	}
	require.NoError(t, err)
	assert.Equal(t, 2, runCount(t, fd))
	c.mu.RLock()
	assert.NotNil(t, c.launcherHandle)
	assert.True(t, c.launcherKeptForSignIn)
	c.mu.RUnlock()
	t.Cleanup(func() { _ = c.Disconnect() })
}
