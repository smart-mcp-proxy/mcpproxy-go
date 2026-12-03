package runtime

import "time"

// ActivityDuration is how long a call ran, or that it was never measured.
//
// A call that took under one millisecond has a whole-millisecond duration of
// 0, which is also what a call that never ran carries. ActivityDuration keeps
// the two apart: a measured call stores duration_us (microseconds, 0 allowed)
// next to the unchanged duration_ms; an unmeasured one stores neither.
type ActivityDuration struct {
	d        time.Duration
	measured bool
}

// MeasuredDuration is the run time of a call that was dispatched and timed.
// A negative reading (a clock step) counts as 0, still measured.
func MeasuredDuration(d time.Duration) ActivityDuration {
	if d < 0 {
		d = 0
	}
	return ActivityDuration{d: d, measured: true}
}

// NotMeasured is the duration of a row that has no run time: a call refused
// before dispatch, or a row that is not a call.
func NotMeasured() ActivityDuration { return ActivityDuration{} }

// NotMeasuredAfter is NotMeasured for an attempt that took elapsed before it
// was refused without sending anything upstream. The activity row shows no
// duration; the audit line keeps the elapsed time it always had.
func NotMeasuredAfter(elapsed time.Duration) ActivityDuration {
	if elapsed < 0 {
		elapsed = 0
	}
	return ActivityDuration{d: elapsed}
}

// Measured reports whether the call was timed.
func (a ActivityDuration) Measured() bool { return a.measured }

// Milliseconds is the whole-millisecond run time of the activity row; 0 when
// not measured.
func (a ActivityDuration) Milliseconds() int64 {
	if !a.measured {
		return 0
	}
	return a.d.Milliseconds()
}

// ElapsedMilliseconds is the attempt's wall time in whole milliseconds, also
// for a NotMeasuredAfter refusal. The audit line records this one.
func (a ActivityDuration) ElapsedMilliseconds() int64 { return a.d.Milliseconds() }

// putPayload writes the duration into an activity event payload:
// duration_ms always (as before), duration_us only when measured.
func (a ActivityDuration) putPayload(payload map[string]any) {
	payload["duration_ms"] = a.Milliseconds()
	if a.measured {
		payload[durationUsPayloadKey] = a.d.Microseconds()
	}
}

const durationUsPayloadKey = "duration_us"

// getDurationUsPayload reads duration_us back from an event payload: nil when
// the call was not measured, a pointer (to 0 for a sub-microsecond call)
// when it was.
func getDurationUsPayload(payload map[string]any) *int64 {
	v, ok := payload[durationUsPayloadKey]
	if !ok {
		return nil
	}
	var us int64
	switch n := v.(type) {
	case int64:
		us = n
	case int:
		us = int64(n)
	case float64:
		us = int64(n)
	default:
		return nil
	}
	return &us
}
