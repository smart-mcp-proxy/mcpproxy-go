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

// Docker recovery (ForceReconnectAll) carries no wake authority: a sleeping
// server is skipped before the Docker filter, and the same row without the
// marker falls through to it (proving the skip is driven by the marker).
func TestIdleSleep_ForceReconnectAllSkipsSleepingServer(t *testing.T) {
	m, _ := createTestManagerWithClient(t, idleSleepCfg("sleepy", true))

	m.SetSleepingChecker(func(name string) bool { return name == "sleepy" })
	asleep := m.ForceReconnectAll("docker_recovered")
	assert.Equal(t, "sleeping", asleep.SkippedServers["sleepy"])
	assert.Zero(t, asleep.AttemptedServers, "a sleeper is never attempted")

	m.SetSleepingChecker(func(string) bool { return false })
	awake := m.ForceReconnectAll("docker_recovered")
	assert.Equal(t, "not a Docker server", awake.SkippedServers["sleepy"],
		"without the marker the row reaches the ordinary Docker filter")
}

// A sleeping server keeps its last published prompts in the aggregate: the
// servers.changed a sleep fires must not drop them (Spec 144 FR-016).
func TestIdleSleep_ListPromptsKeepsSleepingServerPrompts(t *testing.T) {
	m := newTestManager(t)
	addConnectedTestServer(t, m, "p", "prompt-srv", "greet")

	first, err := m.ListPrompts(context.Background())
	require.NoError(t, err)
	require.Len(t, first, 1)
	require.Equal(t, "prompt-srv:greet", first[0].Name)

	client, ok := m.GetClient("p")
	require.True(t, ok)
	require.NoError(t, client.Disconnect())

	m.SetSleepingChecker(func(name string) bool { return name == "prompt-srv" })
	second, err := m.ListPrompts(context.Background())
	require.NoError(t, err)
	require.Len(t, second, 1, "the sleeper's retained prompt stays in the aggregate")
	assert.Equal(t, "prompt-srv:greet", second[0].Name)

	// Control: a genuinely disconnected (not sleeping) server is still skipped.
	m.SetSleepingChecker(func(string) bool { return false })
	third, err := m.ListPrompts(context.Background())
	require.NoError(t, err)
	assert.Empty(t, third)
}

// The wake log names the route's real target (the tool), not a fixed string
// borrowed from another dispatch path.
func TestIdleSleep_WakeLogNamesTheToolTarget(t *testing.T) {
	// The observer logger rides in from manager construction: writing the
	// logger field here would race the manager's background goroutines.
	core, logs := observer.New(zap.InfoLevel)
	m, server, fresh := connectWakeFixtureWithLogger(t, zap.New(core))
	client, ok := m.GetClient(server)
	require.True(t, ok)
	rec := approvalRecordFor(server, fresh)

	require.NoError(t, client.Disconnect())
	m.SetSleepingChecker(func(name string) bool { return name == server })

	_, _, err := m.WakeToolIfSleeping(context.Background(), server, fresh.Name, rec)
	require.NoError(t, err)

	var target string
	for _, entry := range logs.FilterMessage("wake: attempting synchronous reconnect").All() {
		target, _ = entry.ContextMap()["target"].(string)
	}
	assert.Equal(t, fresh.Name, target, "the wake log names the real tool")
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

// The activity clock now lives in the managed client's own dispatch, so a call
// refused before that dispatch (reconnect_on_use off, client disconnected)
// never moves it. The wake path stamps separately, covered below.
func TestIdleSleep_RefusedPredispatchCallLeavesClockUntouched(t *testing.T) {
	m, client := createTestManagerWithClient(t, idleSleepCfg("idle-sleep", false))
	client.StateManager.SetError(fmt.Errorf("connection lost"))
	require.True(t, client.LastActivity().IsZero(), "fixture: no stamp before first call")

	_, err := m.CallTool(context.Background(), "idle-sleep:any_tool", nil)
	require.Error(t, err, "reconnect_on_use is off, so the call stays refused")
	assert.True(t, client.LastActivity().IsZero(),
		"a call refused before the managed dispatch never moves the idle clock")
	assert.Zero(t, client.InFlightCalls(), "a pre-dispatch refusal never enters the in-flight window")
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
	assert.True(t, client.LastActivity().IsZero(),
		"a pinned call refused before the managed dispatch does not stamp activity")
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
	// reconnect_on_use makes the refused call go through the wake branch, which
	// stamps activity before the (here failing) reconnect.
	m, client := createTestManagerWithClient(t, idleSleepCfg("idle-sleep", true))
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

// A sleeping server wakes even with reconnect_on_use=false: the flag does not
// gate a sleeping wake (spec 144 "Kept for v1").
func TestIdleSleep_SleepingServerWakesWithoutReconnectOnUse(t *testing.T) {
	t.Setenv("MCPPROXY_DISABLE_OAUTH", "true")
	tmpDir := t.TempDir()
	db, err := storage.NewBoltDB(tmpDir, zap.NewNop().Sugar())
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	m := NewManager(zap.NewNop(), &config.Config{DataDir: tmpDir}, db, secret.NewTestWildcardResolver(), nil)
	t.Cleanup(func() { m.DisconnectAll() })

	fixture := servertest.NewTestStreamableHTTPServer(newTestPromptUpstreamServer(t, "wake"))
	t.Cleanup(func() { closeHTTPFixture(fixture) })

	cfg := &config.ServerConfig{
		Name: "wake", Enabled: true, Protocol: "streamable-http",
		URL: fixture.URL, ReconnectOnUse: false,
	}
	require.NoError(t, m.AddServerConfig("wake", cfg))
	client, ok := m.GetClient("wake")
	require.True(t, ok)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, client.Connect(ctx))
	require.NoError(t, client.Disconnect(), "simulate sleep: process down, record retained")
	m.SetSleepingChecker(func(name string) bool { return name == "wake" })
	before := client.LastActivity()

	result, err := m.GetPrompt(ctx, "wake:wake", nil)
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.True(t, client.IsConnected(), "the sleeping server wakes without reconnect_on_use")
	assert.False(t, client.LastActivity().Before(before))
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

// The wake window is protected by the ACTIVITY edge, not the in-flight count:
// in-flight now brackets only the managed dispatch (CallTool, CallToolOnEpoch,
// GetPrompt, ReadResource). This pins that the reshape did not lose the "do not
// sleep a server that is being woken" protection: the request stamps activity
// before the reconnect, while in-flight stays zero because nothing is
// dispatched yet.
func TestIdleSleep_WakeWindowStampsActivityWithoutInFlight(t *testing.T) {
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
			before := client.LastActivity()

			ctx, cancel := context.WithTimeout(context.Background(), 700*time.Millisecond)
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- tc.invoke(m, ctx) }()

			require.Eventually(t, func() bool { return client.LastActivity().After(before) },
				600*time.Millisecond, 5*time.Millisecond,
				"the wake request must stamp activity before the reconnect")
			assert.Zero(t, client.InFlightCalls(),
				"the reconnect window is not a dispatch: in-flight stays zero")

			select {
			case err := <-done:
				require.Error(t, err, "the blackhole upstream never completes a reconnect")
			case <-time.After(3 * time.Second):
				t.Fatal("call did not return after the reconnect context expired")
			}
			assert.Zero(t, client.InFlightCalls(), "the deferred EndCall must run on the refusal path")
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

// prompts/get dispatches through managed.Client.GetPrompt, so the idle clock
// must move even though the manager no longer stamps per route.
func TestIdleSleep_PromptDispatchStampsActivity(t *testing.T) {
	m := newTestManager(t)
	addConnectedTestServer(t, m, "p", "prompt-srv", "greet")
	client, ok := m.GetClient("p")
	require.True(t, ok)
	time.Sleep(time.Millisecond)
	before := client.LastActivity()

	_, err := m.GetPrompt(context.Background(), "prompt-srv:greet", nil)
	require.NoError(t, err)
	assert.True(t, client.LastActivity().After(before),
		"prompts/get must stamp activity inside the managed dispatch")
	assert.Zero(t, client.InFlightCalls(), "the deferred EndCall must clear the count")
}

// resources/read dispatches through managed.Client.ReadResource, which the
// server layer reaches directly, so this route used to bypass every manager
// stamp.
func TestIdleSleep_ResourceReadStampsActivity(t *testing.T) {
	m := newTestManager(t)
	addConnectedResourceServer(t, m, "r", &config.ServerConfig{Name: "res-srv", Enabled: true}, 1)
	client, ok := m.GetClient("r")
	require.True(t, ok)
	time.Sleep(time.Millisecond)
	before := client.LastActivity()

	_, err := m.ReadResource(context.Background(), "res-srv", "file:///doc0.md")
	require.NoError(t, err)
	assert.True(t, client.LastActivity().After(before),
		"resources/read must stamp activity inside the managed dispatch")
	assert.Zero(t, client.InFlightCalls(), "the deferred EndCall must clear the count")
}

// The OAuth background refresh never touches a sleeping server (Spec 144
// FR-015/FR-021b). Without the guard the call would continue into OAuth
// detection and fail with "server does not use OAuth".
func TestIdleSleep_RefreshOAuthTokenSkipsSleepingServer(t *testing.T) {
	m, _ := createTestManagerWithClient(t, idleSleepCfg("sleepy", true))
	m.SetSleepingChecker(func(name string) bool { return name == "sleepy" })

	require.NoError(t, m.RefreshOAuthToken("sleepy"))
}

// A sleeping server keeps its last published resources in the aggregate and
// stays addressable for listings (Spec 144 FR-014/FR-016).
func TestIdleSleep_ListResourcesKeepsSleepingServerResources(t *testing.T) {
	m := newTestManager(t)
	addConnectedResourceServer(t, m, "r", &config.ServerConfig{Name: "res-srv", Enabled: true}, 1)
	inv, err := m.ListResources(context.Background())
	require.NoError(t, err)
	require.NotEmpty(t, inv.Resources)

	client, ok := m.GetClient("r")
	require.True(t, ok)
	require.NoError(t, client.Disconnect())
	m.SetSleepingChecker(func(name string) bool { return name == "res-srv" })

	inv, err = m.ListResources(context.Background())
	require.NoError(t, err)
	require.Len(t, inv.Resources, 1, "the retained resource stays listed while the server sleeps")
	assert.Equal(t, "res-srv", inv.Resources[0].Server)
	assert.True(t, inv.Listed["res-srv"])
	assert.True(t, m.ServerOffersResources("res-srv"), "the retained listing keeps the server addressable")
	_, ok = m.CurrentResourceStamp("res-srv")
	assert.True(t, ok, "the retained stamp is what the aggregate publishes for it")

	// Control: the same disconnected server without the sleep marker
	// contributes nothing.
	m.SetSleepingChecker(func(string) bool { return false })
	inv, err = m.ListResources(context.Background())
	require.NoError(t, err)
	assert.Empty(t, inv.Resources)
}

// FR-022: after a failed wake the server is back on its ordinary retry
// policy, so an on-demand wake must not redial before the backoff elapses.
func TestIdleSleep_WakeRespectsBackoff(t *testing.T) {
	m, client := createTestManagerWithClient(t, idleSleepCfg("idle-sleep", false))
	m.SetSleepingChecker(func(name string) bool { return name == "idle-sleep" })
	// A failed wake leaves the client in its error state with a running
	// backoff ladder (each failure moves LastRetryTime forward).
	for i := 0; i < 5; i++ {
		client.StateManager.SetError(fmt.Errorf("dial refused"))
	}

	_, woke, err := m.WakeToolIfSleeping(context.Background(), "idle-sleep", "any_tool", nil)
	require.NoError(t, err)
	require.False(t, woke, "no redial before the backoff window")

	// Control: a cleanly slept server (no failure history) still wakes; the
	// wake itself fails here because there is no upstream to connect to.
	m2, _ := createTestManagerWithClient(t, idleSleepCfg("idle-sleep", false))
	m2.SetSleepingChecker(func(name string) bool { return name == "idle-sleep" })
	_, woke, _ = m2.WakeToolIfSleeping(context.Background(), "idle-sleep", "any_tool", nil)
	require.True(t, woke, "a sleeper with no failure history is woken")
}

// callTool carries no approval record to re-check the tool against after a
// wake, so it refuses to wake a sleeper: the front-door wake path owns that.
func TestIdleSleep_CallToolRefusesToWakeSleeper(t *testing.T) {
	m, _ := createTestManagerWithClient(t, idleSleepCfg("idle-sleep", true))
	m.SetSleepingChecker(func(name string) bool { return name == "idle-sleep" })

	_, err := m.CallTool(context.Background(), "idle-sleep:any_tool", nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cannot wake it safely")
	assert.NotContains(t, err.Error(), "(asleep) and did not wake")
}
