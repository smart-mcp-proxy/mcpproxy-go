//go:build windows

package config

import (
	"errors"
	"os"
	"time"

	"golang.org/x/sys/windows"
)

// renameRetryTimeout bounds the retries of renameReplacing.
const renameRetryTimeout = 2 * time.Second

// renameReplacing is os.Rename, repeated while Windows refuses to replace a
// file that is open: the config watcher, a reload or a virus scanner reading
// the config at that moment would otherwise fail the save. A refusal that
// lasts (a read-only file or directory) is returned after the timeout.
//
// The wait ends with the refusal as soon as the target changes: the open
// handle was then an editor saving the file, and from was prepared from the
// contents before that edit.
func renameReplacing(from, to string) error {
	before, statErr := os.Stat(to)
	deadline := time.Now().Add(renameRetryTimeout)
	for delay := time.Millisecond; ; delay = min(2*delay, 100*time.Millisecond) {
		err := os.Rename(from, to)
		if err == nil || !renameBlockedByReader(err) || statErr != nil || time.Now().After(deadline) {
			return err
		}
		time.Sleep(delay)
		if now, err2 := os.Stat(to); err2 != nil || !sameUnchangedFile(before, now) {
			return err
		}
	}
}

func sameUnchangedFile(a, b os.FileInfo) bool {
	return os.SameFile(a, b) && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime())
}

func renameBlockedByReader(err error) bool {
	return errors.Is(err, windows.ERROR_ACCESS_DENIED) || errors.Is(err, windows.ERROR_SHARING_VIOLATION)
}
