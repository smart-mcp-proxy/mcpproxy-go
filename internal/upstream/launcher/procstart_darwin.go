//go:build darwin

package launcher

import (
	"syscall"

	"golang.org/x/sys/unix"
)

// processStartTime returns pid's start time in microseconds since the epoch
// (kern.proc.pid), or false when it is gone or a zombie.
func processStartTime(pid int) (uint64, bool) {
	kp, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil || int(kp.Proc.P_pid) != pid || kp.Proc.P_stat == sZomb {
		return 0, false
	}
	t := kp.Proc.P_starttime
	return uint64(t.Sec)*1e6 + uint64(t.Usec), true
}

func killGroup(pgid int) error { return syscall.Kill(-pgid, syscall.SIGKILL) }

// bootID is empty: start times here are absolute, so a reboot cannot make an
// unrelated process match a record.
func bootID() string { return "" }
