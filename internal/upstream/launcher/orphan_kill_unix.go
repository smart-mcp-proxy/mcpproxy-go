//go:build linux || darwin

package launcher

import (
	"syscall"
	"time"
)

// orphanKillTimeout bounds how long Reap keeps signalling a group that does
// not empty. It runs at startup, and a killed group is normally gone within
// milliseconds.
const orphanKillTimeout = 2 * time.Second

// signalOrphanGroup sends SIGKILL to a process group; a var so that a test
// can make the first signal miss a member.
var signalOrphanGroup = func(pgid int) error { return syscall.Kill(-pgid, syscall.SIGKILL) }

// killOrphanGroup kills the recorded process group and repeats the signal
// while a member still runs: one forked while the kernel walked the group for
// the previous signal is not reached by it (see repeatKillUntilReaped), and
// would keep holding its port. It reports whether the first signal was sent.
//
// A running member keeps the group ID from being reused. Should the group
// empty and the number go to another process between two rounds, that
// process has a different start time, and the loop stops.
func (r OrphanRecord) killOrphanGroup() bool {
	if signalOrphanGroup(r.PID) != nil {
		return false
	}
	empty := 0
	deadline := time.Now().Add(orphanKillTimeout)
	for delay := 5 * time.Millisecond; time.Now().Before(deadline); delay = min(2*delay, 100*time.Millisecond) {
		time.Sleep(delay)
		if start, ok := processStartTime(r.PID); ok && start != r.Start {
			break
		}
		others, err := groupHasOtherMember(r.PID, r.PID)
		if err != nil {
			break
		}
		if !others {
			// The listing is not atomic with a fork, so only a second empty
			// one in a row counts.
			if empty++; empty == 2 {
				break
			}
			continue
		}
		empty = 0
		_ = signalOrphanGroup(r.PID)
	}
	return true
}
