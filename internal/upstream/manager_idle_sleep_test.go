package upstream

import (
	"context"
	"fmt"
	"net"
	"sync"
	"testing"
	"time"

	servertest "github.com/mark3labs/mcp-go/server/servertest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/secret"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/managed"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/types"
)

// Phase 4: the manager produces the client-side telemetry the
// supervisor reads on its reconcile tick. These tests reuse the fixtures from
// manager_reconnect_test.go / manager_generation_test.go and never edit them.

func idleSleepCfg(name string, reconnectOnUse bool) *config.ServerConfig {
	return &config.ServerConfig{
		Name:           name,
		URL:            "http://127.0.0.1:1",
		Protocol:       "http",
		Enabled:        true,
		ReconnectOnUse: reconnectOnUse,
		Created:        time.Now(),
	}
}

// Background ConnectAll (the runtime's 60 s retry loop and config
// reloads) must leave a sleeping server disconnected. Only a front-door call
// wakes it through reconnect_on_use.
func TestIdleSleep_ConnectAllSkipsSleepingClient(t *testing.T) {
	m, client := createTestManagerWithClient(t, idleSleepCfg("sleepy", true))
	m.SetSleepingChecker(func(name string) bool { return name == "sleepy" })

	require.NoError(t, m.ConnectAll(context.Background()))

	assert.False(t, client.IsConnected(), "a sleeping client must stay asleep")
	assert.Equal(t, types.StateDisconnected, client.GetState())
	assert.Nil(t, client.GetLastError(), "no connect was attempted, so no error was recorded")
}

// Control: without the sleeping marker the same client is retried (and fails
// against the unreachable fixture address), proving the skip above is driven by
// the marker and not by the fixture.
func TestIdleSleep_ConnectAllStillRetriesAwakeClient(t *testing.T) {
	m, client := createTestManagerWithClient(t, idleSleepCfg("awake", true))
	m.SetSleepingChecker(func(name string) bool { return name == "sleepy" })

	_ = m.ConnectAll(context.Background())

	assert.False(t, client.IsConnected())
	assert.NotNil(t, client.GetLastError(), "an awake client is still retried")
}

// WakeOnUse must honor the sleeping predicate itself, so an
// erroring/backing-off server is never woken just because it is disconnected.
func TestIdleSleep_WakeOnUseHonorsSleepingPredicate(t *testing.T) {
	m, client := createTestManagerWithClient(t, idleSleepCfg("idle-sleep", true))
	client.StateManager.SetError(fmt.Errorf("connection lost"))
	m.SetSleepingChecker(func(string) bool { return false })

	epoch, ok := m.WakeOnUse(context.Background(), "idle-sleep")
	assert.False(t, ok, "not sleeping: no wake")
	assert.Zero(t, epoch)
	assert.False(t, client.IsConnected())
}

func TestIdleSleep_ActivityStampMovesOnToolCall(t *testing.T) {
	m, client := createTestManagerWithClient(t, idleSleepCfg("idle-sleep", false))
	client.StateManager.SetError(fmt.Errorf("connection lost"))
	require.True(t, client.LastActivity().IsZero(), "fixture: no stamp before first call")

	_, err := m.CallTool(context.Background(), "idle-sleep:any_tool", nil)
	require.Error(t, err, "reconnect_on_use is off, so the call stays refused")
	first := client.LastActivity()
	require.False(t, first.IsZero(), "a refused-but-dispatched tool call must still stamp activity")
	assert.Zero(t, client.InFlightCalls(), "a pre-dispatch refusal never enters the in-flight window")

	time.Sleep(5 * time.Millisecond)
	_, err = m.CallTool(context.Background(), "idle-sleep:any_tool", nil)
	require.Error(t, err)
	assert.True(t, client.LastActivity().After(first), "a later call must advance the stamp")
}

func TestIdleSleep_InFlightBracketsBlockingToolCallAndAgeWindow(t *testing.T) {
	t.Setenv("MCPPROXY_DISABLE_OAUTH", "true")
	m := newTestManager(t)

	started := make(chan struct{})
	release := make(chan struct{})
	fixture := servertest.NewTestStreamableHTTPServer(newBlockingToolUpstreamServer(started, release))
	t.Cleanup(func() { closeHTTPFixture(fixture) })

	cfg := &config.ServerConfig{Name: "idle-sleep", Enabled: true, Protocol: "streamable-http", URL: fixture.URL}
	require.NoError(t, m.AddServerConfig("idle-sleep", cfg))
	client, ok := m.GetClient("idle-sleep")
	require.True(t, ok)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, client.Connect(ctx))
	require.False(t, client.ConnectedSince().IsZero(), "a successful Connect opens the age window")
	require.Zero(t, client.InFlightCalls())

	done := make(chan error, 1)
	go func() {
		_, callErr := m.CallTool(context.Background(), "idle-sleep:wait", nil)
		done <- callErr
	}()

	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for the blocking upstream tool handler")
	}
	assert.Equal(t, 1, client.InFlightCalls(), "the supervisor must see the live dispatch")
	assert.False(t, client.LastActivity().IsZero())

	close(release)
	select {
	case callErr := <-done:
		assert.NoError(t, callErr)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for the blocked call to return")
	}
	assert.Zero(t, client.InFlightCalls(), "the count drops after dispatch returns")

	require.NoError(t, client.Disconnect())
	assert.True(t, client.ConnectedSince().IsZero(), "Disconnect closes the age window")
	assert.False(t, client.LastActivity().IsZero(), "LastActivity survives Disconnect for sleep decisions")
}

func TestIdleSleep_BeginEndCallCounterIsUnderflowSafe(t *testing.T) {
	_, client := createTestManagerWithClient(t, idleSleepCfg("idle-sleep", false))

	client.EndCall() // unmatched end is a no-op
	assert.Zero(t, client.InFlightCalls())

	const n = 50
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			client.BeginCall()
		}()
	}
	close(start)
	wg.Wait()
	assert.Equal(t, n, client.InFlightCalls())

	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			client.EndCall()
		}()
	}
	wg.Wait()
	assert.Zero(t, client.InFlightCalls())
}

func TestIdleSleep_PinnedCallStillRefusesDisconnectedClient(t *testing.T) {
	m, client := createTestManagerWithClient(t, idleSleepCfg("idle-sleep", true))

	client.StateManager.TransitionTo(types.StateConnecting)
	client.StateManager.TransitionTo(types.StateReady)
	require.NoError(t, client.Disconnect(), "simulate a sleeping-style client")
	epoch := client.ConnectionEpoch()

	_, err := m.CallToolOnEpoch(context.Background(), "idle-sleep:any_tool", nil, epoch)
	require.ErrorIs(t, err, managed.ErrConnectionGenerationChanged,
		"activity stamping must not reintroduce a pinned reconnect")
	assert.False(t, client.LastActivity().IsZero(), "even a refused pinned call stamps activity")
	assert.Zero(t, client.InFlightCalls())
}

func TestIdleSleep_StaleGenerationDisconnectIsNoOp(t *testing.T) {
	m := newGenTestManager(t)
	name := "idle-sleep"
	cfg := genCfg(name, "http://127.0.0.1:1/idle")
	m.AdvanceGenerations([]GenerationChange{present(name, 5, cfg)})
	require.NoError(t, m.AddServerConfigAt(name, cfg, 5))
	old := registered(t, m, name)

	old.NoteActivity()
	stamp := old.LastActivity()
	replacement, err := m.ReplaceInstanceAt(name, 5, old, nil)
	require.NoError(t, err)

	require.ErrorIs(t, m.DisconnectServerAt(name, 5, old.InstanceID()), ErrStaleGeneration)
	assert.True(t, old.LastActivity().Equal(stamp), "a stale sleep action cannot touch the old instance")
	assert.True(t, old.ConnectedSince().IsZero())

	require.NoError(t, m.DisconnectServerAt(name, 5, replacement.InstanceID()))
	assert.True(t, replacement.ConnectedSince().IsZero())
}

// idleSleepStateSnapshot mirrors exactly the three fields the supervisor
// adapter copies from a client into ServerState. The adapter itself lives in
// another package and is covered by the phase-3 supervisor tests.
type idleSleepStateSnapshot struct {
	Name           string
	LastActivity   time.Time
	ConnectedSince time.Time
	InFlight       int
}

func idleSleepSnapshotViaAdapterReadPath(m *Manager) map[string]*idleSleepStateSnapshot {
	out := make(map[string]*idleSleepStateSnapshot)
	for name, client := range m.GetAllClients() {
		out[name] = &idleSleepStateSnapshot{
			Name:           name,
			LastActivity:   client.LastActivity(),
			ConnectedSince: client.ConnectedSince(),
			InFlight:       client.InFlightCalls(),
		}
	}
	return out
}

func TestIdleSleep_LastActivityVisibleToSupervisorAdapterReadPath(t *testing.T) {
	m, client := createTestManagerWithClient(t, idleSleepCfg("idle-sleep", false))
	client.StateManager.SetError(fmt.Errorf("connection lost"))

	before := idleSleepSnapshotViaAdapterReadPath(m)["idle-sleep"]
	require.NotNil(t, before)
	require.True(t, before.LastActivity.IsZero())

	_, err := m.CallTool(context.Background(), "idle-sleep:any_tool", nil)
	require.Error(t, err)

	after := idleSleepSnapshotViaAdapterReadPath(m)["idle-sleep"]
	require.NotNil(t, after)
	assert.False(t, after.LastActivity.IsZero(), "the adapter read path must observe the new stamp")
	assert.Equal(t, client.LastActivity(), after.LastActivity)
	assert.Zero(t, after.InFlight)
}

func TestIdleSleep_NoWakeWhenReconnectOnUseDisabled(t *testing.T) {
	m, client := createTestManagerWithClient(t, idleSleepCfg("idle-sleep", false))
	client.StateManager.SetError(fmt.Errorf("connection lost"))

	_, ok := m.tryReconnectOnUse(context.Background(), client, "idle-sleep", "any_tool")
	assert.False(t, ok)
	assert.False(t, client.IsConnected(), "a sleeping server with reconnect_on_use=false stays asleep")
	assert.True(t, client.ConnectedSince().IsZero())
}

func TestIdleSleep_PromptWakeLogsReasonAndStampsActivity(t *testing.T) {
	t.Setenv("MCPPROXY_DISABLE_OAUTH", "true")
	core, logs := observer.New(zap.InfoLevel)
	tmpDir := t.TempDir()
	db, err := storage.NewBoltDB(tmpDir, zap.NewNop().Sugar())
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	m := NewManager(zap.New(core), &config.Config{DataDir: tmpDir}, db, secret.NewTestWildcardResolver(), nil)
	t.Cleanup(func() { m.DisconnectAll() })

	fixture := servertest.NewTestStreamableHTTPServer(newTestPromptUpstreamServer(t, "wake"))
	t.Cleanup(func() { closeHTTPFixture(fixture) })

	cfg := &config.ServerConfig{
		Name: "wake", Enabled: true, Protocol: "streamable-http",
		URL: fixture.URL, ReconnectOnUse: true,
	}
	require.NoError(t, m.AddServerConfig("wake", cfg))
	client, ok := m.GetClient("wake")
	require.True(t, ok)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, client.Connect(ctx))
	require.NoError(t, client.Disconnect(), "simulate sleep: process down, record retained")
	before := client.LastActivity()

	result, err := m.GetPrompt(ctx, "wake:wake", nil)
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.True(t, client.IsConnected(), "the prompt call wakes the sleeping server")
	assert.False(t, client.LastActivity().Before(before))
	assert.False(t, client.ConnectedSince().IsZero(), "the new connection has a fresh age window")
	assert.Zero(t, client.InFlightCalls())

	woke := false
	for _, entry := range logs.All() {
		fields := entry.ContextMap()
		if entry.Message == "server woken on use" &&
			fields["server"] == "wake" && fields["reason"] == "reconnect_on_use" {
			woke = true
			break
		}
	}
	assert.True(t, woke, "a successful wake must emit an Info log with reason=reconnect_on_use")
}

// reconnectWindowFixture points a reconnect_on_use client at a TCP listener
// that accepts but never answers the initialize request. The resulting
// synchronous reconnect blocks, giving the test a deterministic window in
// which to observe the in-flight counter before any upstream dispatch.
func reconnectWindowFixture(t *testing.T) (*Manager, *managed.Client) {
	t.Helper()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	stop := make(chan struct{})
	t.Cleanup(func() {
		close(stop)
		_ = listener.Close()
	})
	go func() {
		for {
			conn, acceptErr := listener.Accept()
			if acceptErr != nil {
				return
			}
			go func(c net.Conn) {
				<-stop
				_ = c.Close()
			}(conn)
		}
	}()

	cfg := idleSleepCfg("idle-sleep", true)
	cfg.URL = "http://" + listener.Addr().String()
	m, client := createTestManagerWithClient(t, cfg)
	// A hard failure is not suppressed by the transient-error in-flight
	// guard, so the wake really reaches the blocked reconnect.
	client.StateManager.SetError(fmt.Errorf("connection refused"))
	return m, client
}

func TestIdleSleep_BeginCallCoversWholeCall(t *testing.T) {
	for _, tc := range []struct {
		name   string
		invoke func(*Manager, context.Context) error
	}{
		{"tool_call", func(m *Manager, ctx context.Context) error {
			_, err := m.CallTool(ctx, "idle-sleep:any_tool", nil)
			return err
		}},
		{"prompt_call", func(m *Manager, ctx context.Context) error {
			_, err := m.GetPrompt(ctx, "idle-sleep:any_prompt", nil)
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, client := reconnectWindowFixture(t)

			ctx, cancel := context.WithTimeout(context.Background(), 700*time.Millisecond)
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- tc.invoke(m, ctx) }()

			observed := false
			deadline := time.Now().Add(600 * time.Millisecond)
			for time.Now().Before(deadline) {
				if client.InFlightCalls() > 0 {
					observed = true
					break
				}
				time.Sleep(5 * time.Millisecond)
			}
			require.True(t, observed, "in-flight must be visible during reconnect_on_use, before dispatch")

			select {
			case err := <-done:
				require.Error(t, err, "the blackhole upstream never completes a reconnect")
			case <-time.After(3 * time.Second):
				t.Fatal("call did not return after the reconnect context expired")
			}
			assert.Zero(t, client.InFlightCalls(), "the deferred EndCall must run on the refusal path")
			assert.False(t, client.LastActivity().IsZero(), "the wake still stamps activity")
		})
	}
}

// A failed wake must name the resolved budget, and the per-server override
// must win over the global one. The budget is read live from globalConfig.
func TestIdleSleep_WakeFailureNamesResolvedBudget(t *testing.T) {
	dur := func(d time.Duration) *config.Duration {
		v := config.Duration(d)
		return &v
	}
	for _, tc := range []struct {
		name       string
		global     *config.Duration
		server     *config.Duration
		wantBudget string
	}{
		{"default", nil, nil, "1m0s"},
		{"global", dur(2 * time.Second), nil, "2s"},
		{"server overrides global", dur(2 * time.Second), dur(3 * time.Second), "3s"},
		{"explicit zero uses default", dur(2 * time.Second), dur(0), "1m0s"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := idleSleepCfg("idle-sleep", true)
			cfg.WakeTimeout = tc.server
			m, client := createTestManagerWithClient(t, cfg)
			m.globalConfig.Store(&config.Config{WakeTimeout: tc.global})
			client.StateManager.SetError(fmt.Errorf("connection refused"))

			_, err := m.CallTool(context.Background(), "idle-sleep:any_tool", nil)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "not connected (asleep)")
			assert.Contains(t, err.Error(), "did not wake within "+tc.wantBudget)
			assert.Contains(t, err.Error(), "connection refused")
		})
	}
}

func TestIdleSleep_WakeFailureKeepsOAuthEnrichment(t *testing.T) {
	m, client := createTestManagerWithClient(t, idleSleepCfg("idle-sleep", true))
	m.globalConfig.Store(&config.Config{})
	client.StateManager.SetError(fmt.Errorf("OAuth authentication failed: no client secret"))

	// A cancelled parent makes TryReconnectSync refuse before its teardown
	// resets the last error, so the pre-existing OAuth enrichment is exercised.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := m.CallTool(ctx, "idle-sleep:any_tool", nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "requires OAuth authentication")
	assert.NotContains(t, err.Error(), "did not wake within")
}
