package server

import (
	"context"
	"time"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/transport"
)

// measuredSince is the activity duration of a call that ran from start until
// now. Use it only where the call actually ran (an upstream dispatch, or a
// built-in's own handler); a call refused before dispatch records
// runtime.NotMeasured() instead, so it shows no duration at all rather than
// "<1ms".
func measuredSince(start time.Time) runtime.ActivityDuration {
	return runtime.MeasuredDuration(time.Since(start))
}

// dispatchedDuration is the activity duration of an upstream call after its
// dispatch returned. dispatchCtx is the context handed to the upstream call
// (callerr.BeginDispatch puts the transport call recorder on it). A call that
// failed with no request handed to the transport (cancelled in the admission
// queue, a moved connection generation, a disconnected client) never ran, so
// its activity row has no duration (runtime.NotMeasuredAfter: the audit line
// keeps the elapsed time). A failure after a session recovery already
// sent one request keeps its time, and so does every call that returned
// without an error. With no recorder on the context the call stays measured,
// as before.
func dispatchedDuration(dispatchCtx context.Context, d time.Duration, callErr error) runtime.ActivityDuration {
	if callErr != nil {
		if rec := transport.CallRecorderFrom(dispatchCtx); rec != nil && rec.Snapshot().Dispatches == 0 {
			return runtime.NotMeasuredAfter(d)
		}
	}
	return runtime.MeasuredDuration(d)
}

// variantDurationKey carries, to the tool_call row's emitter, the end-to-end
// time of the call_tool_* call that carried the dispatch.
type variantDurationKey struct{}

// withVariantDuration marks ctx with the end-to-end time of the call_tool_*
// call that carried a dispatch. The variant handler sets it only where it
// also writes the call_tool_* mirror row, with the same duration, so the
// tool_call row holds what the mirror adds and the session timeline can show
// the call once.
func withVariantDuration(ctx context.Context, d runtime.ActivityDuration) context.Context {
	return context.WithValue(ctx, variantDurationKey{}, d)
}

// variantDurationFrom is the duration withVariantDuration set; not measured
// when none was.
func variantDurationFrom(ctx context.Context) runtime.ActivityDuration {
	if d, ok := ctx.Value(variantDurationKey{}).(runtime.ActivityDuration); ok {
		return d
	}
	return runtime.NotMeasured()
}
