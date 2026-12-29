package supervisor

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/types"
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

// A wake attempt that advanced LastActivity but left the server disconnected
// is a FAILED wake: reconcile clears the marker (so retry/backoff applies) but
// must not report server.woken or log a wake.
func TestIdleSleep_ReconcileFailedWakeDoesNotReportWoken(t *testing.T) {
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

	core, logs := observer.New(zap.InfoLevel)
	sup, _, snap := idleSleepFixture(t, &config.Config{}, srv, retained)
	sup.logger = zap.New(core)
	events := sup.Subscribe()

	actual := &ServerState{Name: "s", Connected: false, LastActivity: newer, ConnectedAt: old}
	sup.updateSnapshot(snap, map[string]*ServerState{"s": actual})

	state := sup.CurrentSnapshot().Servers["s"]
	require.False(t, state.Sleeping, "the retained marker must still be cleared so retry can run")

	require.Empty(t, drainWakeEvents(events), "a failed wake must not emit server.woken")
	require.Empty(t, logs.FilterMessage("Server woken from idle sleep").All(),
		"a failed wake must not log a wake")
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
// marker without claiming a wake; the later connect must not emit a duplicate
// (the marker it would have reported on is already gone).
func TestIdleSleep_ActivityEdgeBeforeConnectEventDoesNotReportWoken(t *testing.T) {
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
	sup, up, snap := idleSleepFixture(t, &config.Config{}, srv, retained)
	events := sup.Subscribe()

	// Reconcile observes the wake activity while the manager is still
	// disconnected: this is the edge that clears the retained marker.
	actual := &ServerState{Name: "s", Connected: false, LastActivity: newer, ConnectedAt: old}
	sup.updateSnapshot(snap, map[string]*ServerState{"s": actual})
	require.False(t, sup.serverSleeping("s"))
	require.Empty(t, drainWakeEvents(events), "the activity edge alone must not publish server.woken")

	// The manager connect arrives afterwards: the marker is already gone, so
	// the connect handler has nothing to report either. One wake, zero claims.
	require.NoError(t, up.ConnectServer(context.Background(), "s"))
	sup.updateSnapshotFromEvent(connectionEvent("s", true))
	require.Empty(t, drainWakeEvents(events))
	require.False(t, sup.serverSleeping("s"))
}

// A failed wake returns the server to the ordinary retry policy (FR-022): the
// sleep marker no longer suppresses the plan, and the client's backoff still
// paces the next attempt.
func TestIdleSleep_FailedWakeFollowsRetryPolicy(t *testing.T) {
	now := time.Now()
	old := now.Add(-time.Hour)
	srv := &config.ServerConfig{Name: "s", Enabled: true, IdleSleepTimeout: sleepDuration(time.Minute)}
	retained := retainedConnected(true, old, old)
	retained.Connected = false
	retained.Sleeping = true
	sup, _, snap := idleSleepFixture(t, &config.Config{}, srv, retained)

	actual := &ServerState{Name: "s", Connected: false, LastActivity: now, ConnectedAt: old}
	sup.updateSnapshot(snap, map[string]*ServerState{"s": actual})
	plan := sup.computeReconcilePlan(snap, map[string]*ServerState{"s": actual}, map[string]bool{})
	require.Equal(t, ActionConnect, plan.Actions["s"], "no sleep marker may suppress the retry")

	// Inside the backoff window the ordinary policy waits.
	backoff := &ServerState{Name: "s", Connected: false, LastActivity: now,
		ConnectionInfo: &types.ConnectionInfo{State: types.StateError, RetryCount: 5, LastRetryTime: now}}
	sup.updateSnapshot(snap, map[string]*ServerState{"s": backoff})
	plan = sup.computeReconcilePlan(snap, map[string]*ServerState{"s": backoff}, map[string]bool{})
	require.Equal(t, ActionNone, plan.Actions["s"], "the backoff window is respected")
}

// ITEM 2: EmitWakeFailed writes a server.wake_failed event with reason "call"
// and the wake duration, distinct from the reconcile path's reason "retry".
func TestSupervisor_EmitWakeFailed(t *testing.T) {
	srv := &config.ServerConfig{Name: "s", Enabled: true, ReconnectOnUse: true}
	retained := &ServerState{Name: "s", Sleeping: true, Config: srv, Enabled: true}
	sup, _, _ := idleSleepFixture(t, &config.Config{}, srv, retained)

	events := sup.Subscribe()
	defer sup.Unsubscribe(events)

	sup.EmitWakeFailed("s", 123)

	select {
	case ev := <-events:
		assert.Equal(t, EventServerWakeFailed, ev.Type)
		assert.Equal(t, "s", ev.ServerName)
		assert.Equal(t, "call", ev.Payload["reason"])
		assert.Equal(t, int64(123), ev.Payload["wake_ms"])
	case <-time.After(2 * time.Second):
		t.Fatal("no server.wake_failed event emitted")
	}
	assert.Len(t, drainWakeEvents(events), 0, "no further wake-failed events")
}
