//go:build !windows

package config

import (
	"os"
	"syscall"
)

// sameFileGroup reports whether f is owned by the same group as other.
func sameFileGroup(f *os.File, other os.FileInfo) bool {
	info, err := f.Stat()
	if err != nil {
		return false
	}
	a, okA := info.Sys().(*syscall.Stat_t)
	b, okB := other.Sys().(*syscall.Stat_t)
	return okA && okB && a.Gid == b.Gid
}

// ownedByProcessUser reports whether info (from Lstat) belongs to the
// effective user. A save follows a config symlink only then: a link someone
// else planted must not steer a save, say one under sudo, onto another file.
func ownedByProcessUser(info os.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Geteuid()
}
