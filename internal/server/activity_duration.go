package server

import (
	"time"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
)

// measuredSince is the activity duration of a call that ran from start until
// now. Use it only where the call actually ran (an upstream dispatch, or a
// built-in's own handler); a call refused before dispatch records
// runtime.NotMeasured() instead, so it shows no duration at all rather than
// "<1ms".
func measuredSince(start time.Time) runtime.ActivityDuration {
	return runtime.MeasuredDuration(time.Since(start))
}
