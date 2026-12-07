package idlesleep

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

var effectiveTimeoutNow = time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)

func TestEffectiveTimeout_Table(t *testing.T) {
	allDay := []WarmWindow{{Start: "00:00", End: "23:59", Timezone: "UTC"}}

	tests := []struct {
		name        string
		gaps        []time.Duration
		min, max    time.Duration
		idleTimeout time.Duration
		windows     []WarmWindow
		want        time.Duration
	}{
		{
			name: "largest_gap_clamped_within_bounds",
			gaps: []time.Duration{45 * time.Second, 90 * time.Second},
			min:  time.Minute, max: 2 * time.Minute,
			want: 90 * time.Second,
		},
		{
			name: "candidate_is_maximum_of_gaps",
			gaps: []time.Duration{time.Minute, 7 * time.Minute, 3 * time.Minute},
			min:  time.Minute, max: 24 * time.Hour,
			want: 7 * time.Minute,
		},
		{
			name: "clamp_to_min",
			gaps: []time.Duration{time.Second},
			min:  2 * time.Minute, max: time.Hour,
			want: 2 * time.Minute,
		},
		{
			name: "clamp_to_max",
			gaps: []time.Duration{30 * time.Minute},
			min:  time.Minute, max: 10 * time.Minute,
			want: 10 * time.Minute,
		},
		{
			name: "no_gaps_falls_back_to_min",
			min:  time.Minute, max: 2 * time.Minute,
			want: time.Minute,
		},
		{
			name: "no_gaps_explicit_idle_timeout_wins",
			min:  time.Minute, max: 2 * time.Minute,
			idleTimeout: 5 * time.Minute,
			want:        5 * time.Minute,
		},
		{
			name: "no_gaps_max_only",
			max:  2 * time.Minute,
			want: 2 * time.Minute,
		},
		{
			name: "non_positive_gaps_are_no_history",
			gaps: []time.Duration{-5 * time.Minute, 0},
			min:  time.Minute, max: 2 * time.Minute,
			want: time.Minute,
		},
		{
			name: "snap_to_min_deadband",
			gaps: []time.Duration{10*time.Minute + 30*time.Second},
			min:  10 * time.Minute, max: 24 * time.Hour,
			want: 10 * time.Minute,
		},
		{
			name: "snap_to_max_deadband",
			gaps: []time.Duration{9*time.Minute + 30*time.Second},
			min:  time.Minute, max: 10 * time.Minute,
			want: 10 * time.Minute,
		},
		{
			name: "warm_window_forces_max",
			gaps: []time.Duration{90 * time.Second},
			min:  time.Minute, max: 2 * time.Minute,
			windows: allDay,
			want:    2 * time.Minute,
		},
		{
			name: "warm_window_forces_max_without_gaps",
			min:  time.Minute, max: 2 * time.Minute,
			windows: allDay,
			want:    2 * time.Minute,
		},
		{
			name: "swapped_bounds",
			gaps: []time.Duration{30 * time.Second},
			min:  2 * time.Minute, max: time.Minute,
			want: time.Minute,
		},
		{
			name: "default_bounds",
			gaps: []time.Duration{30 * time.Second},
			want: time.Minute,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := EffectiveTimeout(tc.gaps, tc.min, tc.max, tc.idleTimeout, effectiveTimeoutNow, tc.windows)
			require.Equal(t, tc.want, got)
		})
	}
}

// EffectiveTimeout is the threshold evaluateAdaptive actually applies: the
// inclusive sleep boundary must move exactly with the helper's result on all
// three derivation paths (gaps, no-history fallback, warm window).
func TestEffectiveTimeout_MatchesAppliedDecisionThreshold(t *testing.T) {
	tests := []struct {
		name    string
		gaps    []time.Duration
		windows []WarmWindow
		want    time.Duration
	}{
		{
			name: "gaps", gaps: []time.Duration{90 * time.Second},
			want: 90 * time.Second,
		},
		{
			name: "no_history", want: time.Minute,
		},
		{
			name: "warm_window", gaps: []time.Duration{90 * time.Second},
			windows: []WarmWindow{{Start: "00:00", End: "23:59", Timezone: "UTC"}},
			want:    2 * time.Minute,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			min, max := time.Minute, 2*time.Minute
			timeout := EffectiveTimeout(tc.gaps, min, max, 0, effectiveTimeoutNow, tc.windows)
			require.Equal(t, tc.want, timeout)

			base := Input{
				Now:     effectiveTimeoutNow,
				Enabled: true, ReconnectOnUse: true, Connected: true, HasTools: true,
				Mode: ModeAdaptive, Min: min, Max: max,
				WarmWindows: tc.windows,
				Counters: Counters{
					Gaps: tc.gaps, ConsecutiveIdle: 2,
					LastWake: effectiveTimeoutNow.Add(-time.Hour),
				},
			}

			beyond := base
			beyond.LastActivity = effectiveTimeoutNow.Add(-(timeout + time.Second))
			require.Equal(t, Decision{Act: ActSleep, Reason: ReasonAdaptive}, Evaluate(beyond),
				"one second past the derived timeout sleeps")

			within := base
			within.LastActivity = effectiveTimeoutNow.Add(-(timeout - time.Second))
			require.Equal(t, Decision{Act: ActNone}, Evaluate(within),
				"one second before the derived timeout does not sleep")
		})
	}
}
