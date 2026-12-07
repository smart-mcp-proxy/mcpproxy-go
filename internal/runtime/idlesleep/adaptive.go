package idlesleep

import "time"

const (
	defaultMin = time.Minute
	defaultMax = 24 * time.Hour

	// deadbandPercent is the tolerance, in percent.
	deadbandPercent = 10
)

// evaluateAdaptive derives its timeout from the bounded gap history, forces
// the maximum inside warm windows, and applies both hysteresis gates.
func evaluateAdaptive(in Input) Decision {
	min, _ := adaptiveBounds(in.Min, in.Max)
	// The same helper feeds the supervisor's sleep log: the reported timeout
	// is the threshold this decision actually applies.
	timeout := EffectiveTimeout(in.Counters.Gaps, in.Min, in.Max, in.IdleTimeout, in.Now, in.WarmWindows)

	// N consecutive idle ticks plus a post-wake cooldown; either gate alone
	// vetoes sleep, including inside a warm window.
	if in.Counters.ConsecutiveIdle < 2 || in.Now.Before(in.LastWake.Add(min)) {
		return Decision{Act: ActNone}
	}
	if idleBeyond(in.Now, in.LastActivity, timeout) {
		return Decision{Act: ActSleep, Reason: ReasonAdaptive}
	}
	return Decision{Act: ActNone}
}

// EffectiveTimeout returns the exact timeout the adaptive policy applies for
// one decision: the conservative rolling maximum of the bounded gaps clamped
// to the resolved [min,max], the no-history fallback, or the resolved maximum
// inside a warm window. Exported so the supervisor's sleep event/log reports
// the threshold actually applied instead of the raw (often zero) config.
// min/max are the raw configured bounds; idleTimeout is the resolved fixed
// timeout used only as the no-history fallback. The helper is side-effect free
// and never changes a Decision: evaluateAdaptive uses the same value.
func EffectiveTimeout(gaps []time.Duration, min, max, idleTimeout time.Duration, now time.Time, windows []WarmWindow) time.Duration {
	resolvedMin, resolvedMax := adaptiveBounds(min, max)
	timeout, haveGaps := conservativeTimeout(gaps, resolvedMin, resolvedMax)
	if !haveGaps {
		timeout = noGapTimeout(idleTimeout, min, max, resolvedMin, resolvedMax)
	}
	if inWarmWindow(now, windows) {
		timeout = resolvedMax
	}
	return timeout
}

// noGapTimeout resolves the fallback when no gaps were captured. An explicit
// IdleTimeout still wins; otherwise the configured Min is used, or Max when
// only Max was configured. Resolved bounds keep the fallback inside [min,max].
func noGapTimeout(idleTimeout, rawMin, rawMax, min, max time.Duration) time.Duration {
	if idleTimeout > 0 {
		return idleTimeout
	}
	if rawMin > 0 {
		return min
	}
	if rawMax > 0 {
		return max
	}
	return min
}

func adaptiveBounds(min, max time.Duration) (time.Duration, time.Duration) {
	if min <= 0 {
		min = defaultMin
	}
	if max <= 0 {
		max = defaultMax
	}
	if min > max {
		min, max = max, min
	}
	return min, max
}

// conservativeTimeout returns the largest positive gap, clamped to [min,max].
// The boolean reports whether any usable gap existed.
func conservativeTimeout(gaps []time.Duration, min, max time.Duration) (time.Duration, bool) {
	var candidate time.Duration
	for _, gap := range gaps {
		if gap > candidate {
			candidate = gap
		}
	}
	if candidate <= 0 {
		return 0, false
	}
	if candidate < min {
		candidate = min
	} else if candidate > max {
		candidate = max
	}
	return deadband(candidate, min, max), true
}

// deadband implements the stateless 10% rule. No previous timeout is stored:
// the candidate is compared with the configured Min/Max bounds, which are the
// stable "previous" values available from Input. A candidate within 10% of a
// bound snaps to that bound; everything else is kept unchanged. The result is
// deterministic and independent of evaluation order and uptime.
func deadband(candidate, min, max time.Duration) time.Duration {
	if delta := candidate - min; delta > 0 && delta < min/deadbandPercent {
		return min
	}
	if delta := max - candidate; delta > 0 && delta < max/deadbandPercent {
		return max
	}
	return candidate
}

// inWarmWindow reports whether now falls in any configured window. Clock
// strings are HH:MM, interpreted in the entry's IANA timezone. Invalid
// entries (missing zone, unknown zone, bad clock, End <= Start) are ignored;
// configuration validation rejects them too. A valid window is same-day and
// inclusive of both endpoints; overnight windows are not supported.
func inWarmWindow(now time.Time, windows []WarmWindow) bool {
	for _, w := range windows {
		if w.Timezone == "" {
			continue
		}
		loc, err := time.LoadLocation(w.Timezone)
		if err != nil {
			continue
		}
		start, okStart := parseClock(w.Start)
		end, okEnd := parseClock(w.End)
		if !okStart || !okEnd || !end.After(start) {
			continue
		}

		local := now.In(loc)
		startAt := time.Date(local.Year(), local.Month(), local.Day(), start.Hour(), start.Minute(), 0, 0, loc)
		endAt := time.Date(local.Year(), local.Month(), local.Day(), end.Hour(), end.Minute(), 0, 0, loc)
		if !local.Before(startAt) && !local.After(endAt) {
			return true
		}
	}
	return false
}

func parseClock(value string) (time.Time, bool) {
	t, err := time.Parse("15:04", value)
	if err != nil {
		return time.Time{}, false
	}
	return t, true
}
