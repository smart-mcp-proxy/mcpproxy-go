package runtime

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/types"
)

// QA of v0.76.0-rc.2 (defect A): a connection MCPProxy closed on purpose
// (quarantine, disable, removal, a replaced client, shutdown) is not a lost
// connection. It gets no row, and the server is not marked down, so its next
// connect is not reported as a recovery either.
func TestUpstreamEvent_RequestedDisconnectIsNotALoss(t *testing.T) {
	for _, transport := range []string{"stdio", "http"} {
		_, ok := transitionEvent("srv", transport, types.Transition{
			From: types.StateReady, To: types.StateDisconnected, At: evBase, Requested: true,
		})
		assert.False(t, ok, "%s: a requested disconnect is not an event", transport)
	}

	svc, store := eventService(t)
	record := func(tr types.Transition) {
		for _, ev := range transitionEvents("srv", "stdio", tr) {
			svc.RecordUpstreamEvent(ev)
		}
	}
	record(types.Transition{From: types.StateConnecting, To: types.StateReady, At: evBase})
	record(types.Transition{From: types.StateReady, To: types.StateDisconnected, At: evBase.Add(30 * time.Second), Requested: true})
	record(types.Transition{From: types.StateConnecting, To: types.StateReady, At: evBase.Add(40 * time.Second)})
	assert.Empty(t, upstreamEventRows(t, store, "srv"), "a quarantine disconnect and the next connect leave no rows")

	// A real loss still is one.
	record(types.Transition{From: types.StateReady, To: types.StateError, At: evBase.Add(time.Minute), Err: errors.New("transport closed")})
	rows := upstreamEventRows(t, store, "srv")
	require.Len(t, rows, 1)
	assert.Equal(t, string(UpstreamProcessExited), rows[0].Metadata[UpstreamEventMetaKind])
}

// A logout's disconnect is requested too, and is still a login requirement.
func TestUpstreamEvent_RequestedLogoutDisconnectIsStillALoginRequirement(t *testing.T) {
	ev, ok := transitionEvent("srv", "http", types.Transition{
		From: types.StateReady, To: types.StateDisconnected, At: evBase, Requested: true, LoggedOut: true, Login: true,
	})
	require.True(t, ok)
	assert.Equal(t, UpstreamLoginRequired, ev.Kind)
}

// A folded record replays only the hidden losses that were not requested.
func TestTransitionEvents_FoldedRequestedDisconnectsAreNotReplayed(t *testing.T) {
	// Requested disconnect and reconnect, folded: nothing was lost.
	got := transitionEvents("srv", "http", types.Transition{
		From: types.StateReady, To: types.StateReady, At: evBase, Folded: 2,
		FoldedLost: 1, FoldedRestored: 1, Requested: true, FoldedRequested: 1,
	})
	for _, ev := range got {
		assert.NotEqual(t, UpstreamConnectionLost, ev.Kind)
	}

	// Two hidden losses, one of them requested, and a shown requested one.
	got = transitionEvents("srv", "http", types.Transition{
		From: types.StateReady, To: types.StateDisconnected, At: evBase, Folded: 4,
		FoldedLost: 2, FoldedRestored: 2, Requested: true, FoldedRequested: 1,
	})
	lost := 0
	for _, ev := range got {
		if ev.Kind == UpstreamConnectionLost {
			lost += ev.occurrences()
		}
	}
	assert.Equal(t, 1, lost, "only the real hidden loss is replayed")
}

// Review round 2: two requested disconnect/reconnect cycles and one real
// loss and recovery, folded. The reconnects after the requested disconnects
// are not counted as recoveries.
func TestTransitionEvents_FoldedReconnectsAfterRequestedDisconnectsAreNotRecoveries(t *testing.T) {
	svc, store := eventService(t)
	for _, ev := range transitionEvents("srv", "http", types.Transition{
		From: types.StateReady, To: types.StateReady, At: evBase, Folded: 6,
		FoldedLost: 3, FoldedRestored: 3, Requested: false, FoldedRequested: 2,
	}) {
		svc.RecordUpstreamEvent(ev)
	}
	total := map[string]int{}
	for _, r := range upstreamEventRows(t, store, "srv") {
		kind, _ := r.Metadata[UpstreamEventMetaKind].(string)
		switch n := r.Metadata[UpstreamEventMetaCount].(type) {
		case int:
			total[kind] += n
		case float64:
			total[kind] += int(n)
		}
	}
	assert.Equal(t, 1, total[string(UpstreamConnectionLost)])
	assert.Equal(t, 1, total[string(UpstreamConnectionRestored)])
}

// Review round 3: first connect, two real loss/recovery cycles, then a
// requested disconnect, folded. Both real losses and their recoveries are
// recorded, and the replay leaves the server up.
func TestTransitionEvents_FoldedEndingInARequestedDisconnectLeavesTheServerUp(t *testing.T) {
	svc, store := eventService(t)
	for _, ev := range transitionEvents("srv", "http", types.Transition{
		From: types.StateConnecting, To: types.StateDisconnected, At: evBase, Folded: 6,
		FoldedLost: 3, FoldedRestored: 3, Requested: true, FoldedRequested: 1,
	}) {
		svc.RecordUpstreamEvent(ev)
	}
	rows := upstreamEventRows(t, store, "srv")
	require.NotEmpty(t, rows)
	assert.Equal(t, string(UpstreamConnectionRestored), rows[len(rows)-1].Metadata[UpstreamEventMetaKind],
		"the replay ends with the server up")
	// Review round 4: both real recoveries are counted; the final requested
	// disconnect had none to take away.
	total := map[string]int{}
	for _, r := range rows {
		kind, _ := r.Metadata[UpstreamEventMetaKind].(string)
		switch n := r.Metadata[UpstreamEventMetaCount].(type) {
		case int:
			total[kind] += n
		case float64:
			total[kind] += int(n)
		}
	}
	assert.Equal(t, 2, total[string(UpstreamConnectionLost)])
	assert.Equal(t, 2, total[string(UpstreamConnectionRestored)])

	// The next ordinary connect is not a recovery.
	before := len(rows)
	for _, ev := range transitionEvents("srv", "http", types.Transition{From: types.StateConnecting, To: types.StateReady, At: evBase.Add(time.Minute)}) {
		svc.RecordUpstreamEvent(ev)
	}
	assert.Len(t, upstreamEventRows(t, store, "srv"), before)
}

// Review round 5: from connecting, three hidden moves out of Ready of which
// one was requested and the last was real. Every ordering has a recovery
// after a real loss, so one is recorded, and the server ends down.
func TestTransitionEvents_FoldedRealLossesKeepARecoveryBetweenThem(t *testing.T) {
	svc, store := eventService(t)
	for _, ev := range transitionEvents("srv", "http", types.Transition{
		From: types.StateConnecting, To: types.StateError, At: evBase, Err: errors.New("x"), Folded: 6,
		FoldedLost: 3, FoldedRestored: 3, Requested: false, FoldedRequested: 1,
	}) {
		svc.RecordUpstreamEvent(ev)
	}
	rows := upstreamEventRows(t, store, "srv")
	kinds := map[string]bool{}
	for _, r := range rows {
		kind, _ := r.Metadata[UpstreamEventMetaKind].(string)
		kinds[kind] = true
	}
	assert.True(t, kinds[string(UpstreamConnectionRestored)], "a recovery after a real loss is recorded")
	// The server ends down: the next connect is a recovery. (Same-minute
	// repeats merge into one row, so the row order does not show it.)
	assert.True(t, svc.upstreamEvents.down["srv"], "the server ends down")
}

// Review round 1: connect, requested disconnect, reconnect, real loss, all
// folded into one record that shows no move out of Ready. The replay must end
// with the server down, so the genuine recovery after it is recorded.
func TestTransitionEvents_FoldedRealLastLossLeavesTheServerDown(t *testing.T) {
	svc, store := eventService(t)
	folded := types.Transition{
		From: types.StateConnecting, To: types.StateError, At: evBase, Err: errors.New("x"), Folded: 4,
		FoldedLost: 2, FoldedRestored: 2, Requested: false, FoldedRequested: 1,
	}
	for _, ev := range transitionEvents("srv", "http", folded) {
		svc.RecordUpstreamEvent(ev)
	}
	rows := upstreamEventRows(t, store, "srv")
	require.Len(t, rows, 1)
	assert.Equal(t, string(UpstreamConnectionLost), rows[0].Metadata[UpstreamEventMetaKind])

	for _, ev := range transitionEvents("srv", "http", types.Transition{From: types.StateConnecting, To: types.StateReady, At: evBase.Add(time.Minute)}) {
		svc.RecordUpstreamEvent(ev)
	}
	rows = upstreamEventRows(t, store, "srv")
	require.Len(t, rows, 2)
	assert.Equal(t, string(UpstreamConnectionRestored), rows[1].Metadata[UpstreamEventMetaKind], "the real recovery is recorded")
}
