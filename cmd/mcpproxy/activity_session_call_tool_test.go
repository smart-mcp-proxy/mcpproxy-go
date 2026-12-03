package main

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
)

// The timeline door leaves out the call_tool_* row of a call whose tool_call
// row it shows. One it keeps (retention removed its tool_call row) is the
// record of that call and is named by the tool it called, as the Web UI
// names it; every other built-in keeps its own name.
func TestTimelineTableRow_CallToolRowIsNamedByTheToolItCalled(t *testing.T) {
	at := time.Date(2026, 12, 2, 17, 31, 26, 0, time.UTC)
	row := func(tool string, meta map[string]interface{}) []string {
		return timelineTableRow(&contracts.WorkSessionTimelineRow{
			Index: 3, Kind: contracts.TimelineKindInternalCall, At: at,
			Activity: &contracts.ActivityRecord{ID: "r3", Type: "internal_tool_call", ServerName: "reports", ToolName: tool, Status: "error", Metadata: meta},
		})
	}
	const target = 4
	assert.Equal(t, "reports:echo", row("call_tool_write", map[string]interface{}{"target_tool": "echo", "tool_variant": "call_tool_write"})[target])
	assert.Equal(t, "via call_tool_write", row("call_tool_write", map[string]interface{}{"target_tool": "echo", "tool_variant": "call_tool_write"})[8])
	assert.Equal(t, "reports:call_tool_read", row("call_tool_read", nil)[target], "an old row that names no tool keeps its name")
	assert.Equal(t, "reports:retrieve_tools", row("retrieve_tools", nil)[target], "other built-ins are unchanged")
}

// The call_tool_* row folded into a call's row leads its detail: the variant
// and the time the whole call took.
func TestTimelineTableRow_FoldedCallToolLeadsTheDetail(t *testing.T) {
	at := time.Date(2026, 12, 2, 17, 31, 26, 0, time.UTC)
	row := timelineTableRow(&contracts.WorkSessionTimelineRow{
		Index: 9, Kind: contracts.TimelineKindCall, At: at, Failed: true,
		Activity: &contracts.ActivityRecord{ID: "r9", Type: "tool_call", ServerName: "reports", ToolName: "echo", Status: "error",
			ErrorClass: "network", ErrorMessage: "transport closed", DurationMs: 4},
		CallTool: &contracts.ActivityRecord{ID: "m9", Type: "internal_tool_call", ServerName: "reports", ToolName: "call_tool_write", Status: "error", DurationMs: 385},
	})
	assert.Equal(t, "reports:echo", row[4])
	assert.Equal(t, "via call_tool_write 385ms · network: transport closed", row[8])
}

// Without a folded row (its event was dropped), the call row's own metadata
// names the variant and the time.
func TestTimelineTableRow_VariantFromTheCallRowMetadata(t *testing.T) {
	at := time.Date(2026, 12, 2, 17, 31, 26, 0, time.UTC)
	row := timelineTableRow(&contracts.WorkSessionTimelineRow{
		Index: 2, Kind: contracts.TimelineKindCall, At: at,
		Activity: &contracts.ActivityRecord{ID: "r2", Type: "tool_call", ServerName: "tickets", ToolName: "echo", Status: "success",
			Metadata: map[string]interface{}{"tool_variant": "call_tool_read", "variant_duration_ms": float64(45), "variant_duration_us": float64(45200)}},
	})
	assert.Equal(t, "via call_tool_read 45ms", row[8])
}

// A direct-surface call records the variant its annotations recommend in
// tool_variant; with no variant_duration it was not carried by one.
func TestTimelineTableRow_DirectCallIsNotAttributedToAVariant(t *testing.T) {
	at := time.Date(2026, 12, 2, 17, 31, 26, 0, time.UTC)
	row := timelineTableRow(&contracts.WorkSessionTimelineRow{
		Index: 3, Kind: contracts.TimelineKindCall, At: at,
		Activity: &contracts.ActivityRecord{ID: "r3", Type: "tool_call", ServerName: "tickets", ToolName: "echo", Status: "success",
			Metadata: map[string]interface{}{"tool_variant": "call_tool_read"}},
	})
	assert.Equal(t, "-", row[8])
}

func TestCallToolResponseAdds(t *testing.T) {
	assert.False(t, callToolResponseAdds(`{"content":[{"type":"text","text":"hello"}]}`, "hello"), "the same text, in its envelope")
	assert.False(t, callToolResponseAdds(`{"content":[{"type":"text","text":"a"},{"type":"text","text":"b"}]}`, "a\nb"))
	assert.False(t, callToolResponseAdds("same", "same"))
	assert.True(t, callToolResponseAdds(`{"content":[{"type":"text","text":""}]}`, ""), "the call row shows none")
	assert.True(t, callToolResponseAdds(`{"content":[{"type":"text","text":"the full text"}]}`, "the full"), "the call row's was shortened")
	assert.True(t, callToolResponseAdds(`{"content":[{"type":"text","text":"hello"}],"structuredContent":{"n":1}}`, "hello"))
	assert.True(t, callToolResponseAdds(`{"content":[{"type":"image","data":"..."}]}`, "[image:png len=3]"))
	assert.True(t, callToolResponseAdds(`{"content":[{"type":"text","text":"cut`, "cut"), "not JSON: shown")
	assert.True(t, callToolResponseAdds(`{"content":[{"type":"text","text":"hello","annotations":{"audience":["user"]}}]}`, "hello"), "annotations are more")
}

// A shed call: the limiter's row keeps its own error, the variant the
// message the agent got. Both are shown.
func TestTimelineTableRow_VariantErrorIsShownWhenItDiffers(t *testing.T) {
	at := time.Date(2026, 12, 2, 17, 31, 26, 0, time.UTC)
	row := timelineTableRow(&contracts.WorkSessionTimelineRow{
		Index: 4, Kind: contracts.TimelineKindCall, At: at, Failed: true,
		Activity: &contracts.ActivityRecord{ID: "r4", Type: "tool_call", ServerName: "tickets", ToolName: "echo", Status: "rejected", ErrorMessage: "queue full (limit 4)"},
		CallTool: &contracts.ActivityRecord{ID: "m4", Type: "internal_tool_call", ServerName: "tickets", ToolName: "call_tool_read", Status: "rejected", ErrorMessage: "Too many calls; retry in 2s", DurationMs: 3},
	})
	assert.True(t, strings.HasPrefix(row[8], "via call_tool_read 3ms · queue full (limit 4) · call_tool_read answered: Too many calls"), row[8])
}
