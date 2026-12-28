package httpapi

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

func int64Ptr(v int64) *int64 { return &v }

func durationKeys(t *testing.T, v any) map[string]any {
	t.Helper()
	raw, err := json.Marshal(v)
	require.NoError(t, err)
	var m map[string]any
	require.NoError(t, json.Unmarshal(raw, &m))
	out := map[string]any{}
	for _, k := range []string{"duration_ms", "duration_us"} {
		if x, ok := m[k]; ok {
			out[k] = x
		}
	}
	return out
}

// TestActivityDuration_ReadDoorsCarryMeasurement: every REST door that serves
// a stored activity row (list, detail, work-session timeline and the server
// edition projector share storageToContractActivity; the export has its own
// JSON and CSV builders) keeps a sub-millisecond measurement and adds nothing
// to an unmeasured row. SSE serialises the runtime event payload instead; its
// keys are checked in internal/runtime/activity_duration_test.go.
func TestActivityDuration_ReadDoorsCarryMeasurement(t *testing.T) {
	cases := []struct {
		name  string
		ms    int64
		us    *int64
		want  map[string]any
		csvMs string
		csvUs string
	}{
		{name: "measured 300µs", us: int64Ptr(300), want: map[string]any{"duration_us": float64(300)}, csvMs: "0", csvUs: "300"},
		{name: "measured 0µs", us: int64Ptr(0), want: map[string]any{"duration_us": float64(0)}, csvMs: "0", csvUs: "0"},
		{name: "measured 12ms", ms: 12, us: int64Ptr(12345), want: map[string]any{"duration_ms": float64(12), "duration_us": float64(12345)}, csvMs: "12", csvUs: "12345"},
		{name: "stored before duration_us", ms: 7, want: map[string]any{"duration_ms": float64(7)}, csvMs: "7", csvUs: ""},
		{name: "not measured", want: map[string]any{}, csvMs: "0", csvUs: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := &storage.ActivityRecord{
				ID: "01ABC", Type: storage.ActivityTypeToolCall, ServerName: "srv", ToolName: "echo",
				Status: "success", DurationMs: tc.ms, DurationUs: tc.us, Timestamp: time.Unix(0, 0).UTC(),
			}
			assert.Equal(t, tc.want, durationKeys(t, storageToContractActivity(rec)), "list/detail/timeline/SSE shape")
			assert.Equal(t, tc.want, durationKeys(t, storageToContractActivityForExport(rec, false)), "JSON export")

			header := strings.Split(strings.TrimSpace(activityExportCSVHeader), ",")
			row := strings.Split(strings.TrimSpace(activityToCSVRow(rec, false)), ",")
			require.Len(t, row, len(header))
			col := func(name string) string {
				for i, h := range header {
					if h == name {
						return row[i]
					}
				}
				t.Fatalf("no CSV column %q", name)
				return ""
			}
			assert.Equal(t, tc.csvMs, col("duration_ms"))
			assert.Equal(t, tc.csvUs, col("duration_us"))
			// Existing columns keep their positions; duration_us is appended,
			// then transport_request_id.
			assert.Equal(t, "id,type,source,server_name,tool_name,status,error_message,duration_ms,timestamp,session_id,request_id,response_truncated,parent_id,profile,profile_source,client_id,client_name,token_name,block_reason,duration_us,transport_request_id,policy_revision,policy_change_outcome,rule_id,rule_effect,decision_step,decision_reason,tool_tier,max_tier",
				strings.TrimSpace(activityExportCSVHeader))
		})
	}
}
