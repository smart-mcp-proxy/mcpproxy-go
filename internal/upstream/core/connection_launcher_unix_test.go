//go:build unix

package core

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/launcher"
)

// spawnBackgroundingLauncher starts a launcher that backgrounds a TERM-immune
// long-lived descendant with redirected streams and exits (issue #1614).
func spawnBackgroundingLauncher(t *testing.T) (launcher.Handle, int) {
	t.Helper()
	pidFile := filepath.Join(t.TempDir(), "descendant.pid")
	cmd := exec.Command("/bin/sh", "-c",
		`(trap '' TERM; exec sleep 300) </dev/null >/dev/null 2>&1 & echo $! > "`+pidFile+`"`)
	h, err := launcher.Spawn(context.Background(), &launcher.Spec{Cmd: cmd, Name: "bg-1614", StopGrace: 200 * time.Millisecond}, zap.NewNop())
	require.NoError(t, err)
	var pid int
	require.Eventually(t, func() bool {
		b, err := os.ReadFile(pidFile)
		if err != nil {
			return false
		}
		pid, err = strconv.Atoi(strings.TrimSpace(string(b)))
		return err == nil
	}, 5*time.Second, 10*time.Millisecond)
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	return h, pid
}

func alive(pid int) bool {
	if syscall.Kill(pid, 0) != nil {
		return false
	}
	out, err := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return false
	}
	st := strings.TrimSpace(string(out))
	return st != "" && !strings.HasPrefix(st, "Z")
}

// giveUpHandle simulates Stop giving up (expired context) without taking the
// group down; Kill is counted and delegated so the test cleans up.
type giveUpHandle struct {
	launcher.Handle
	kills atomic.Int32
}

func (h *giveUpHandle) Stop(context.Context) error { return context.DeadlineExceeded }
func (h *giveUpHandle) Kill() error {
	h.kills.Add(1)
	return h.Handle.Kill()
}

// When Stop gives up, the teardown must hard-kill the group (#1614).
func TestStopLauncher_StopGivesUp_KillsGroup(t *testing.T) {
	h, pid := spawnBackgroundingLauncher(t)
	fake := &giveUpHandle{Handle: h}

	c := newStrategyTestClient()
	c.logger = zap.NewNop()
	c.launcherHandle = fake

	c.mu.Lock()
	child := c.takeLauncherLocked()
	c.mu.Unlock()
	child.stop(context.Background(), c.logger, "test")

	require.Equal(t, int32(1), fake.kills.Load(), "the teardown must Kill after Stop fails")
	require.Eventually(t, func() bool { return !alive(pid) },
		5*time.Second, 20*time.Millisecond, "descendant must not outlive launcher teardown")
}

// The wait-for-URL failure path must hard-kill the group when Stop gives up.
func TestConnectWithLauncher_WaitForURLFailure_StopGivesUp_Kills(t *testing.T) {
	fake := &giveUpHandle{}
	prev := launcherHandleWrapHook
	launcherHandleWrapHook = func(h launcher.Handle) launcher.Handle {
		fake.Handle = h
		return fake
	}
	defer func() { launcherHandleWrapHook = prev }()

	c := newRetireCoreClient(t, &config.ServerConfig{
		Name:                "launcher-waiturl-kill",
		URL:                 "http://" + closedPort(t) + "/mcp",
		Protocol:            "http",
		Command:             "/bin/sh",
		Args:                []string{"-c", "exec sleep 300"},
		LauncherWaitTimeout: config.Duration(300 * time.Millisecond),
		Enabled:             true,
	}, nil)

	c.mu.Lock()
	err := c.connectWithLauncher(context.Background())
	c.mu.Unlock()
	require.Error(t, err)
	require.Equal(t, int32(1), fake.kills.Load(), "wait-for-URL failure must Kill after Stop fails")
	require.Eventually(t, func() bool { return !alive(fake.Pid()) || fake.Pid() == 0 },
		5*time.Second, 20*time.Millisecond)
}

// A child that exits during the readiness wait fails the connect at once,
// with its exit status and last output, instead of after the whole wait
// with a "not reachable" dial error.
func TestConnectWithLauncher_ChildExits_FailsFastWithOutput(t *testing.T) {
	c := newRetireCoreClient(t, &config.ServerConfig{
		Name:                "launcher-exits",
		URL:                 "http://" + closedPort(t) + "/mcp",
		Protocol:            "http",
		Command:             "/bin/sh",
		Args:                []string{"-c", "echo 'error: GITHUB_TOKEN is not set' >&2; exit 3"},
		LauncherWaitTimeout: config.Duration(30 * time.Second),
		Enabled:             true,
	}, nil)

	start := time.Now()
	c.mu.Lock()
	err := c.connectWithLauncher(context.Background())
	c.mu.Unlock()
	require.Error(t, err)
	assert.Less(t, time.Since(start), 10*time.Second, "must not wait out launcher_wait_timeout")
	assert.Contains(t, err.Error(), "exit status 3")
	assert.Contains(t, err.Error(), "GITHUB_TOKEN is not set")
	assert.NotContains(t, err.Error(), "not reachable")
	assert.Nil(t, c.launcherHandle)
}

// A connected server whose child exits reports it through onLauncherExit as
// a LaunchError carrying the child's output, so the managed client can mark
// it failed and relaunch it instead of staying Ready.
func TestWatchLauncher_ChildExitReportsLaunchError(t *testing.T) {
	c := newRetireCoreClient(t, &config.ServerConfig{Name: "launcher-crash", Protocol: "http", URL: "http://" + closedPort(t) + "/mcp"}, nil)
	got := make(chan error, 1)
	c.SetOnLauncherExit(func() func(error) { return func(err error) { got <- err } })

	cmd := exec.Command("/bin/sh", "-c", "echo 'panic: out of memory' >&2; exit 4")
	h, err := launcher.Spawn(context.Background(), &launcher.Spec{Cmd: cmd, Name: "crash",
		LogSink: &loggerWriter{record: c.recordRecentStderr}}, zap.NewNop())
	require.NoError(t, err)
	c.mu.Lock()
	c.launcherHandle = h
	c.connected = true
	c.mu.Unlock()

	go c.watchLauncher(h)
	select {
	case err := <-got:
		assert.True(t, IsLaunchError(err), "want a LaunchError, got %T", err)
		assert.Contains(t, err.Error(), "exit status 4")
		assert.Contains(t, err.Error(), "panic: out of memory")
	case <-time.After(10 * time.Second):
		t.Fatal("onLauncherExit was not called")
	}
	assert.False(t, c.IsConnected())
}

// A child kept running for sign-in survives the reconnect's Disconnect and
// is the one the reconnect uses; a plain Disconnect still stops it.
func TestDisconnectForReconnect_ReusesChildKeptForSignIn(t *testing.T) {
	c := newRetireCoreClient(t, &config.ServerConfig{Name: "launcher-kept", Protocol: "http",
		URL: "http://" + closedPort(t) + "/mcp", Command: "/bin/sh", Args: []string{"-c", "exec sleep 300"}}, nil)
	h, err := launcher.Spawn(context.Background(), &launcher.Spec{Cmd: exec.Command("/bin/sh", "-c", "exec sleep 300"),
		Name: "kept", StopGrace: 200 * time.Millisecond}, zap.NewNop())
	require.NoError(t, err)
	t.Cleanup(func() { _ = h.Kill() })
	c.mu.Lock()
	c.launcherHandle = h
	c.launcherKeptForSignIn = true
	c.mu.Unlock()

	require.NoError(t, c.DisconnectForReconnect())
	select {
	case <-h.Done():
		t.Fatal("the child kept for sign-in was stopped by the reconnect")
	default:
	}

	c.mu.Lock()
	require.NoError(t, c.connectWithLauncher(context.Background()))
	reused := c.launcherHandle == h
	c.mu.Unlock()
	require.True(t, reused, "the reconnect must use the kept child, not spawn another")

	require.NoError(t, c.DisconnectForReconnect()) // no longer kept: stopped
	select {
	case <-h.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("a child that is not kept for sign-in must be stopped")
	}
}

func TestStartLauncherForSignIn_KeepsChildForTheReconnect(t *testing.T) {
	c := newRetireCoreClient(t, &config.ServerConfig{Name: "launcher-login", Protocol: "http", Enabled: true,
		URL: "http://" + closedPort(t) + "/mcp", Command: "/bin/sh", Args: []string{"-c", "exec sleep 300"}}, nil)
	h, err := launcher.Spawn(context.Background(), &launcher.Spec{Cmd: exec.Command("/bin/sh", "-c", "exec sleep 300"),
		Name: "login", StopGrace: 200 * time.Millisecond}, zap.NewNop())
	require.NoError(t, err)
	t.Cleanup(func() { _ = h.Kill() })

	c.mu.Lock()
	c.connected = true
	c.launcherHandle = h
	c.mu.Unlock()
	require.NoError(t, c.StartLauncherForSignIn(context.Background()))
	c.mu.Lock()
	kept := c.launcherKeptForSignIn
	c.connected = false
	c.mu.Unlock()
	require.False(t, kept, "a connected server is left alone")

	require.NoError(t, c.StartLauncherForSignIn(context.Background()))
	require.NoError(t, c.DisconnectForReconnect())
	c.mu.Lock()
	same := c.launcherHandle == h
	c.mu.Unlock()
	require.True(t, same, "the child started for the login must survive the reconnect after it")
	select {
	case <-h.Done():
		t.Fatal("the child started for the login was stopped")
	default:
	}
}
