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
// an activity row (list/detail/timeline/SSE projector share
// storageToContractActivity; the export has its own JSON and CSV builders)
// keeps a sub-millisecond measurement and adds nothing to an unmeasured row.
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
			assert.Equal(t, "duration_us", header[len(header)-1], "a new CSV column is appended, never inserted")
		})
	}
}
