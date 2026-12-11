package idlesleep

import (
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
		Enabled:        true,
		ReconnectOnUse: true,
		Connected:      true,
		HasTools:       true,
		IdleTimeout:    15 * time.Minute,
	}
}

// check proves Evaluate is pure: the input is passed by value and the result
// is exactly the expected decision.
func check(t *testing.T, in Input, want Decision) {
	t.Helper()
	if got := Evaluate(in); got != want {
		t.Fatalf("Evaluate() = %+v, want %+v", got, want)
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
		{"zero_timeout", func(in *Input) { in.IdleTimeout = 0 }},
		{"negative_timeout", func(in *Input) { in.IdleTimeout = -time.Second }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := validInput()
			tc.mutate(&in)
			check(t, in, Decision{Act: ActNone})
		})
	}
}

func TestEvaluate_FixedBoundary(t *testing.T) {
	cases := []struct {
		name string
		idle time.Duration
		want Decision
	}{
		{"just_below", 15*time.Minute - time.Second, Decision{Act: ActNone}},
		{"exact_boundary", 15 * time.Minute, Decision{Act: ActSleep, Reason: ReasonIdle}},
		{"past_boundary", 20 * time.Minute, Decision{Act: ActSleep, Reason: ReasonIdle}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := validInput()
			in.LastActivity = ago(tc.idle)
			check(t, in, tc.want)
		})
	}
}
