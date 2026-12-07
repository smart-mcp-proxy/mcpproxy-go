// Package idlesleep implements the idle-sleep decision policy (issue #2098).
// Evaluate is pure: it reads only its Input, uses the explicit Now
// stamp, keeps no global state, starts no goroutine, takes no lock and performs
// no application I/O. time.LoadLocation is the sole standard-library lookup
// used for warm windows; the caller owns every lifecycle side effect.
package idlesleep

import "time"

const (
	ActNone  = "none"
	ActSleep = "sleep"
)

const (
	ReasonIdle        = "idle"
	ReasonMaxLifetime = "max_lifetime"
	ReasonAdaptive    = "adaptive"
)

const (
	ModeFixed    = "fixed"
	ModeAdaptive = "adaptive"
)

// maxGaps is the hard memory bound on Counters.Gaps.
const maxGaps = 8

// Decision is the actuator-independent result of Evaluate. Reason is empty
// for ActNone and one of ReasonIdle, ReasonMaxLifetime or ReasonAdaptive for
// ActSleep.
type Decision struct {
	Act    string
	Reason string
}

// Counters holds the bounded, non-persisted adaptive-mode history. LastWake is
// the last observed activity/wake stamp: ObserveActivity advances it and uses
// it to compute the next gap. AgeStart is the caller's connection-age stamp;
// Evaluate does not read it (Input.ConnectedAt drives max_lifetime).
type Counters struct {
	Gaps            []time.Duration
	ConsecutiveIdle int
	LastWake        time.Time
	AgeStart        time.Time
}

// ObserveActivity records one activity edge: the gap since the previous
// activity stamp, then resets the consecutive-idle run. Gaps is a rolling
// window of at most maxGaps entries; older entries are dropped in place, so
// capacity never grows with uptime. Non-positive gaps (repeated stamps or
// clock skew) are not recorded.
func (c *Counters) ObserveActivity(now time.Time) {
	if c == nil {
		return
	}
	if !c.LastWake.IsZero() && now.After(c.LastWake) {
		c.Gaps = appendBoundedGap(c.Gaps, now.Sub(c.LastWake))
	}
	c.LastWake = now
	c.ConsecutiveIdle = 0
}

func appendBoundedGap(gaps []time.Duration, gap time.Duration) []time.Duration {
	if len(gaps) >= maxGaps {
		n := copy(gaps, gaps[len(gaps)-maxGaps+1:])
		gaps = gaps[:n]
	}
	return append(gaps, gap)
}

// WarmWindow is a local clock interval. Start/End are "HH:MM"; Timezone is an
// IANA name. Invalid entries are ignored by Evaluate.
type WarmWindow struct {
	Start, End, Timezone string
}

// Input is the complete, caller-supplied snapshot for one decision. Now and
// all other timestamps are explicit; Evaluate never calls time.Now.
// LastWake is the caller's wake stamp (the cooldown anchor); it is distinct
// from Counters.LastWake, which is the activity anchor used for gaps.
type Input struct {
	Now, LastActivity, LastWake, ConnectedAt time.Time

	Enabled, Quarantined, UserLoggedOut bool
	ReconnectOnUse, Connected, HasTools bool
	InFlight                            int

	IdleTimeout, MaxLifetime, Min, Max time.Duration
	Mode                               string
	WarmWindows                        []WarmWindow
	Counters                           Counters
}

// Evaluate computes one sleep decision. It never mutates in.Counters or its
// Gaps slice, even on adaptive paths.
func Evaluate(in Input) Decision {
	if !guardsPass(in) {
		return Decision{Act: ActNone}
	}

	// Age recycling wins deterministically over every idle rule.
	if in.MaxLifetime > 0 && !in.Now.Before(in.ConnectedAt.Add(in.MaxLifetime)) {
		return Decision{Act: ActSleep, Reason: ReasonMaxLifetime}
	}

	if in.Mode == ModeAdaptive {
		return evaluateAdaptive(in)
	}
	return evaluateFixed(in)
}

func guardsPass(in Input) bool {
	if !in.Enabled || in.Quarantined || in.UserLoggedOut || !in.ReconnectOnUse ||
		!in.Connected || !in.HasTools || in.InFlight > 0 {
		return false
	}
	if in.Mode == ModeAdaptive && (in.Min > 0 || in.Max > 0) {
		return true
	}
	return in.IdleTimeout > 0 || in.MaxLifetime > 0
}
