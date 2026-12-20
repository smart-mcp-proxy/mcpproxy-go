//go:build darwin

package runtime

import "golang.org/x/sys/unix"

// exchangeFiles atomically swaps the two directory entries (research R9:
// renamex_np RENAME_SWAP). ok is false when the filesystem does not support
// it; the caller then uses the never-overwrite fallback.
func exchangeFiles(a, b string) (ok bool, err error) {
	if err := unix.RenamexNp(a, b, unix.RENAME_SWAP); err != nil {
		if err == unix.ENOTSUP || err == unix.EINVAL || err == unix.ENOSYS {
			return false, nil
		}
		return false, err
	}
	return true, nil
}
