package supervisor

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime/configsvc"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime/idlesleep"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime/stateview"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/managed"
)

func sleepDuration(d time.Duration) *config.Duration {
	v := config.Duration(d)
	return &v
}

// idleSleepFixture builds a supervisor with one retained server state and a
// mock adapter whose managed states can be stamped with policy inputs.
func idleSleepFixture(t *testing.T, global *config.Config, srv *config.ServerConfig, retained *ServerState) (*Supervisor, *MockUpstreamAdapter, *configsvc.Snapshot) {
	t.Helper()

	if srv == nil {
		srv = &config.ServerConfig{Name: "s", Enabled: true, ReconnectOnUse: true}
	}
	if global == nil {
		global = &config.Config{}
	}
	global.Servers = []*config.ServerConfig{srv}
	svc := configsvc.NewService(global, "", zap.NewNop())

	up := NewMockUpstreamAdapter()
	t.Cleanup(func() { up.Close() })
	require.NoError(t, up.AddServer("s", srv))

	sup := New(svc, up, zap.NewNop())
	if retained == nil {
		retained = &ServerState{Name: "s", Config: srv, Enabled: true, Connected: true}
	} else if retained.Config == nil {
		retained.Config = srv
	}
	sup.snapshot.Store(&ServerStateSnapshot{
		Servers:   map[string]*ServerState{"s": retained},
		Timestamp: time.Now(),
		Version:   1,
	})
	return sup, up, svc.Current()
}

func stampActual(t *testing.T, up *MockUpstreamAdapter, fn func(*ServerState)) {
	t.Helper()
	up.mu.Lock()
	defer up.mu.Unlock()
	state, ok := up.states["s"]
	require.True(t, ok, "fixture must register server s")
	fn(state)
}

func retainedConnected(tools bool, lastActivity, connectedAt time.Time) *ServerState {
	state := &ServerState{
		Name:         "s",
		Enabled:      true,
		Connected:    true,
		LastActivity: lastActivity,
		ConnectedAt:  connectedAt,
		Idle:         &idlesleep.Counters{},
	}
	if tools {
		state.Tools = []*config.ToolMetadata{{Name: "tool", ServerName: "s"}}
		state.ToolCount = len(state.Tools)
	}
	return state
}

// stampDiscovery models a completed discovery pass for the retained
// connection. A completed discovery pass requires this stamp, not just a non-empty tool list, before
// the policy may consider a server sleepable.
func stampDiscovery(state *ServerState) {
	state.ToolsDiscovered = true
	state.ConnectionEpoch = 1
	state.DiscoveryEpoch = 1
}

func TestIdleSleep_SleepingServerPlansNone(t *testing.T) {
	srv := &config.ServerConfig{
		Name: "s", Enabled: true, ReconnectOnUse: true,
		IdleSleepTimeout: sleepDuration(15 * time.Minute),
	}
	retained := retainedConnected(false, time.Now(), time.Now())
	retained.Connected = false
	retained.Sleeping = true
	sup, up, snap := idleSleepFixture(t, &config.Config{}, srv, retained)

	plan := sup.computeReconcilePlan(snap, up.GetAllStates(), map[string]bool{})
	require.Equal(t, ActionNone, plan.Actions["s"], "sleeping must override auto-reconnect")
	require.Empty(t, plan.SleepReasons)
}

func TestIdleSleep_SleepDecisionGuardsAndReason(t *testing.T) {
	now := time.Now()
	old := now.Add(-16 * time.Minute)
	srv := &config.ServerConfig{
		Name: "s", Enabled: true, ReconnectOnUse: true,
		IdleSleepTimeout: sleepDuration(15 * time.Minute),
	}
	retained := retainedConnected(true, old, old.Add(-time.Hour))
	stampDiscovery(retained)
	sup, up, snap := idleSleepFixture(t, &config.Config{}, srv, retained)
	require.NoError(t, up.ConnectServer(context.Background(), "s"))
	stampActual(t, up, func(state *ServerState) {
		state.LastActivity = old
		state.ConnectedAt = old.Add(-time.Hour)
	})

	plan := sup.computeReconcilePlan(snap, up.GetAllStates(), map[string]bool{})
	require.Equal(t, ActionSleep, plan.Actions["s"])
	require.Equal(t, idlesleep.ReasonIdle, plan.SleepReasons["s"])

	// In-flight calls veto sleep on the next pass.
	stampActual(t, up, func(state *ServerState) { state.InFlight = 1 })
	plan = sup.computeReconcilePlan(snap, up.GetAllStates(), map[string]bool{})
	require.Equal(t, ActionNone, plan.Actions["s"])
}

func TestIdleSleep_MaxLifetimeWinsOverIdle(t *testing.T) {
	now := time.Now()
	idleSince := now.Add(-16 * time.Minute)
	connectedAt := now.Add(-2 * time.Hour)
	srv := &config.ServerConfig{
		Name: "s", Enabled: true, ReconnectOnUse: true,
		IdleSleepTimeout: sleepDuration(15 * time.Minute),
		MaxLifetime:      sleepDuration(time.Hour),
	}
	retained := retainedConnected(true, idleSince, connectedAt)
	stampDiscovery(retained)
	sup, up, snap := idleSleepFixture(t, &config.Config{}, srv, retained)
	require.NoError(t, up.ConnectServer(context.Background(), "s"))
	stampActual(t, up, func(state *ServerState) {
		state.LastActivity = idleSince
		state.ConnectedAt = connectedAt
	})

	plan := sup.computeReconcilePlan(snap, up.GetAllStates(), map[string]bool{})
	require.Equal(t, ActionSleep, plan.Actions["s"])
	require.Equal(t, idlesleep.ReasonMaxLifetime, plan.SleepReasons["s"], "age has deterministic precedence")
}

type staleSleepUpstream struct {
	*MockUpstreamAdapter
}

func (u *staleSleepUpstream) DisconnectServerAt(string, int64, managed.InstanceID) error {
	return upstream.ErrStaleGeneration
}

func TestIdleSleep_StaleGenerationSleepIsNoOp(t *testing.T) {
	srv := &config.ServerConfig{Name: "s", Enabled: true, ReconnectOnUse: true}
	sup, up, _ := idleSleepFixture(t, &config.Config{}, srv, retainedConnected(true, time.Now(), time.Now()))
	sup.upstream = &staleSleepUpstream{MockUpstreamAdapter: up}
	events := sup.Subscribe()

	require.NoError(t, sup.executeAction("s", plannedAction{
		Action: ActionSleep, SleepReason: idlesleep.ReasonIdle,
	}, configsvc.NewService(&config.Config{}, "", zap.NewNop()).Current()))
	require.False(t, sup.serverSleeping("s"), "a stale action must not change state")
	select {
	case ev := <-events:
		t.Fatalf("stale action emitted an event: %+v", ev)
	default:
	}
}

func TestIdleSleep_SnapshotRetainsToolsAcrossSleep(t *testing.T) {
	srv := &config.ServerConfig{Name: "s", Enabled: true, ReconnectOnUse: true}
	sup, up, _ := idleSleepFixture(t, &config.Config{}, srv, retainedConnected(true, time.Now(), time.Now()))
	require.NoError(t, up.ConnectServer(context.Background(), "s"))
	events := sup.Subscribe()
	snap := configsvc.NewService(&config.Config{Servers: []*config.ServerConfig{srv}}, "", zap.NewNop()).Current()
	viewStatus := func() *stateview.ServerStatus {
		status, ok := sup.StateView().GetServer("s")
		require.True(t, ok, "stateview must carry server s")
		return status
	}
	sup.updateStateView("s", sup.CurrentSnapshot().Servers["s"])
	require.Len(t, viewStatus().Tools, 1, "initial connected status has the tool list")

	require.NoError(t, sup.executeAction("s", plannedAction{
		Action: ActionSleep, SleepReason: idlesleep.ReasonIdle,
		SleepTimeout: 15 * time.Minute, IdleDuration: 16 * time.Minute,
	}, snap))

	state := sup.CurrentSnapshot().Servers["s"]
	require.True(t, state.Sleeping)
	require.Len(t, state.Tools, 1, "sleep must not purge retained tools")
	select {
	case ev := <-events:
		require.Equal(t, EventServerSleeping, ev.Type)
		require.Equal(t, idlesleep.ReasonIdle, ev.Payload["reason"])
	default:
		t.Fatal("sleep event not emitted")
	}

	// The manager's disconnect event is the stateview fast path. A sleeping
	// server keeps its last-good list and is marked Sleeping there too.
	sup.updateSnapshotFromEvent(connectionEvent("s", false))
	status := viewStatus()
	require.True(t, status.Sleeping)
	require.Len(t, status.Tools, 1, "sleep disconnect keeps StateView tools")
	require.Equal(t, 1, status.ToolCount)

	// A connect edge is a wake: marker cleared, tools still visible.
	require.NoError(t, sup.executeAction("s", plannedAction{Action: ActionConnect}, snap))
	sup.updateSnapshotFromEvent(connectionEvent("s", true))
	status = viewStatus()
	require.False(t, status.Sleeping)
	require.Len(t, status.Tools, 1)

	// A genuine disconnect clears the view's tools as before.
	sup.updateSnapshotFromEvent(connectionEvent("s", false))
	status = viewStatus()
	require.False(t, status.Sleeping)
	require.Empty(t, status.Tools)
	require.Zero(t, status.ToolCount)
}

// TestIdleSleep_ExplicitZeroPlansNoSleep pins the opt-out syntax: an explicit
// "0s" on every timer wins over the default-on policy, and no counters are kept.
func TestIdleSleep_ExplicitZeroPlansNoSleep(t *testing.T) {
	old := time.Now().Add(-48 * time.Hour)
	srv := &config.ServerConfig{
		Name: "s", Enabled: true, ReconnectOnUse: true,
		IdleSleepTimeout: sleepDuration(0), MaxLifetime: sleepDuration(0),
	}
	retained := retainedConnected(true, old, old)
	retained.Idle = nil
	sup, up, snap := idleSleepFixture(t, &config.Config{}, srv, retained)
	require.NoError(t, up.ConnectServer(context.Background(), "s"))
	stampActual(t, up, func(state *ServerState) {
		state.LastActivity = old
		state.ConnectedAt = old
	})

	plan := sup.computeReconcilePlan(snap, up.GetAllStates(), map[string]bool{})
	require.Equal(t, ActionNone, plan.Actions["s"])
	require.Empty(t, plan.SleepReasons)
	sup.updateSnapshot(snap, up.GetAllStates())
	require.Nil(t, sup.CurrentSnapshot().Servers["s"].Idle, "explicit 0 keeps no counters")
}

// TestIdleSleep_DefaultsOnPlansSleepForFreshServer proves the user's
// default-on contract end to end: with ALL sleep keys unset the built-in
// adaptive/15m/[15m,2h] defaults reach the policy and a server that satisfies
// the documented hysteresis gates does get a sleep decision.
func TestIdleSleep_DefaultsOnPlansSleepForFreshServer(t *testing.T) {
	last := time.Now().Add(-16 * time.Minute)
	connected := last.Add(-time.Hour)
	srv := &config.ServerConfig{Name: "s", Enabled: true, ReconnectOnUse: true}
	retained := retainedConnected(true, last, connected)
	stampDiscovery(retained)
	retained.Idle = &idlesleep.Counters{ConsecutiveIdle: 2, LastWake: connected}

	sup, up, snap := idleSleepFixture(t, &config.Config{}, srv, retained)
	require.NoError(t, up.ConnectServer(context.Background(), "s"))
	stampActual(t, up, func(state *ServerState) {
		state.LastActivity = last
		state.ConnectedAt = connected
	})

	plan := sup.computeReconcilePlan(snap, up.GetAllStates(), map[string]bool{})
	require.Equal(t, ActionSleep, plan.Actions["s"])
	require.Equal(t, idlesleep.ReasonAdaptive, plan.SleepReasons["s"])
}

func TestIdleSleep_ActivityStampRefreshesCountersWithoutAliasing(t *testing.T) {
	old := time.Now().Add(-10 * time.Minute)
	now := time.Now()
	srv := &config.ServerConfig{Name: "s", Enabled: true, ReconnectOnUse: true}
	retained := retainedConnected(true, old, old)
	retained.Idle = &idlesleep.Counters{
		Gaps:            []time.Duration{time.Minute},
		ConsecutiveIdle: 3,
		LastWake:        old,
	}
	sup, _, snap := idleSleepFixture(t, &config.Config{}, srv, retained)

	actual := &ServerState{
		Name: "s", Connected: true, LastActivity: now, ConnectedAt: old,
	}
	sup.updateSnapshot(snap, map[string]*ServerState{"s": actual})

	updated := sup.CurrentSnapshot().Servers["s"]
	require.NotSame(t, retained, updated, "snapshot state must be replaced, not mutated")
	require.NotNil(t, updated.Idle)
	require.NotSame(t, retained.Idle, updated.Idle)
	require.Equal(t, 2, len(updated.Idle.Gaps), "the new activity records one gap")
	require.Zero(t, updated.Idle.ConsecutiveIdle)
	require.Equal(t, 1, len(retained.Idle.Gaps), "the prior snapshot's gap slice is untouched")
	require.Equal(t, 3, retained.Idle.ConsecutiveIdle)
}

func TestIdleSleep_WakeClearsMarkerAndEmitsEvent(t *testing.T) {
	srv := &config.ServerConfig{Name: "s", Enabled: true, ReconnectOnUse: true}
	retained := retainedConnected(true, time.Now(), time.Now())
	retained.Connected = false
	retained.Sleeping = true
	sup, _, _ := idleSleepFixture(t, &config.Config{}, srv, retained)
	events := sup.Subscribe()

	require.NoError(t, sup.executeAction("s", plannedAction{Action: ActionConnect},
		configsvc.NewService(&config.Config{Servers: []*config.ServerConfig{srv}}, "", zap.NewNop()).Current()))
	require.False(t, sup.serverSleeping("s"))
	select {
	case ev := <-events:
		require.Equal(t, EventServerWoken, ev.Type)
		require.Equal(t, wakeReasonOnUse, ev.Payload["reason"])
		require.Equal(t, "reconnect_on_use", ev.Payload["reason"], "canonical reason string")
	default:
		t.Fatal("wake event not emitted")
	}
}

// The real tool/prompt wake path reconnects inside the manager and never
// reaches the supervisor's ActionConnect branch. The connect notification is
// the only place that can emit the lifecycle event there.
func TestIdleSleep_ToolCallWakeEventFromConnectNotification(t *testing.T) {
	srv := &config.ServerConfig{Name: "s", Enabled: true, ReconnectOnUse: true}
	retained := retainedConnected(true, time.Now(), time.Now())
	retained.Connected = false
	retained.Sleeping = true
	sup, up, _ := idleSleepFixture(t, &config.Config{}, srv, retained)
	require.NoError(t, up.ConnectServer(context.Background(), "s"))
	events := sup.Subscribe()

	sup.updateSnapshotFromEvent(connectionEvent("s", true))
	require.False(t, sup.serverSleeping("s"), "a connect edge clears the retained marker")
	select {
	case ev := <-events:
		require.Equal(t, EventServerWoken, ev.Type)
		require.Equal(t, wakeReasonOnUse, ev.Payload["reason"])
	default:
		t.Fatal("tool-call wake emitted no server.woken event")
	}
	status, ok := sup.StateView().GetServer("s")
	require.True(t, ok)
	require.False(t, status.Sleeping)
	require.Len(t, status.Tools, 1, "wake keeps the last-good tool list")

	sup.updateSnapshotFromEvent(connectionEvent("s", true))
	select {
	case ev := <-events:
		t.Fatalf("a second connect edge emitted a duplicate wake: %+v", ev)
	default:
	}
}

// activityCheckedSleepUpstream models the optional adapter capability: a
// newer activity edge than the one the decision was planned from vetoes the
// sleep with the same no-op error as a stale generation.
type activityCheckedSleepUpstream struct {
	*MockUpstreamAdapter
	expected time.Time
	activity time.Time
	called   bool
}

func (u *activityCheckedSleepUpstream) DisconnectServerAtIfIdle(_ string, _ int64, _ managed.InstanceID, expected time.Time) error {
	u.called = true
	u.expected = expected
	if u.activity.After(expected) {
		return upstream.ErrStaleGeneration
	}
	return u.MockUpstreamAdapter.DisconnectServerAt("s", 0, 0)
}

func TestIdleSleep_StaleActivityMakesSleepANoop(t *testing.T) {
	srv := &config.ServerConfig{Name: "s", Enabled: true, ReconnectOnUse: true}
	stamp := time.Now().Add(-time.Minute)
	upstreamWithCheck := &activityCheckedSleepUpstream{
		MockUpstreamAdapter: NewMockUpstreamAdapter(),
		activity:            stamp.Add(time.Second),
	}
	t.Cleanup(upstreamWithCheck.Close)
	require.NoError(t, upstreamWithCheck.AddServer("s", srv))

	sup := New(configsvc.NewService(&config.Config{Servers: []*config.ServerConfig{srv}}, "", zap.NewNop()), upstreamWithCheck, zap.NewNop())
	sup.snapshot.Store(&ServerStateSnapshot{
		Servers:   map[string]*ServerState{"s": retainedConnected(true, stamp, stamp)},
		Timestamp: time.Now(),
		Version:   1,
	})
	events := sup.Subscribe()

	require.NoError(t, sup.executeAction("s", plannedAction{
		Action: ActionSleep, SleepReason: idlesleep.ReasonIdle, Activity: stamp,
	}, configsvc.NewService(&config.Config{Servers: []*config.ServerConfig{srv}}, "", zap.NewNop()).Current()))
	require.True(t, upstreamWithCheck.called)
	require.Equal(t, stamp, upstreamWithCheck.expected)
	require.False(t, sup.serverSleeping("s"), "a call after the snapshot must not be slept")
	select {
	case ev := <-events:
		t.Fatalf("a no-op sleep emitted an event: %+v", ev)
	default:
	}

	// An unchanged activity edge still permits the sleep.
	upstreamWithCheck.activity = stamp
	require.NoError(t, sup.executeAction("s", plannedAction{
		Action: ActionSleep, SleepReason: idlesleep.ReasonIdle, Activity: stamp,
	}, configsvc.NewService(&config.Config{Servers: []*config.ServerConfig{srv}}, "", zap.NewNop()).Current()))
	require.True(t, sup.serverSleeping("s"))
}

func TestIdleSleep_ActivityEdgeClearsStickySleepMarker(t *testing.T) {
	now := time.Now()
	old := now.Add(-time.Hour)
	srv := &config.ServerConfig{
		Name: "s", Enabled: true, ReconnectOnUse: true,
		IdleSleepTimeout: sleepDuration(15 * time.Minute),
	}
	retained := retainedConnected(true, old, old)
	retained.Connected = false
	retained.Sleeping = true
	retained.Idle = &idlesleep.Counters{ConsecutiveIdle: 5, LastWake: old}
	sup, _, snap := idleSleepFixture(t, &config.Config{}, srv, retained)

	// The wake attempt failed: still disconnected, but the call advanced
	// LastActivity. The marker must not suppress the next reconnect.
	actual := &ServerState{Name: "s", Connected: false, LastActivity: now, ConnectedAt: old}
	sup.updateSnapshot(snap, map[string]*ServerState{"s": actual})

	updated := sup.CurrentSnapshot().Servers["s"]
	require.False(t, updated.Sleeping)
	require.Len(t, updated.Tools, 1, "sleep tools are retained on a failed wake")
	require.NotNil(t, updated.Idle)
	require.Zero(t, updated.Idle.ConsecutiveIdle, "adaptive hysteresis restarts on the activity edge")

	plan := sup.computeReconcilePlan(snap, map[string]*ServerState{"s": actual}, map[string]bool{})
	require.Equal(t, ActionConnect, plan.Actions["s"], "normal reconnect rules must apply again")
}

func TestIdleSleep_NoSleepWithoutCompletedDiscoveryStamp(t *testing.T) {
	old := time.Now().Add(-16 * time.Minute)
	srv := &config.ServerConfig{
		Name: "s", Enabled: true, ReconnectOnUse: true,
		IdleSleepTimeout: sleepDuration(15 * time.Minute),
	}
	for _, tc := range []struct {
		name    string
		stamp   func(*ServerState)
		wantAct ReconcileAction
	}{
		{"no_discovery_pass", func(*ServerState) {}, ActionNone},
		{"stale_epoch", func(s *ServerState) { s.ToolsDiscovered = true; s.DiscoveryEpoch = 2; s.ConnectionEpoch = 1 }, ActionNone},
		{"completed_pass", stampDiscovery, ActionSleep},
	} {
		t.Run(tc.name, func(t *testing.T) {
			retained := retainedConnected(true, old, old.Add(-time.Hour))
			tc.stamp(retained)
			sup, up, snap := idleSleepFixture(t, &config.Config{}, srv, retained)
			require.NoError(t, up.ConnectServer(context.Background(), "s"))
			stampActual(t, up, func(state *ServerState) {
				state.LastActivity = old
				state.ConnectedAt = old.Add(-time.Hour)
			})

			plan := sup.computeReconcilePlan(snap, up.GetAllStates(), map[string]bool{})
			require.Equal(t, tc.wantAct, plan.Actions["s"])
		})
	}
}

func TestIdleSleep_BoundsOnlyAdaptiveReachesEvaluate(t *testing.T) {
	old := time.Now().Add(-2 * time.Hour)
	min := config.Duration(time.Minute)
	global := &config.Config{IdleSleepMode: idlesleep.ModeAdaptive, IdleSleepMin: &min}
	srv := &config.ServerConfig{Name: "s", Enabled: true, ReconnectOnUse: true}
	retained := retainedConnected(true, old, old)
	stampDiscovery(retained)
	retained.Idle = &idlesleep.Counters{ConsecutiveIdle: 3, LastWake: old.Add(-time.Hour)}
	sup, up, snap := idleSleepFixture(t, global, srv, retained)
	require.NoError(t, up.ConnectServer(context.Background(), "s"))
	stampActual(t, up, func(state *ServerState) {
		state.LastActivity = old
		state.ConnectedAt = old
	})

	require.True(t, adaptiveBoundsArmed(global, srv), "bounds alone arm adaptive mode")
	require.True(t, idleSleepEnabled(global, srv), "the enable helpers must agree with idleSleepInput")
	plan := sup.computeReconcilePlan(snap, up.GetAllStates(), map[string]bool{})
	require.Equal(t, ActionSleep, plan.Actions["s"], "no timer, but adaptive bounds reach Evaluate")
	require.Equal(t, idlesleep.ReasonAdaptive, plan.SleepReasons["s"])
}
