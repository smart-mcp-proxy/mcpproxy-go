package upstream

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/types"
)

// Review round 3: a replaced instance's transitions are dropped, except the
// lost connection of one that was found broken before it was replaced.
func TestDeliverTransitionOf(t *testing.T) {
	lost := types.Transition{From: types.StateReady, To: types.StateDisconnected}
	requested := types.Transition{From: types.StateReady, To: types.StateDisconnected, Requested: true}
	connecting := types.Transition{From: types.StateDisconnected, To: types.StateConnecting}

	for _, tr := range []types.Transition{lost, requested, connecting} {
		assert.True(t, deliverTransitionOf(false, tr), "a registered instance's transitions are delivered")
	}
	assert.True(t, deliverTransitionOf(true, lost), "a replaced instance whose connection broke lost it")
	assert.False(t, deliverTransitionOf(true, requested), "a replaced instance closed on purpose is no event")
	assert.False(t, deliverTransitionOf(true, connecting))
}
