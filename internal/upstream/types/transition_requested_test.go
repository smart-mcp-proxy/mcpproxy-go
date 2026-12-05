package types

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// QA of v0.76.0-rc.2: a disconnect MCPProxy asked for (quarantine, disable,
// removal, shutdown) is recorded as requested; the same change made by the
// reconnect paths after a failure is not.
func TestTransitionCapture_RequestedDisconnectIsMarked(t *testing.T) {
	sm := NewStateManager()
	sink := &transitionSink{}
	sm.SetTransitionObserver(sink.observe)

	sm.TransitionTo(StateConnecting)
	sm.TransitionTo(StateReady)
	sm.ResetOnRequest() // Ready -> Disconnected, on purpose
	sm.TransitionTo(StateConnecting)
	sm.TransitionTo(StateReady)
	sm.Reset() // Ready -> Disconnected, a reconnect after a failure
	sm.TransitionTo(StateConnecting)
	sm.ResetOnRequest() // not out of Ready: nothing to mark

	got := sink.await(t, 8)
	require.Len(t, got, 8)
	assert.Equal(t, StateReady, got[2].From)
	assert.Equal(t, StateDisconnected, got[2].To)
	assert.True(t, got[2].Requested, "the requested disconnect out of Ready is marked")
	for i, tr := range got {
		if i != 2 {
			assert.False(t, tr.Requested, "transition %d (%s -> %s)", i, tr.From, tr.To)
		}
	}
}

// Folding keeps which moves out of Ready were requested: the record shows
// the last one, and counts the hidden ones.
func TestTransitionCapture_FoldingKeepsRequestedDisconnects(t *testing.T) {
	req := Transition{From: StateReady, To: StateDisconnected, Requested: true}
	connecting := Transition{From: StateDisconnected, To: StateConnecting}
	ready := Transition{From: StateConnecting, To: StateReady}

	// A requested disconnect folded with the step after it is still the
	// requested disconnect.
	f, _ := foldPair(req, connecting)
	assert.Equal(t, StateReady, f.From)
	assert.True(t, f.Requested)
	assert.Zero(t, f.FoldedLost)
	assert.Zero(t, f.FoldedRequested)

	// Requested disconnect, reconnect: the hidden move out of Ready is a
	// requested one.
	f, _ = foldPair(f, ready)
	assert.Equal(t, Transition{From: StateReady, To: StateReady, Folded: 2, FoldedLost: 1, FoldedRestored: 1,
		Requested: true, FoldedRequested: 1}, f)

	// ...then a real loss: the record shows the loss, which was not
	// requested, and still counts the hidden requested one.
	f, _ = foldPair(f, Transition{From: StateReady, To: StateError})
	assert.Equal(t, StateReady, f.From)
	assert.Equal(t, StateError, f.To)
	assert.False(t, f.Requested, "the shown loss is real")
	assert.Equal(t, 1, f.FoldedLost)
	assert.Equal(t, 1, f.FoldedRequested)

	// A real loss, a recovery, then a requested disconnect: the shown move is
	// requested, the hidden one is not.
	g, _ := foldPair(Transition{From: StateReady, To: StateError}, Transition{From: StateError, To: StateReady})
	g, _ = foldPair(g, req)
	assert.True(t, g.Requested)
	assert.Equal(t, 1, g.FoldedLost)
	assert.Zero(t, g.FoldedRequested)
}
