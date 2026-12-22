package core

import (
	"context"
	"net"
	"os"
	"os/exec"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	mcpclient "github.com/mark3labs/mcp-go/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/launcher"
	"github.com/smart-mcp-proxy/mcpproxy-go/tests/oauthserver"
)

// Helper processes: the test binary re-run with one of these env vars set
// becomes the launched child, on every platform.
const (
	launcherOAuthHelperPort = "MCPPROXY_TEST_LAUNCHER_OAUTH_PORT"
	launcherSleepHelper     = "MCPPROXY_TEST_LAUNCHER_SLEEP"
)

// TestLauncherOAuthServerHelper is the launched child of the sign-in tests:
// an OAuth-protected MCP server that answers 401 without a token.
func TestLauncherOAuthServerHelper(t *testing.T) {
	port, err := strconv.Atoi(os.Getenv(launcherOAuthHelperPort))
	if err != nil {
		t.Skip("helper process only")
	}
	oauthserver.StartOnPort(t, port, oauthserver.Options{})
	runUntilKilled()
}

// TestLauncherSleepHelper is a launched child that runs until killed.
func TestLauncherSleepHelper(t *testing.T) {
	if os.Getenv(launcherSleepHelper) == "" {
		t.Skip("helper process only")
	}
	runUntilKilled()
}

// runUntilKilled blocks a helper process for good. A bare `select {}` does
// not: with every goroutine asleep and no timer pending the Go runtime ends
// the process ("all goroutines are asleep - deadlock!") at a moment of its
// own choosing, 60 ms to a minute after start, and the test then sees its
// child exit on its own. A pending timer keeps the detector quiet.
func runUntilKilled() {
	for {
		time.Sleep(time.Hour)
	}
}

func freeLoopbackPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := ln.Addr().(*net.TCPAddr).Port
	require.NoError(t, ln.Close())
	return port
}

// A login must never run the command of a server nobody approved or that
// is turned off; an enabled, approved one is started.
func TestStartLauncherForSignIn_SkipsDisabledAndQuarantined(t *testing.T) {
	var launches atomic.Int32
	t.Cleanup(SetLaunchObserverForTest(func(string, string) { launches.Add(1) }))

	for _, tc := range []struct {
		name                 string
		enabled, quarantined bool
		launched             bool
	}{
		{"quarantined", true, true, false},
		{"disabled", false, false, false},
		{"enabled", true, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			launches.Store(0)
			c := newRetireCoreClient(t, &config.ServerConfig{Name: "signin-" + tc.name, Protocol: "http",
				Enabled: tc.enabled, Quarantined: tc.quarantined,
				URL:     "http://127.0.0.1:" + strconv.Itoa(freeLoopbackPort(t)) + "/mcp",
				Command: os.Args[0], Args: []string{"-test.run=^$"}}, nil)
			err := c.StartLauncherForSignIn(context.Background())
			if tc.launched {
				// The command exits at once without serving: a launch error.
				require.Error(t, err)
				assert.True(t, IsLaunchError(err), "%v", err)
				assert.EqualValues(t, 1, launches.Load())
				return
			}
			require.NoError(t, err)
			assert.Zero(t, launches.Load(), "the command must not run")
		})
	}
}

// The central sign-in behaviour: a connect that ends waiting for sign-in
// keeps the launched child running (the login reads its metadata), the
// reconnect after the login reuses it, and a real disconnect stops it.
func TestConnect_KeepsLaunchedChildWhileWaitingForSignIn(t *testing.T) {
	t.Setenv("HEADLESS", "1")
	t.Setenv("MCPPROXY_DISABLE_OAUTH", "")
	db, err := storage.NewBoltDB(t.TempDir(), zap.NewNop().Sugar())
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	port := freeLoopbackPort(t)
	const name = "launched-oauth"
	stopCallbackServerAfterTest(t, name)
	cfg := &config.ServerConfig{Name: name, Protocol: "http", Enabled: true,
		URL:     "http://127.0.0.1:" + strconv.Itoa(port) + "/mcp",
		Command: os.Args[0], Args: []string{"-test.run=^TestLauncherOAuthServerHelper$"},
		Env: map[string]string{launcherOAuthHelperPort: strconv.Itoa(port)}}
	c, err := NewClient(name, cfg, zap.NewNop(), nil, &config.Config{}, db, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Disconnect() })

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	err = c.Connect(ctx)
	require.Error(t, err)
	require.True(t, IsOAuthPending(err), "a 401 must park the server waiting for sign-in: %v", err)

	c.mu.RLock()
	h := c.launcherHandle
	c.mu.RUnlock()
	require.NotNil(t, h, "the child must keep running while the server waits for sign-in")
	assert.True(t, launcher.PortHeld(ctx, cfg.URL, nil, 0), "the login reads the server's metadata from it")

	require.NoError(t, c.DisconnectForReconnect())
	err = c.Connect(ctx)
	require.True(t, IsOAuthPending(err), "%v", err)
	c.mu.RLock()
	same := c.launcherHandle == h
	c.mu.RUnlock()
	assert.True(t, same, "the reconnect must reach the same process, not a new copy")

	require.NoError(t, c.Disconnect())
	select {
	case <-h.Done():
	case <-time.After(15 * time.Second):
		t.Fatal("Disconnect must stop the child kept for sign-in")
	}
}

// The inspection connect of a quarantined server that answers 401 must not
// leave its command running: nothing would stop it once the exemption ends.
func TestConnect_QuarantinedInspectionDoesNotKeepChildForSignIn(t *testing.T) {
	t.Setenv("HEADLESS", "1")
	t.Setenv("MCPPROXY_DISABLE_OAUTH", "")
	db, err := storage.NewBoltDB(t.TempDir(), zap.NewNop().Sugar())
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	port := freeLoopbackPort(t)
	const name = "quarantined-oauth"
	stopCallbackServerAfterTest(t, name)
	cfg := &config.ServerConfig{Name: name, Protocol: "http", Enabled: true, Quarantined: true,
		URL:     "http://127.0.0.1:" + strconv.Itoa(port) + "/mcp",
		Command: os.Args[0], Args: []string{"-test.run=^TestLauncherOAuthServerHelper$"},
		Env: map[string]string{launcherOAuthHelperPort: strconv.Itoa(port)}}
	c, err := NewClient(name, cfg, zap.NewNop(), nil, &config.Config{}, db, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Disconnect() })

	ctx, cancel := context.WithTimeout(WithQuarantineInspection(context.Background()), 60*time.Second)
	defer cancel()
	require.Error(t, c.Connect(ctx))

	c.mu.RLock()
	h := c.launcherHandle
	kept := c.launcherKeptForSignIn
	c.mu.RUnlock()
	assert.Nil(t, h, "the quarantined server's child must be stopped")
	assert.False(t, kept)
	assert.False(t, launcher.PortHeld(ctx, cfg.URL, nil, 0), "nothing may still serve on the port")
}

func spawnSleepHelper(t *testing.T) launcher.Handle {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestLauncherSleepHelper$")
	cmd.Env = append(os.Environ(), launcherSleepHelper+"=1")
	h, err := launcher.Spawn(context.Background(), &launcher.Spec{Cmd: cmd, Name: "sleep",
		StopGrace: 200 * time.Millisecond}, zap.NewNop())
	require.NoError(t, err)
	t.Cleanup(func() { _ = h.Kill() })
	return h
}

// A connected server's child that exits is reported once, as a launch
// failure; the exit of a child another connect has replaced is not, and does
// not tear down the replacement's connection.
func TestWatchLauncher_ReportsOnlyTheCurrentChild(t *testing.T) {
	c := newRetireCoreClient(t, &config.ServerConfig{Name: "watch-exit", Protocol: "http", Enabled: true,
		URL: "http://127.0.0.1:1/mcp", Command: os.Args[0]}, nil)
	reported := make(chan error, 2)
	c.SetOnLauncherExit(func() func(error) { return func(err error) { reported <- err } })

	old := spawnSleepHelper(t)
	current := spawnSleepHelper(t)
	c.mu.Lock()
	c.connected = true
	c.launcherHandle = current
	c.mu.Unlock()

	go c.watchLauncher(old)
	require.NoError(t, old.Kill())
	<-old.Done()
	time.Sleep(200 * time.Millisecond)
	select {
	case err := <-reported:
		t.Fatalf("a replaced child's exit was reported: %v", err)
	default:
	}
	c.mu.RLock()
	stillConnected, stillCurrent := c.connected, c.launcherHandle == current
	c.mu.RUnlock()
	assert.True(t, stillConnected && stillCurrent, "the replacement's connection must survive")

	go c.watchLauncher(current)
	require.NoError(t, current.Kill())
	select {
	case err := <-reported:
		assert.True(t, IsLaunchError(err), "%v", err)
		assert.Contains(t, err.Error(), "the command exited")
	case <-time.After(10 * time.Second):
		t.Fatal("the current child's exit was not reported")
	}
	c.mu.RLock()
	assert.False(t, c.connected)
	c.mu.RUnlock()
}

// Every launch path ends in connectWithLauncher: a quarantined server's
// command runs only for a connect the supervisor allowed for inspection.
func TestConnect_RunsAQuarantinedCommandOnlyForInspection(t *testing.T) {
	var launches atomic.Int32
	t.Cleanup(SetLaunchObserverForTest(func(string, string) { launches.Add(1) }))
	cfg := &config.ServerConfig{Name: "quarantined-connect", Protocol: "http", Enabled: true, Quarantined: true,
		URL:     "http://127.0.0.1:" + strconv.Itoa(freeLoopbackPort(t)) + "/mcp",
		Command: os.Args[0], Args: []string{"-test.run=^$"}}

	c := newRetireCoreClient(t, cfg, nil)
	err := c.Connect(context.Background())
	require.Error(t, err)
	assert.True(t, IsLaunchError(err), "%v", err)
	assert.Contains(t, err.Error(), "quarantined")
	assert.Zero(t, launches.Load(), "the command must not run")

	c = newRetireCoreClient(t, cfg, nil)
	err = c.Connect(WithQuarantineInspection(context.Background()))
	require.Error(t, err, "the command exits without serving")
	assert.Contains(t, err.Error(), "the command exited")
	assert.EqualValues(t, 1, launches.Load(), "an inspection connect runs it")
}

// A launched `docker run` server kept for sign-in keeps its container through
// the disconnect before a reconnect; a real disconnect stops it.
func TestDisconnectForReconnect_KeepsTheSignInContainer(t *testing.T) {
	fd := installFakeDocker(t, ownFixtureNamed(ownContainerID, ownContainerName, "a"))
	c, _, _ := newOwnershipClient("a", nil)
	c.isDockerCommand = true
	c.containerID = ownContainerID
	c.containerName = ownContainerName
	c.containerOwner = "a"
	h := spawnSleepHelper(t)
	c.mu.Lock()
	c.launcherHandle = h
	c.launcherKeptForSignIn = true
	c.mu.Unlock()

	require.NoError(t, c.DisconnectForReconnect())
	assert.Empty(t, fd.mutationsOf(t, ownContainerID), "the container the sign-in talks to must survive")
	c.mu.RLock()
	assert.Equal(t, ownContainerID, c.containerID, "a later disconnect still knows the container")
	assert.Same(t, h, c.launcherHandle)
	c.mu.RUnlock()

	require.NoError(t, c.Disconnect())
	assert.Contains(t, fd.mutationsOf(t, ownContainerID), "stop "+ownContainerID)
	select {
	case <-h.Done():
	case <-time.After(15 * time.Second):
		t.Fatal("Disconnect must stop the child kept for sign-in")
	}
}

// The disconnect after a child's exit tears down only that child's
// connection: a connect that replaced it while the teardown ran keeps its
// child and its state.
func TestDisconnectOnlyChild_LeavesASuccessorAlone(t *testing.T) {
	c := newRetireCoreClient(t, &config.ServerConfig{Name: "only-child", Protocol: "http", Enabled: true,
		URL: "http://127.0.0.1:1/mcp", Command: os.Args[0]}, nil)
	old := spawnSleepHelper(t)
	successor := spawnSleepHelper(t)
	successorClient := &mcpclient.Client{}
	c.mu.Lock()
	c.connected = true
	c.launcherHandle = old
	c.mu.Unlock()

	prev := disconnectAfterReapHook
	disconnectAfterReapHook = func() {
		c.mu.Lock()
		c.launcherHandle, c.client, c.connected = successor, successorClient, true
		c.mu.Unlock()
	}
	t.Cleanup(func() { disconnectAfterReapHook = prev })

	require.NoError(t, c.disconnect(false, old))
	select {
	case <-old.Done():
	case <-time.After(15 * time.Second):
		t.Fatal("the exited connection's child must be stopped")
	}
	select {
	case <-successor.Done():
		t.Fatal("the successor's child was stopped")
	default:
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	assert.Same(t, successor, c.launcherHandle)
	assert.Same(t, successorClient, c.client)
	assert.True(t, c.connected, "the successor's connection must survive")
}
