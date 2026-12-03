package runtime

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// A call made through call_tool_read / _write / _destructive is shown as one
// row: the upstream tool_call row. That row carries how long the whole
// call_tool_* call took end to end (variant_duration_ms / _us), next to its
// own upstream duration, so the call_tool_* row adds nothing a reader needs.
func TestActivityToolCall_CarriesTheVariantDuration(t *testing.T) {
	emit := func(outcome ActivityCallOutcome) func(rt *Runtime) {
		return func(rt *Runtime) {
			rt.EmitActivityToolCallCompletedAttributed("tickets", "export_report", "", "req-1", "mcp", "error", "transport closed",
				MeasuredDuration(323*time.Millisecond), nil, "", false, "call_tool_write", nil, "", "", 0, 0, "", nil, "", "",
				ActivityAttribution{}, outcome)
		}
	}

	rec, _, _ := storedDurationKeys(t, emit(ActivityCallOutcome{VariantDuration: MeasuredDuration(385400 * time.Microsecond)}))
	assert.Equal(t, int64(323), rec.DurationMs)
	assert.Equal(t, "call_tool_write", rec.Metadata["tool_variant"])
	assert.EqualValues(t, 385, rec.Metadata["variant_duration_ms"])
	assert.EqualValues(t, 385400, rec.Metadata["variant_duration_us"])

	// No call_tool_* call carried it (REST, code_execution, a refusal before
	// dispatch): no variant duration.
	rec, _, _ = storedDurationKeys(t, emit(ActivityCallOutcome{}))
	assert.NotContains(t, rec.Metadata, "variant_duration_ms")
	assert.NotContains(t, rec.Metadata, "variant_duration_us")
}
