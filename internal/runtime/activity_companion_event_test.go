package runtime

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// A companion decision's stream event says so at the top level (the
// attribution's `_companion` mark is withheld from subscribers), so a consumer
// that lists one row per attempt — `activity watch --view calls` — can skip
// it, as the attempts list does. The record keeps its Companion mark.
func TestEmitActivityPolicyDecision_CompanionFlagOnEvent(t *testing.T) {
	rt := &Runtime{logger: zap.NewNop(), eventSubs: make(map[chan Event]struct{})}
	ch := rt.SubscribeEvents()
	defer rt.UnsubscribeEvents(ch)

	next := func() Event {
		select {
		case evt := <-ch:
			return evt
		case <-time.After(2 * time.Second):
			t.Fatal("no activity.policy_decision event")
			return Event{}
		}
	}

	rt.EmitActivityPolicyDecisionAttributed("everything", "echo", "s1", "r1", "blocked", "not callable", "", ActivityAttribution{Companion: true})
	companion := next()
	assert.Equal(t, true, companion.Payload["companion"])

	rt.EmitActivityPolicyDecisionAttributed("everything", "echo", "s1", "r2", "blocked", "denied by profile", "", ActivityAttribution{})
	refused := next()
	assert.NotContains(t, refused.Payload, "companion")

	store, cleanup := setupTestStorage(t)
	defer cleanup()
	svc := NewActivityService(store, zap.NewNop())
	svc.handleEvent(companion)
	records, _, err := store.ListActivities(storage.DefaultActivityFilter())
	require.NoError(t, err)
	require.Len(t, records, 1)
	assert.True(t, records[0].Companion)
}
