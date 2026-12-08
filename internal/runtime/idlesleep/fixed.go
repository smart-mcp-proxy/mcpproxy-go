package idlesleep

import "time"

// evaluateFixed applies the resolved fixed idle timeout. An explicit
// per-server timeout is delivered by the caller as Mode="fixed", so it never
// reaches the adaptive path.
func evaluateFixed(in Input) Decision {
	if idleBeyond(in.Now, in.LastActivity, in.IdleTimeout) {
		return Decision{Act: ActSleep, Reason: ReasonIdle}
	}
	return Decision{Act: ActNone}
}

// idleBeyond is the inclusive sleep boundary: Now == LastActivity+timeout is
// already idle. A non-positive timeout is disabled.
func idleBeyond(now, lastActivity time.Time, timeout time.Duration) bool {
	return timeout > 0 && !now.Before(lastActivity.Add(timeout))
}
