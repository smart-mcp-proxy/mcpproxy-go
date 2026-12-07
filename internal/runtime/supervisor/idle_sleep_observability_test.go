package supervisor

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime/idlesleep"
)

func drainWakeEvents(ch <-chan Event) []Event {
	var out []Event
	for {
		select {
		case ev := <-ch:
			out = append(out, ev)
		default:
			return out
		}
	}
}

// SC-006: an adaptive sleep reports the derived threshold, not the
// raw resolved fixed timeout of 0 that bounds-only adaptive mode carries.
func TestIdleSleep_AdaptiveSleepEventAndLogCarryDerivedTimeout(t *testing.T) {
	tests := []struct {
		name string
		gaps []time.Duration
		want time.Duration
	}{
		{name: "ninety_second_gap", gaps: []time.Duration{90 * time.Second}, want: 90 * time.Second},
		{name: "no_gaps_falls_back_to_min", want: time.Minute},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			min := config.Duration(time.Minute)
			max := config.Duration(2 * time.Minute)
			// Explicit 0 removes the built-in 15m no-history fallback so the
			// adaptive min remains the threshold under test.
			global := &config.Config{
				IdleSleepMode:    idlesleep.ModeAdaptive,
				IdleSleepTimeout: sleepDuration(0),
				IdleSleepMin:     &min,
				IdleSleepMax:     &max,
			}
			srv := &config.ServerConfig{Name: "s", Enabled: true, ReconnectOnUse: true}
			last := time.Now().Add(-2 * time.Minute)
			retained := retainedConnected(true, last, last.Add(-time.Hour))
			stampDiscovery(retained)
			retained.Idle = &idlesleep.Counters{
				Gaps:            append([]time.Duration(nil), tc.gaps...),
				ConsecutiveIdle: 2,
				LastWake:        last.Add(-time.Hour),
			}

			core, logs := observer.New(zap.InfoLevel)
			sup, up, snap := idleSleepFixture(t, global, srv, retained)
			sup.logger = zap.New(core)
			require.NoError(t, up.ConnectServer(context.Background(), "s"))
			stampActual(t, up, func(state *ServerState) {
				state.LastActivity = last
				state.ConnectedAt = last.Add(-time.Hour)
			})

			plan := sup.computeReconcilePlan(snap, up.GetAllStates(), map[string]bool{})
			require.Equal(t, ActionSleep, plan.Actions["s"])
			require.Equal(t, idlesleep.ReasonAdaptive, plan.SleepReasons["s"])

			// Mirror reconcile's dispatch: the timeout attached to the action is
			// what the sleep event and Info log must report.
			current := sup.CurrentSnapshot().Servers["s"]
			timeout, idle := sleepTimings(snap.Config, srv, up.GetAllStates()["s"], current,
				plan.SleepReasons["s"], plan.Timestamp)
			require.Equal(t, tc.want, timeout)

			events := sup.Subscribe()
			require.NoError(t, sup.executeAction("s", plannedAction{
				Action:       ActionSleep,
				SleepReason:  plan.SleepReasons["s"],
				SleepTimeout: timeout,
				IdleDuration: idle,
			}, snap))

			eventsSeen := drainWakeEvents(events)
			require.Len(t, eventsSeen, 1)
			require.Equal(t, EventServerSleeping, eventsSeen[0].Type)
			require.Equal(t, idlesleep.ReasonAdaptive, eventsSeen[0].Payload["reason"])
			require.Equal(t, tc.want.String(), eventsSeen[0].Payload["timeout"])

			entries := logs.FilterMessage("Server put to sleep").All()
			require.Len(t, entries, 1)
			require.Equal(t, idlesleep.ReasonAdaptive, entries[0].ContextMap()["reason"])
			require.Equal(t, tc.want, entries[0].ContextMap()["timeout"])
		})
	}
}

// A wake detected only by reconcile (a failed reconnect whose call advanced
// LastActivity, with no connect event) emits exactly one canonical event/log.
func TestIdleSleep_ReconcileDetectedWakeEmitsEventAndLog(t *testing.T) {
	now := time.Now()
	old := now.Add(-10 * time.Minute)
	newer := now.Add(-time.Minute)
	srv := &config.ServerConfig{
		Name: "s", Enabled: true, ReconnectOnUse: true,
		IdleSleepTimeout: sleepDuration(time.Minute),
	}
	retained := retainedConnected(true, old, old)
	retained.Connected = false
	retained.Sleeping = true
	retained.Idle = &idlesleep.Counters{
		Gaps:            []time.Duration{2 * time.Minute},
		ConsecutiveIdle: 3,
		LastWake:        old,
	}

	core, logs := observer.New(zap.InfoLevel)
	sup, _, snap := idleSleepFixture(t, &config.Config{}, srv, retained)
	sup.logger = zap.New(core)
	events := sup.Subscribe()

	actual := &ServerState{Name: "s", Connected: false, LastActivity: newer, ConnectedAt: old}
	sup.updateSnapshot(snap, map[string]*ServerState{"s": actual})

	state := sup.CurrentSnapshot().Servers["s"]
	require.False(t, state.Sleeping, "the retained marker must still be cleared")
	require.Equal(t, []time.Duration{2 * time.Minute}, state.Idle.Gaps, "a wake records no gap")
	require.Zero(t, state.Idle.ConsecutiveIdle)
	require.True(t, state.Idle.LastWake.After(old), "the wake anchor advances")

	seen := drainWakeEvents(events)
	require.Len(t, seen, 1, "exactly one wake event on the reconcile-only path")
	require.Equal(t, EventServerWoken, seen[0].Type)
	require.Equal(t, wakeReasonOnUse, seen[0].Payload["reason"])
	entries := logs.FilterMessage("Server woken from idle sleep").All()
	require.Len(t, entries, 1)
	require.Equal(t, wakeReasonOnUse, entries[0].ContextMap()["reason"])
}

// When the upstream connect handler already emitted for this wake it cleared
// the retained marker; reconcile must not emit a second event/log.
func TestIdleSleep_ReconcileDoesNotDuplicateUpstreamWake(t *testing.T) {
	srv := &config.ServerConfig{
		Name: "s", Enabled: true, ReconnectOnUse: true,
		IdleSleepTimeout: sleepDuration(time.Minute),
	}
	retained := retainedConnected(true, time.Now(), time.Now())
	retained.Connected = false
	retained.Sleeping = true
	sup, up, snap := idleSleepFixture(t, &config.Config{}, srv, retained)
	require.NoError(t, up.ConnectServer(context.Background(), "s"))
	events := sup.Subscribe()

	sup.updateSnapshotFromEvent(connectionEvent("s", true))
	require.Len(t, drainWakeEvents(events), 1, "upstream handler emitted the wake")
	require.False(t, sup.serverSleeping("s"))

	core, logs := observer.New(zap.InfoLevel)
	sup.logger = zap.New(core)
	stampActual(t, up, func(state *ServerState) { state.LastActivity = time.Now() })
	sup.updateSnapshot(snap, up.GetAllStates())

	require.Empty(t, drainWakeEvents(events), "reconcile must not duplicate the wake")
	require.Empty(t, logs.FilterMessage("Server woken from idle sleep").All())
	require.False(t, sup.serverSleeping("s"))
}

// A wake-on-use can advance LastActivity before the manager's connect event
// reaches the supervisor. Reconcile sees the activity edge first and clears the
// marker; the later connect must neither swallow nor duplicate the woken event.
func TestIdleSleep_ActivityEdgeBeforeConnectEventEmitsOneWake(t *testing.T) {
	now := time.Now()
	old := now.Add(-10 * time.Minute)
	newer := now.Add(-time.Minute)
	srv := &config.ServerConfig{
		Name: "s", Enabled: true, ReconnectOnUse: true,
		IdleSleepTimeout: sleepDuration(time.Minute),
	}
	retained := retainedConnected(true, old, old)
	retained.Connected = false
	retained.Sleeping = true
	retained.Idle = &idlesleep.Counters{
		Gaps:            []time.Duration{2 * time.Minute},
		ConsecutiveIdle: 3,
		LastWake:        old,
	}
	sup, up, snap := idleSleepFixture(t, &config.Config{}, srv, retained)
	events := sup.Subscribe()

	// Reconcile observes the wake activity while the manager is still
	// disconnected: this is the edge that clears the retained marker.
	actual := &ServerState{Name: "s", Connected: false, LastActivity: newer, ConnectedAt: old}
	sup.updateSnapshot(snap, map[string]*ServerState{"s": actual})
	require.False(t, sup.serverSleeping("s"))
	first := drainWakeEvents(events)
	require.Len(t, first, 1, "the activity edge must publish server.woken")
	require.Equal(t, EventServerWoken, first[0].Type)

	// The manager connect arrives afterwards: the wake is already published.
	require.NoError(t, up.ConnectServer(context.Background(), "s"))
	sup.updateSnapshotFromEvent(connectionEvent("s", true))
	require.Empty(t, drainWakeEvents(events), "the later connect must not emit a second wake")
	require.False(t, sup.serverSleeping("s"))
}

// The adaptive gap must use the real activity stamp, not the 30 s reconcile
// tick, which would bias every gap by up to one interval.
func TestIdleSleep_ActivityGapUsesRealStampNotReconcileTick(t *testing.T) {
	now := time.Now()
	old := now.Add(-10 * time.Minute)
	realActivity := now.Add(-5 * time.Minute)
	srv := &config.ServerConfig{Name: "s", Enabled: true, ReconnectOnUse: true}
	retained := retainedConnected(true, old, old)
	retained.Idle = &idlesleep.Counters{LastWake: old}
	sup, _, snap := idleSleepFixture(t, &config.Config{}, srv, retained)

	actual := &ServerState{Name: "s", Connected: true, LastActivity: realActivity, ConnectedAt: old}
	sup.updateSnapshot(snap, map[string]*ServerState{"s": actual})

	got := sup.CurrentSnapshot().Servers["s"].Idle
	require.Equal(t, []time.Duration{5 * time.Minute}, got.Gaps)
	require.Equal(t, realActivity, got.LastWake)
}
