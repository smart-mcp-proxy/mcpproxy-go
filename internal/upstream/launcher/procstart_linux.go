//go:build linux

package launcher

import (
	"os"
	"strconv"
	"strings"
	"syscall"
)

// processStartTime returns pid's start time in clock ticks after boot
// (/proc/<pid>/stat field 22), or false when it is gone or a zombie.
func processStartTime(pid int) (uint64, bool) {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return 0, false
	}
	// pid (comm) state ...: comm may contain spaces and parentheses, so the
	// fields start after the last ')'; field 3 (state) is f[0].
	s := string(b)
	i := strings.LastIndexByte(s, ')')
	if i < 0 {
		return 0, false
	}
	f := strings.Fields(s[i+1:])
	if len(f) < 20 || f[0] == "Z" || f[0] == "X" {
		return 0, false
	}
	start, err := strconv.ParseUint(f[19], 10, 64)
	return start, err == nil
}

func killGroup(pgid int) error { return syscall.Kill(-pgid, syscall.SIGKILL) }

// bootID identifies this boot: /proc start times count from it.
func bootID() string {
	b, _ := os.ReadFile("/proc/sys/kernel/random/boot_id")
	return strings.TrimSpace(string(b))
}
