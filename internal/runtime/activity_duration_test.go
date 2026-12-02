package runtime

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// storedDurationKeys emits one activity through emit, stores it through the
// activity service and returns the duration keys of the stored record's JSON.
func storedDurationKeys(t *testing.T, emit func(rt *Runtime)) (record *storage.ActivityRecord, keys map[string]any, event map[string]any) {
	t.Helper()
	store, cleanup := setupTestStorage(t)
	t.Cleanup(cleanup)
	svc := NewActivityService(store, zap.NewNop())
	rt := &Runtime{
		eventSubs:         make(map[chan Event]struct{}),
		internalEventSubs: make(map[chan Event]struct{}),
	}
	sub := rt.subscribeInternalEvents()
	defer rt.UnsubscribeEvents(sub)
	// The public channel is what the SSE door (/events) reads: the event after
	// eventWithoutDetectorPayload, serialised as it is (masking only rewrites
	// text). Its duration keys are what /events subscribers receive.
	public := rt.SubscribeEvents()
	defer rt.UnsubscribeEvents(public)

	emit(rt)
	event = map[string]any{}
	select {
	case evt := <-public:
		for _, k := range []string{"duration_ms", "duration_us"} {
			if v, ok := evt.Payload[k]; ok {
				event[k] = v
			}
		}
	case <-time.After(time.Second):
		t.Fatal("no public activity event published")
	}
	select {
	case evt := <-sub:
		svc.handleEvent(evt)
	case <-time.After(time.Second):
		t.Fatal("no activity event published")
	}

	records, _, err := store.ListActivities(storage.DefaultActivityFilter())
	require.NoError(t, err)
	require.Len(t, records, 1)
	raw, err := json.Marshal(records[0])
	require.NoError(t, err)
	var m map[string]any
	require.NoError(t, json.Unmarshal(raw, &m))
	keys = map[string]any{}
	for _, k := range []string{"duration_ms", "duration_us"} {
		if v, ok := m[k]; ok {
			keys[k] = v
		}
	}
	return records[0], keys, event
}

// TestActivityDuration_StoredRecordTellsMeasuredFromNotMeasured is the
// regression for fast calls showing no duration: a dispatched call that took
// under a millisecond used to be stored exactly like a call that never ran
// (no duration_ms, nothing else). The measurement now survives as
// duration_us, while duration_ms keeps its whole-millisecond meaning.
func TestActivityDuration_StoredRecordTellsMeasuredFromNotMeasured(t *testing.T) {
	cases := []struct {
		name     string
		duration ActivityDuration
		want     map[string]any
	}{
		{name: "measured 400µs", duration: MeasuredDuration(400 * time.Microsecond), want: map[string]any{"duration_us": float64(400)}},
		{name: "measured 0 (coarse clock)", duration: MeasuredDuration(0), want: map[string]any{"duration_us": float64(0)}},
		{name: "measured 4.2ms", duration: MeasuredDuration(4200 * time.Microsecond), want: map[string]any{"duration_ms": float64(4), "duration_us": float64(4200)}},
		{name: "not measured", duration: NotMeasured(), want: map[string]any{}},
		{name: "not measured after a 7ms wait", duration: NotMeasuredAfter(7 * time.Millisecond), want: map[string]any{}},
	}
	emitters := map[string]func(rt *Runtime, d ActivityDuration){
		"tool_call": func(rt *Runtime, d ActivityDuration) {
			rt.EmitActivityToolCallCompleted("srv", "echo", "", "req-1", "mcp", "success", "", d,
				nil, "", false, "", nil, "", "", 0, 0, "", nil, "")
		},
		"internal_tool_call": func(rt *Runtime, d ActivityDuration) {
			rt.EmitActivityInternalToolCall("retrieve_tools", "", "", "", "", "req-1", "success", "", d, nil, "ok", nil, "")
		},
		"prompt_get": func(rt *Runtime, d ActivityDuration) {
			rt.EmitActivityPromptGet("srv", "greet", "", "req-1", "success", "", d, nil, nil)
		},
	}
	for kind, emit := range emitters {
		for _, tc := range cases {
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				rec, keys, event := storedDurationKeys(t, func(rt *Runtime) { emit(rt, tc.duration) })
				assert.Equal(t, tc.want, keys)
				assert.Equal(t, tc.duration.Milliseconds(), rec.DurationMs, "duration_ms keeps whole milliseconds")
				// Event payload (SSE): duration_ms always, as before; duration_us only when measured.
				assert.Equal(t, tc.duration.Milliseconds(), event["duration_ms"])
				if us, ok := tc.want["duration_us"]; ok {
					assert.Equal(t, int64(us.(float64)), event["duration_us"])
				} else {
					assert.NotContains(t, event, "duration_us")
				}
			})
		}
	}
}

func TestMeasuredDuration_NegativeReadingIsZero(t *testing.T) {
	d := MeasuredDuration(-time.Millisecond)
	assert.True(t, d.Measured())
	assert.Equal(t, int64(0), d.Milliseconds())
	assert.False(t, NotMeasured().Measured())

	// A refusal after a wait: no run time for the row, elapsed kept for audit.
	after := NotMeasuredAfter(7 * time.Millisecond)
	assert.False(t, after.Measured())
	assert.Equal(t, int64(0), after.Milliseconds())
	assert.Equal(t, int64(7), after.ElapsedMilliseconds())
}
