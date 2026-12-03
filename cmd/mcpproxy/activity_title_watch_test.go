package main

import (
	"bytes"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func captureWatch(t *testing.T, eventType, data string) string {
	t.Helper()
	oldStdout := os.Stdout
	r, w, _ := os.Pipe()
	os.Stdout = w
	displayActivityEvent(eventType, data, "json")
	w.Close()
	os.Stdout = oldStdout
	var buf bytes.Buffer
	_, _ = io.Copy(&buf, r)
	return strings.TrimSpace(buf.String())
}

// Spec 137: title decisions stream as activity.tool_title_change but are
// recorded as tool_title_approved / tool_title_withheld; `activity watch`
// filters on the recorded type, as `activity list` does.
func TestDisplayActivityEvent_TitleDecisionsMatchRecordedType(t *testing.T) {
	for _, typ := range []string{"tool_title_withheld", "tool_title_approved"} {
		data := `{"payload":{"server_name":"gh","tool_name":"t","activity_type":"` + typ + `"},"timestamp":1234567890}`

		oldType, oldView := activityType, activityView
		activityType, activityView = typ, ""
		assert.NotEmpty(t, captureWatch(t, "activity.tool_title_change", data), "--type %s", typ)
		activityType = "tool_title_change"
		assert.Empty(t, captureWatch(t, "activity.tool_title_change", data), "the stream suffix is not an activity type")
		activityType, activityView = "", "system"
		assert.NotEmpty(t, captureWatch(t, "activity.tool_title_change", data), "--view system %s", typ)
		activityType, activityView = "", "calls"
		assert.Empty(t, captureWatch(t, "activity.tool_title_change", data), "--view calls %s", typ)
		activityType, activityView = oldType, oldView
	}
}
