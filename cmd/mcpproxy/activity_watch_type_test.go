package main

import (
	"bytes"
	"io"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
)

// `activity watch --type` takes the same comma-separated list of recorded
// types as `activity list`.
func TestDisplayActivityEvent_TypeFilter(t *testing.T) {
	oldType, oldView := activityType, activityView
	t.Cleanup(func() { activityType, activityView = oldType, oldView })

	const data = `{"payload":{"server_name":"gh"},"timestamp":1234567890}`
	start, stop := string(runtime.EventTypeActivitySystemStart), string(runtime.EventTypeActivitySystemStop)
	call, read := string(runtime.EventTypeActivityToolCallCompleted), string(runtime.EventTypeActivityResourceRead)

	for _, tc := range []struct {
		types, view, event string
		shown              bool
	}{
		{"resource_read,tool_call", "", call, true},
		{"resource_read,tool_call", "", read, true},
		{"resource_read, tool_call", "", call, true},
		{"resource_read,tool_call", "", start, false},
		{"tool_call", "", call, true},
		{"internal_tool_call", "", call, false},
		{"system_start", "", start, true},
		{"system_start", "", stop, false},
		{"system_stop", "", stop, true},
		{"system_start,system_stop,config_change", "", stop, true},
		{"system", "", start, false}, // a stream name, not an activity type
		{"", "system", start, true},
		{"", "system", stop, true},
		{"", "calls", start, false},
		// --type overrides --view.
		{"system_start,tool_call", "calls", start, true},
	} {
		activityType, activityView = tc.types, tc.view
		assert.Equal(t, tc.shown, captureWatch(t, tc.event, data) != "", "--type %q --view %q: %s", tc.types, tc.view, tc.event)
	}
}

// A start or stop is printed as such, not as an unknown event.
func TestDisplayActivityEvent_SystemEventLines(t *testing.T) {
	oldType, oldView := activityType, activityView
	t.Cleanup(func() { activityType, activityView = oldType, oldView })
	activityType, activityView = "", ""

	table := func(eventType, data string) string {
		t.Helper()
		old := os.Stdout
		r, w, err := os.Pipe()
		assert.NoError(t, err)
		os.Stdout = w
		displayActivityEvent(eventType, data, "table")
		w.Close()
		os.Stdout = old
		var buf bytes.Buffer
		_, _ = io.Copy(&buf, r)
		return buf.String()
	}
	assert.Contains(t, table(string(runtime.EventTypeActivitySystemStart),
		`{"payload":{"version":"1.2.3","listen_address":"127.0.0.1:8080"},"timestamp":1}`), "Started v1.2.3 on 127.0.0.1:8080")
	assert.Contains(t, table(string(runtime.EventTypeActivitySystemStop),
		`{"payload":{"reason":"signal","signal":"SIGTERM"},"timestamp":1}`), "Stopped: signal (signal: SIGTERM)")
}
