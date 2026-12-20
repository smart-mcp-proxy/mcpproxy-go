//go:build linux

package runtime

import "golang.org/x/sys/unix"

// exchangeFiles atomically swaps the two directory entries (research R9:
// renameat2 RENAME_EXCHANGE). ok is false when the kernel or filesystem
// does not support it; the caller then uses the never-overwrite fallback.
func exchangeFiles(a, b string) (ok bool, err error) {
	if err := unix.Renameat2(unix.AT_FDCWD, a, unix.AT_FDCWD, b, unix.RENAME_EXCHANGE); err != nil {
		if err == unix.ENOSYS || err == unix.EINVAL || err == unix.ENOTSUP || err == unix.EOPNOTSUPP {
			return false, nil
		}
		return false, err
	}
	return true, nil
}
