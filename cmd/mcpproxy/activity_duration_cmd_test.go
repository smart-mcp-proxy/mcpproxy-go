package main

import (
	"encoding/json"

	"github.com/spf13/cobra"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func decodeActivity(t *testing.T, s string) map[string]interface{} {
	t.Helper()
	var m map[string]interface{}
	require.NoError(t, json.Unmarshal([]byte(s), &m))
	return m
}

// TestActivityDuration_CLIShowsSubMillisecondCalls: a measured call under a
// millisecond (duration_us set, no duration_ms) renders as "<1ms" in
// `activity list`, `activity show` and `activity watch`, and a row with no
// measurement renders "-" (as `activity session` does), never "0ms".
func TestActivityDuration_CLIShowsSubMillisecondCalls(t *testing.T) {
	cases := []struct {
		name string
		json string
		want string
	}{
		{name: "measured 300µs", json: `{"duration_us": 300}`, want: "<1ms"},
		{name: "measured 0µs", json: `{"duration_us": 0}`, want: "<1ms"},
		{name: "measured 4.2ms", json: `{"duration_ms": 4, "duration_us": 4200}`, want: "4ms"},
		{name: "stored before duration_us", json: `{"duration_ms": 7}`, want: "7ms"},
		{name: "not measured", json: `{}`, want: "-"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			act := decodeActivity(t, tc.json)
			assert.Equal(t, tc.want, activityDurationCell(act))

			act["id"], act["type"], act["server_name"], act["tool_name"], act["status"] = "01X", "tool_call", "srv", "echo", "success"
			headers, rows := activityListRows([]map[string]interface{}{act})
			require.Len(t, rows, 1)
			col := -1
			for i, h := range headers {
				if h == "DURATION" {
					col = i
				}
			}
			require.GreaterOrEqual(t, col, 0, "activity list has a DURATION column")
			assert.Equal(t, tc.want, rows[0][col], "activity list DURATION cell")
			assert.True(t, strings.HasSuffix(formatToolCallEvent(act, "12:00:00"), " "+tc.want), "activity watch line")
		})
	}
}

// TestActivityShow_DurationLine runs `activity show` against a canned detail.
func TestActivityShow_DurationLine(t *testing.T) {
	cases := map[string]string{
		`"duration_us": 300`:                      "<1ms",
		`"duration_ms": 12, "duration_us": 12345`: "12ms",
		`"error_class": "validation"`:             "-",
	}
	for extra, want := range cases {
		t.Run(want, func(t *testing.T) {
			newRESTRecorder(t, map[string]cannedResponse{
				"GET /api/v1/activity/01SHOW": okResp(`{"activity": ` +
					callActivity("01SHOW", "2026-11-26T22:00:01Z", "github", "list_issues", "success", extra) + `}`),
			})
			out, _, err := runCLI(t, func() *cobra.Command {
				root := &cobra.Command{Use: "activity"}
				root.AddCommand(&cobra.Command{Use: "show", Args: cobra.ExactArgs(1), RunE: runActivityShow})
				return root
			}, "table", "show", "01SHOW")
			require.NoError(t, err)
			assert.Contains(t, out, "Duration:     "+want+"\n")
		})
	}
}

// TestActivitySession_SubMillisecondCallHasDuration: `activity session <id>`
// prints "<1ms" for a measured fast call and "-" for a row with no run time.
func TestActivitySession_SubMillisecondCallHasDuration(t *testing.T) {
	body := `{"session": ` + timelineSessionJSON + `, "rows": [` + strings.Join([]string{
		timelineRow(0, "call", "2026-11-26T22:00:01Z", "",
			callActivity("01FAST", "2026-11-26T22:00:01Z", "github", "list_issues", "success", `"duration_us": 250`)),
		timelineRow(1, "call", "2026-11-26T22:00:02Z", `"failed": true`,
			callActivity("01NOTRUN", "2026-11-26T22:00:02Z", "github", "list_issues", "error", `"error_class": "validation"`)),
	}, ",") + `], "position": 0, "total_rows": 2, "failure_index": 1, "failure_total": 1,
	  "lifetime_failures": 1, "has_before": false, "has_after": false}`
	newRESTRecorder(t, map[string]cannedResponse{
		"GET /api/v1/work-sessions/ws-aaa/timeline": okResp(body),
	})
	out, _, err := runCLI(t, workSessionsTestRoot, "table", "session", "ws-aaa")
	require.NoError(t, err)
	for _, line := range strings.Split(out, "\n") {
		switch {
		case strings.Contains(line, "01FAST"):
			assert.Contains(t, line, "<1ms")
		case strings.Contains(line, "01NOTRUN"):
			assert.Regexp(t, `error\s+-\s+01NOTRUN`, line, "the DURATION cell is a dash")
		}
	}
	assert.Contains(t, out, "01FAST")
	assert.Contains(t, out, "01NOTRUN")
}
