//go:build linux || darwin

package core

import (
	"context"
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

// The sign-in start finds its kept child dead and removes the child's
// container with c.mu released. A disconnect in that window has nothing to
// stop, so the start must not launch the command again afterwards: the user
// disconnected the server.
func TestStartLauncherForSignIn_DisconnectDuringCleanupCancelsRelaunch(t *testing.T) {
	fd := installFakeDocker(t, nil)
	fd.runWritesCID(t, launchedCID)
	addr := freeAddr(t)
	c, _ := newLaunchedDockerClient(t, addr, 5*time.Second)
	c.config.Enabled = true

	lnCh := listenOnceRunStarts(fd, addr)
	c.mu.Lock()
	err := c.connectWithLauncher(context.Background())
	h := c.launcherHandle
	c.launcherKeptForSignIn = true
	c.mu.Unlock()
	ln := <-lnCh
	require.NotNil(t, ln)
	require.NoError(t, err)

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
	require.NoError(t, c.Disconnect())
	release()

	select {
	case err = <-started:
	case <-time.After(30 * time.Second):
		t.Fatal("the sign-in start did not return")
	}
	require.ErrorIs(t, err, errLaunchAbandoned)
	runs := 0
	for _, line := range fd.invocations(t) {
		if strings.HasPrefix(line, "run ") {
			runs++
		}
	}
	assert.Equal(t, 1, runs, "the command must not run again after the disconnect")
	assert.Equal(t, removedLaunchedContainer, fd.mutationsOf(t, launchedCID), "the dead child's container is still removed")
	c.mu.RLock()
	assert.Nil(t, c.launcherHandle)
	c.mu.RUnlock()
}
