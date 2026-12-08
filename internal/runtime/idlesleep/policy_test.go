package idlesleep

import (
	"reflect"
	"testing"
	"time"
)

// fakeNow is the explicit clock for every test; no test calls time.Now.
var fakeNow = time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)

func ago(d time.Duration) time.Time { return fakeNow.Add(-d) }

func validInput() Input {
	return Input{
		Now:            fakeNow,
		LastActivity:   ago(20 * time.Minute),
		LastWake:       ago(20 * time.Minute),
		ConnectedAt:    ago(time.Hour),
		Enabled:        true,
		ReconnectOnUse: true,
		Connected:      true,
		HasTools:       true,
		IdleTimeout:    15 * time.Minute,
		Mode:           ModeFixed,
	}
}

func adaptiveInput() Input {
	in := validInput()
	in.Mode = ModeAdaptive
	in.Min = time.Minute
	in.Max = 10 * time.Minute
	in.LastActivity = ago(2 * time.Minute)
	in.LastWake = ago(2 * time.Minute)
	in.Counters.ConsecutiveIdle = 2
	return in
}

// check also proves purity: Evaluate must not touch the counters or Gaps.
func check(t *testing.T, in Input, want Decision) {
	t.Helper()
	before := in.Counters
	beforeGaps := append([]time.Duration(nil), in.Counters.Gaps...)
	got := Evaluate(in)
	if got != want {
		t.Fatalf("Evaluate() = %+v, want %+v", got, want)
	}
	if !reflect.DeepEqual(in.Counters, before) || !reflect.DeepEqual(in.Counters.Gaps, beforeGaps) {
		t.Fatalf("Evaluate mutated counters: got %+v, want %+v", in.Counters, before)
	}
}

func TestEvaluate_HardGuards(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*Input)
	}{
		{"disabled", func(in *Input) { in.Enabled = false }},
		{"quarantined", func(in *Input) { in.Quarantined = true }},
		{"user_logged_out", func(in *Input) { in.UserLoggedOut = true }},
		{"reconnect_on_use_off", func(in *Input) { in.ReconnectOnUse = false }},
		{"not_connected", func(in *Input) { in.Connected = false }},
		{"no_tools", func(in *Input) { in.HasTools = false }},
		{"in_flight", func(in *Input) { in.InFlight = 1 }},
		{"both_timers_off", func(in *Input) { in.IdleTimeout, in.MaxLifetime = 0, 0 }},
		{"negative_timeout", func(in *Input) { in.IdleTimeout = -time.Second }},
		{"negative_both", func(in *Input) { in.IdleTimeout, in.MaxLifetime = -1, -1 }},
		{"explicit_zero_adaptive_no_counters_touched", func(in *Input) {
			in.Mode = ModeAdaptive
			in.IdleTimeout, in.MaxLifetime = 0, 0
			in.Counters = Counters{Gaps: []time.Duration{time.Hour}, ConsecutiveIdle: 3, LastWake: ago(time.Hour)}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := validInput()
			tc.mutate(&in)
			check(t, in, Decision{Act: ActNone})
		})
	}
}

func TestEvaluate_MaxLifetimePrecedence(t *testing.T) {
	cases := []struct {
		name string
		in   Input
		want Decision
	}{
		{
			name: "age_and_idle_true_age_wins",
			in: func() Input {
				in := validInput()
				in.MaxLifetime = time.Hour
				in.LastActivity = ago(30 * time.Minute)
				return in
			}(),
			want: Decision{Act: ActSleep, Reason: ReasonMaxLifetime},
		},
		{
			name: "exact_age_boundary",
			in: func() Input {
				in := validInput()
				in.MaxLifetime = time.Hour
				return in
			}(),
			want: Decision{Act: ActSleep, Reason: ReasonMaxLifetime},
		},
		{
			name: "before_age_boundary_falls_back_to_idle",
			in: func() Input {
				in := validInput()
				in.MaxLifetime = time.Hour
				in.ConnectedAt = ago(59 * time.Minute)
				return in
			}(),
			want: Decision{Act: ActSleep, Reason: ReasonIdle},
		},
		{
			name: "age_disabled",
			in: func() Input {
				in := validInput()
				in.MaxLifetime = 0
				return in
			}(),
			want: Decision{Act: ActSleep, Reason: ReasonIdle},
		},
		{
			name: "age_beats_adaptive",
			in: func() Input {
				in := adaptiveInput()
				in.MaxLifetime = time.Hour
				in.Counters.Gaps = []time.Duration{2 * time.Minute}
				return in
			}(),
			want: Decision{Act: ActSleep, Reason: ReasonMaxLifetime},
		},
		{
			// The guard runs before every sleep rule: even an overdue
			// max_lifetime never kills an in-flight tool call.
			name: "age_waits_for_in_flight",
			in: func() Input {
				in := validInput()
				in.MaxLifetime = time.Hour
				in.InFlight = 1
				return in
			}(),
			want: Decision{Act: ActNone},
		},
		{
			name: "age_waits_for_in_flight_adaptive",
			in: func() Input {
				in := adaptiveInput()
				in.MaxLifetime = time.Hour
				in.InFlight = 2
				in.Counters.Gaps = []time.Duration{2 * time.Minute}
				return in
			}(),
			want: Decision{Act: ActNone},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) { check(t, tc.in, tc.want) })
	}
}

func TestEvaluate_FixedBoundary(t *testing.T) {
	cases := []struct {
		name string
		idle time.Duration
		mode string
		want Decision
	}{
		{"just_below", 15*time.Minute - time.Second, ModeFixed, Decision{Act: ActNone}},
		{"exact_boundary", 15 * time.Minute, ModeFixed, Decision{Act: ActSleep, Reason: ReasonIdle}},
		{"past_boundary", 20 * time.Minute, ModeFixed, Decision{Act: ActSleep, Reason: ReasonIdle}},
		{"default_mode_is_fixed", 15 * time.Minute, "", Decision{Act: ActSleep, Reason: ReasonIdle}},
		{"gaps_ignored_in_fixed_mode", 15 * time.Minute, ModeFixed, Decision{Act: ActSleep, Reason: ReasonIdle}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := validInput()
			in.Mode = tc.mode
			in.LastActivity = ago(tc.idle)
			in.Counters = Counters{Gaps: []time.Duration{10 * time.Second}, ConsecutiveIdle: 2}
			check(t, in, tc.want)
		})
	}
}

func TestEvaluate_AdaptiveClamp(t *testing.T) {
	cases := []struct {
		name string
		gaps []time.Duration
		min  time.Duration
		max  time.Duration
		idle time.Duration
		want Decision
	}{
		{"clamp_to_max_exact", []time.Duration{30 * time.Minute}, time.Minute, 10 * time.Minute, 10 * time.Minute, Decision{Act: ActSleep, Reason: ReasonAdaptive}},
		{"clamp_to_max_below", []time.Duration{30 * time.Minute}, time.Minute, 10 * time.Minute, 10*time.Minute - time.Second, Decision{Act: ActNone}},
		{"clamp_to_min_exact", []time.Duration{time.Second}, 2 * time.Minute, time.Hour, 2 * time.Minute, Decision{Act: ActSleep, Reason: ReasonAdaptive}},
		{"clamp_to_min_below", []time.Duration{time.Second}, 2 * time.Minute, time.Hour, 2*time.Minute - time.Second, Decision{Act: ActNone}},
		{"swapped_bounds", []time.Duration{time.Second}, 20 * time.Minute, 2 * time.Minute, 2 * time.Minute, Decision{Act: ActSleep, Reason: ReasonAdaptive}},
		{"default_bounds", []time.Duration{30 * time.Hour}, 0, 0, 24 * time.Hour, Decision{Act: ActSleep, Reason: ReasonAdaptive}},
		{"default_bounds_below", []time.Duration{30 * time.Hour}, 0, 0, 24*time.Hour - time.Minute, Decision{Act: ActNone}},
		{"non_positive_gaps_ignored", []time.Duration{-5 * time.Minute, 0, 2 * time.Minute}, time.Minute, 10 * time.Minute, 2 * time.Minute, Decision{Act: ActSleep, Reason: ReasonAdaptive}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := adaptiveInput()
			in.Min, in.Max = tc.min, tc.max
			in.Counters.Gaps = tc.gaps
			in.LastActivity = ago(tc.idle)
			// Keep the cooldown satisfied for the widest default min.
			in.LastWake = ago(24 * time.Hour)
			check(t, in, tc.want)
		})
	}
}

func TestEvaluate_AdaptiveDeadband(t *testing.T) {
	cases := []struct {
		name string
		gaps []time.Duration
		min  time.Duration
		max  time.Duration
		idle time.Duration
		want Decision
	}{
		// 10m30s is within 10% of Min=10m (1m), so it snaps to 10m.
		{"snap_to_min", []time.Duration{10*time.Minute + 30*time.Second}, 10 * time.Minute, 24 * time.Hour, 10*time.Minute + 10*time.Second, Decision{Act: ActSleep, Reason: ReasonAdaptive}},
		// 11m is exactly 10% above Min, so the strict '<' keeps 11m.
		{"outside_min_deadband", []time.Duration{11 * time.Minute}, 10 * time.Minute, 24 * time.Hour, 10*time.Minute + 30*time.Second, Decision{Act: ActNone}},
		{"outside_min_deadband_at_candidate", []time.Duration{11 * time.Minute}, 10 * time.Minute, 24 * time.Hour, 11 * time.Minute, Decision{Act: ActSleep, Reason: ReasonAdaptive}},
		// 9m30s is within 10% of Max=10m (1m), so it snaps to 10m.
		{"snap_to_max", []time.Duration{9*time.Minute + 30*time.Second}, time.Minute, 10 * time.Minute, 9*time.Minute + 45*time.Second, Decision{Act: ActNone}},
		{"snap_to_max_at_boundary", []time.Duration{9*time.Minute + 30*time.Second}, time.Minute, 10 * time.Minute, 10 * time.Minute, Decision{Act: ActSleep, Reason: ReasonAdaptive}},
		{"candidate_is_maximum_of_gaps", []time.Duration{time.Minute, 7 * time.Minute, 3 * time.Minute}, time.Minute, 24 * time.Hour, 7 * time.Minute, Decision{Act: ActSleep, Reason: ReasonAdaptive}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := adaptiveInput()
			in.Min, in.Max = tc.min, tc.max
			in.Counters.Gaps = tc.gaps
			in.LastActivity = ago(tc.idle)
			in.LastWake = ago(24 * time.Hour)
			check(t, in, tc.want)
		})
	}
}

func TestEvaluate_WarmWindowForcesMax(t *testing.T) {
	cases := []struct {
		name    string
		now     time.Time
		windows []WarmWindow
		idle    time.Duration
		want    Decision
	}{
		{
			name:    "covering_window_below_max",
			now:     fakeNow,
			windows: []WarmWindow{{Start: "00:00", End: "23:59", Timezone: "UTC"}},
			idle:    5 * time.Minute,
			want:    Decision{Act: ActNone},
		},
		{
			name:    "covering_window_at_max",
			now:     fakeNow,
			windows: []WarmWindow{{Start: "00:00", End: "23:59", Timezone: "UTC"}},
			idle:    10 * time.Minute,
			want:    Decision{Act: ActSleep, Reason: ReasonAdaptive},
		},
		{
			name:    "inclusive_window_start",
			now:     time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC),
			windows: []WarmWindow{{Start: "12:00", End: "13:00", Timezone: "UTC"}},
			idle:    5 * time.Minute,
			want:    Decision{Act: ActNone},
		},
		{
			name:    "inclusive_window_end",
			now:     time.Date(2026, 11, 29, 13, 0, 0, 0, time.UTC),
			windows: []WarmWindow{{Start: "12:00", End: "13:00", Timezone: "UTC"}},
			idle:    5 * time.Minute,
			want:    Decision{Act: ActNone},
		},
		{
			name:    "outside_window",
			now:     fakeNow,
			windows: []WarmWindow{{Start: "13:00", End: "14:00", Timezone: "UTC"}},
			idle:    5 * time.Minute,
			want:    Decision{Act: ActSleep, Reason: ReasonAdaptive},
		},
		{
			name:    "other_timezone",
			now:     fakeNow, // 13:00 CET on 2026-11-29
			windows: []WarmWindow{{Start: "12:00", End: "14:00", Timezone: "Europe/Berlin"}},
			idle:    5 * time.Minute,
			want:    Decision{Act: ActNone},
		},
		{
			name:    "invalid_timezone_ignored",
			now:     fakeNow,
			windows: []WarmWindow{{Start: "00:00", End: "23:59", Timezone: "Not/AZone"}},
			idle:    5 * time.Minute,
			want:    Decision{Act: ActSleep, Reason: ReasonAdaptive},
		},
		{
			name:    "invalid_clock_ignored",
			now:     fakeNow,
			windows: []WarmWindow{{Start: "25:99", End: "23:59", Timezone: "UTC"}},
			idle:    5 * time.Minute,
			want:    Decision{Act: ActSleep, Reason: ReasonAdaptive},
		},
		{
			name:    "empty_timezone_ignored",
			now:     fakeNow,
			windows: []WarmWindow{{Start: "00:00", End: "23:59", Timezone: ""}},
			idle:    5 * time.Minute,
			want:    Decision{Act: ActSleep, Reason: ReasonAdaptive},
		},
		{
			// End <= Start is invalid per config validation, so the window is ignored.
			name:    "overnight_window_before_midnight_ignored",
			now:     time.Date(2026, 11, 29, 23, 30, 0, 0, time.UTC),
			windows: []WarmWindow{{Start: "23:00", End: "01:00", Timezone: "UTC"}},
			idle:    5 * time.Minute,
			want:    Decision{Act: ActSleep, Reason: ReasonAdaptive},
		},
		{
			name:    "overnight_window_after_midnight_ignored",
			now:     time.Date(2026, 11, 29, 0, 30, 0, 0, time.UTC),
			windows: []WarmWindow{{Start: "23:00", End: "01:00", Timezone: "UTC"}},
			idle:    5 * time.Minute,
			want:    Decision{Act: ActSleep, Reason: ReasonAdaptive},
		},
		{
			name:    "equal_clocks_ignored",
			now:     fakeNow,
			windows: []WarmWindow{{Start: "12:00", End: "12:00", Timezone: "UTC"}},
			idle:    5 * time.Minute,
			want:    Decision{Act: ActSleep, Reason: ReasonAdaptive},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "other_timezone" {
				if _, err := time.LoadLocation("Europe/Berlin"); err != nil {
					t.Skipf("zoneinfo unavailable: %v", err)
				}
			}
			in := adaptiveInput()
			in.Now = tc.now
			in.Counters.Gaps = []time.Duration{2 * time.Minute}
			in.LastActivity = tc.now.Add(-tc.idle)
			in.LastWake = tc.now.Add(-time.Hour)
			in.WarmWindows = tc.windows
			check(t, in, tc.want)
		})
	}
}

func TestEvaluate_AdaptiveHysteresis(t *testing.T) {
	cases := []struct {
		name            string
		consecutiveIdle int
		lastWake        time.Time
		want            Decision
	}{
		{"one_idle_tick", 1, ago(time.Hour), Decision{Act: ActNone}},
		{"zero_idle_ticks", 0, ago(time.Hour), Decision{Act: ActNone}},
		{"cooldown_not_elapsed", 2, ago(30 * time.Second), Decision{Act: ActNone}},
		{"cooldown_exact", 2, ago(time.Minute), Decision{Act: ActSleep, Reason: ReasonAdaptive}},
		{"cooldown_elapsed", 3, ago(2 * time.Minute), Decision{Act: ActSleep, Reason: ReasonAdaptive}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := adaptiveInput()
			in.Counters.Gaps = []time.Duration{2 * time.Minute}
			in.LastActivity = ago(2 * time.Minute)
			in.Counters.ConsecutiveIdle = tc.consecutiveIdle
			in.LastWake = tc.lastWake
			check(t, in, tc.want)
		})
	}
}

func TestEvaluate_AdaptiveNoGapFallback(t *testing.T) {
	cases := []struct {
		name string
		idle time.Duration
		want Decision
	}{
		{"below_resolved_fixed_timeout", 5*time.Minute - time.Second, Decision{Act: ActNone}},
		{"at_resolved_fixed_timeout", 5 * time.Minute, Decision{Act: ActSleep, Reason: ReasonAdaptive}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := adaptiveInput()
			in.IdleTimeout = 5 * time.Minute
			in.LastActivity = ago(tc.idle)
			check(t, in, tc.want)
		})
	}

	// Even with no gaps, a warm window still forces Max.
	in := adaptiveInput()
	in.IdleTimeout = 5 * time.Minute
	in.Counters.Gaps = nil
	in.LastActivity = ago(5 * time.Minute)
	in.WarmWindows = []WarmWindow{{Start: "00:00", End: "23:59", Timezone: "UTC"}}
	check(t, in, Decision{Act: ActNone})
}

// TestEvaluate_AdaptiveArmedByBounds covers the config shape with no idle
// timeout and no max lifetime: adaptive bounds alone must arm the timer.
func TestEvaluate_AdaptiveArmedByBounds(t *testing.T) {
	cases := []struct {
		name            string
		min, max        time.Duration
		idle            time.Duration
		consecutiveIdle int
		lastWake        time.Duration
		want            Decision
	}{
		{"min_only_below", 3 * time.Minute, 0, 3*time.Minute - time.Second, 2, time.Hour, Decision{Act: ActNone}},
		{"min_only_at", 3 * time.Minute, 0, 3 * time.Minute, 2, time.Hour, Decision{Act: ActSleep, Reason: ReasonAdaptive}},
		{"max_only_below", 0, 4 * time.Minute, 4*time.Minute - time.Second, 2, time.Hour, Decision{Act: ActNone}},
		{"max_only_at", 0, 4 * time.Minute, 4 * time.Minute, 2, time.Hour, Decision{Act: ActSleep, Reason: ReasonAdaptive}},
		{"both_bounds_below", 2 * time.Minute, 8 * time.Minute, 2*time.Minute - time.Second, 2, time.Hour, Decision{Act: ActNone}},
		{"both_bounds_at", 2 * time.Minute, 8 * time.Minute, 2 * time.Minute, 2, time.Hour, Decision{Act: ActSleep, Reason: ReasonAdaptive}},
		{"one_idle_tick_vetoes", 2 * time.Minute, 8 * time.Minute, 8 * time.Minute, 1, time.Hour, Decision{Act: ActNone}},
		{"cooldown_vetoes", 2 * time.Minute, 8 * time.Minute, 8 * time.Minute, 2, 30 * time.Second, Decision{Act: ActNone}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := adaptiveInput()
			in.IdleTimeout, in.MaxLifetime = 0, 0
			in.Min, in.Max = tc.min, tc.max
			in.Counters.Gaps = nil
			in.Counters.ConsecutiveIdle = tc.consecutiveIdle
			in.LastActivity = ago(tc.idle)
			in.LastWake = ago(tc.lastWake)
			check(t, in, tc.want)
		})
	}

	// Bounds also arm the timer when gap history exists; gaps still drive the timeout.
	in := adaptiveInput()
	in.IdleTimeout, in.MaxLifetime = 0, 0
	in.Min, in.Max = time.Minute, 10*time.Minute
	in.Counters.Gaps = []time.Duration{5 * time.Minute}
	in.LastActivity = ago(5 * time.Minute)
	in.LastWake = ago(time.Hour)
	check(t, in, Decision{Act: ActSleep, Reason: ReasonAdaptive})
}

func TestEvaluate_FixedBoundsDoNotArm(t *testing.T) {
	in := validInput()
	in.IdleTimeout, in.MaxLifetime = 0, 0
	in.Min, in.Max = time.Minute, time.Hour
	check(t, in, Decision{Act: ActNone})
}

func TestCounters_ObserveActivityBounded(t *testing.T) {
	c := Counters{ConsecutiveIdle: 5}
	cursor := fakeNow
	var last time.Time
	for i := 1; i <= 20; i++ {
		// Varying steps: call i records a gap of i minutes.
		cursor = cursor.Add(time.Duration(i) * time.Minute)
		last = cursor
		c.ObserveActivity(cursor)
	}

	wantGaps := make([]time.Duration, 0, maxGaps)
	for i := 13; i <= 20; i++ {
		wantGaps = append(wantGaps, time.Duration(i)*time.Minute)
	}
	if !reflect.DeepEqual(c.Gaps, wantGaps) {
		t.Fatalf("Gaps = %v, want last %d gaps %v", c.Gaps, maxGaps, wantGaps)
	}
	if len(c.Gaps) > maxGaps || cap(c.Gaps) > maxGaps {
		t.Fatalf("Gaps grew beyond bound: len=%d cap=%d", len(c.Gaps), cap(c.Gaps))
	}
	if c.ConsecutiveIdle != 0 {
		t.Fatalf("ConsecutiveIdle = %d, want 0", c.ConsecutiveIdle)
	}
	if !c.LastWake.Equal(last) {
		t.Fatalf("LastWake = %v, want %v", c.LastWake, last)
	}

	before := append([]time.Duration(nil), c.Gaps...)
	c.ObserveActivity(last)                   // repeated stamp
	c.ObserveActivity(last.Add(-time.Minute)) // clock skew
	if !reflect.DeepEqual(c.Gaps, before) {
		t.Fatalf("non-positive gap was recorded: %v", c.Gaps)
	}

	var nilCounters *Counters
	nilCounters.ObserveActivity(fakeNow) // must not panic
}
