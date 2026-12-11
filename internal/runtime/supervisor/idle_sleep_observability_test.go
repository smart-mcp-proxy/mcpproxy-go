package supervisor

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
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

	core, logs := observer.New(zap.InfoLevel)
	sup, _, snap := idleSleepFixture(t, &config.Config{}, srv, retained)
	sup.logger = zap.New(core)
	events := sup.Subscribe()

	actual := &ServerState{Name: "s", Connected: false, LastActivity: newer, ConnectedAt: old}
	sup.updateSnapshot(snap, map[string]*ServerState{"s": actual})

	state := sup.CurrentSnapshot().Servers["s"]
	require.False(t, state.Sleeping, "the retained marker must still be cleared")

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
