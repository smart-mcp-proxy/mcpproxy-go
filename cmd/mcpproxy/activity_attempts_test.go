package main

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// --view calls lists one row per call attempt, including attempts a profile,
// token or policy refused (blocking policy_decision rows), like the Web UI's
// Tool calls view. An explicit --type overrides the view and the selection.
func TestActivityViewAttempts(t *testing.T) {
	assert.True(t, activityViewAttempts("", "calls"))
	assert.False(t, activityViewAttempts("tool_call", "calls"), "--type overrides --view")
	assert.False(t, activityViewAttempts("", "all"))
	assert.False(t, activityViewAttempts("", "system"))
	assert.False(t, activityViewAttempts("", ""))
}

func TestActivityFilter_AttemptsQueryParam(t *testing.T) {
	f := &ActivityFilter{Type: "tool_call,internal_tool_call,policy_decision", Attempts: true, Limit: 10}
	require.NoError(t, f.Validate())
	assert.Equal(t, "true", f.ToQueryParams().Get("attempts"))

	g := &ActivityFilter{Limit: 10}
	assert.False(t, g.ToQueryParams().Has("attempts"))
}

func TestActivityExportQueryParams_ViewCallsSendsAttempts(t *testing.T) {
	prevView, prevType, prevFormat := activityView, activityType, activityExportFormat
	t.Cleanup(func() { activityView, activityType, activityExportFormat = prevView, prevType, prevFormat })
	activityExportFormat = "json"

	activityView, activityType = "calls", ""
	q, err := activityExportQueryParams()
	require.NoError(t, err)
	assert.Equal(t, "true", q.Get("attempts"))
	assert.Equal(t, "tool_call,internal_tool_call,policy_decision", q.Get("type"))

	activityView, activityType = "calls", "tool_call"
	q, err = activityExportQueryParams()
	require.NoError(t, err)
	assert.False(t, q.Has("attempts"))
}

// activity watch --view calls shows a refused attempt's blocking decision, but
// not an allow verdict and not a companion decision whose tool_call event is
// the attempt.
func TestDisplayActivityEvent_ViewCallsShowsRefusedAttempts(t *testing.T) {
	prevView, prevType := activityView, activityType
	t.Cleanup(func() { activityView, activityType = prevView, prevType })
	activityView, activityType = "calls", ""

	show := func(payload string) string {
		return captureStdoutOf(t, func() {
			displayActivityEvent("activity.policy_decision", `{"payload":`+payload+`,"timestamp":1234567890}`, "json")
		})
	}
	assert.NotEmpty(t, show(`{"server_name":"everything","tool_name":"echo","decision":"blocked","reason":"denied by profile"}`))
	assert.Empty(t, show(`{"server_name":"everything","tool_name":"echo","decision":"allow"}`))
	assert.Empty(t, show(`{"server_name":"everything","tool_name":"echo","decision":"blocked","companion":true}`))
}

// The call_tool_* event mirrors the tool_call event of the same dispatch: the
// calls view prints the attempt once, as the list does.
func TestDisplayActivityEvent_ViewCallsSkipsCallToolMirror(t *testing.T) {
	prevView, prevType := activityView, activityType
	t.Cleanup(func() { activityView, activityType = prevView, prevType })
	activityView, activityType = "calls", ""

	show := func(eventType, payload string) string {
		return captureStdoutOf(t, func() {
			displayActivityEvent(eventType, `{"payload":`+payload+`,"timestamp":1234567890}`, "json")
		})
	}
	assert.NotEmpty(t, show("activity.tool_call.completed", `{"server_name":"everything","tool_name":"echo","status":"success"}`))
	assert.Empty(t, show("activity.internal_tool_call.completed", `{"internal_tool_name":"call_tool_read","target_server":"everything","target_tool":"echo","status":"success"}`))
	assert.NotEmpty(t, show("activity.internal_tool_call.completed", `{"internal_tool_name":"retrieve_tools","status":"success"}`))
}
