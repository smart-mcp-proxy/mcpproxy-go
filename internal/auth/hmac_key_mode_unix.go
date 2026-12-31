//go:build !windows

package auth

import (
	"os"
	"syscall"
)

// tightenHMACKeyMode puts an existing key file back to 0600 when something
// outside the core loosened it (a macOS PKG update once swept the data dir to
// 0755, #2499). Nothing else rewrites the key, so this is its only repair.
//
// The check and the chmod act on one open file, never on the path twice, and
// the open refuses a symlink and never blocks on a FIFO, so a file swapped in at the path cannot have its
// mode changed instead. Best effort: a key the process cannot chmod is still a
// usable key.
func tightenHMACKeyMode(keyPath string) {
	f, err := os.OpenFile(keyPath, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o077 == 0 {
		return
	}
	_ = f.Chmod(0o600)
}
