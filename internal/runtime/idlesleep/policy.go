// Package idlesleep implements the idle-sleep decision policy (issue #2098).
// Evaluate is pure: it reads only its Input, uses the explicit Now stamp,
// keeps no global state, starts no goroutine, takes no lock and performs no
// application I/O. The caller owns every lifecycle side effect.
package idlesleep

import "time"

const (
	ActNone  = "none"
	ActSleep = "sleep"
)

const ReasonIdle = "idle"

// Decision is the actuator-independent result of Evaluate. Reason is empty
// for ActNone and ReasonIdle for ActSleep.
type Decision struct {
	Act    string
	Reason string
}

// Input is the complete, caller-supplied snapshot for one decision. Now and
// LastActivity are explicit; Evaluate never calls time.Now.
type Input struct {
	Now, LastActivity time.Time

	Enabled, Quarantined, UserLoggedOut bool
	ReconnectOnUse, Connected, HasTools bool
	InFlight                            int

	IdleTimeout time.Duration
}

// Evaluate computes one sleep decision.
func Evaluate(in Input) Decision {
	if !guardsPass(in) {
		return Decision{Act: ActNone}
	}
	return evaluateFixed(in)
}

func guardsPass(in Input) bool {
	if !in.Enabled || in.Quarantined || in.UserLoggedOut || !in.ReconnectOnUse ||
		!in.Connected || !in.HasTools || in.InFlight > 0 {
		return false
	}
	return in.IdleTimeout > 0
}
