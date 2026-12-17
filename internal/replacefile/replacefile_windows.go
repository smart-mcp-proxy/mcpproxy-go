//go:build windows

// Package replacefile moves a finished temp file over the file it replaces.
package replacefile

import (
	"errors"
	"os"
	"time"

	"golang.org/x/sys/windows"
)

// retryTimeout bounds the retries of Rename.
const retryTimeout = 2 * time.Second

// Rename is os.Rename, repeated while Windows refuses to replace a file that is
// open: a file watcher, a reload or a virus scanner reading the file at that
// moment would otherwise fail the save. A refusal that
// lasts (a read-only file or directory) is returned after the timeout.
//
// The wait ends with the refusal as soon as the target changes: the open
// handle was then an editor saving the file, and from was prepared from the
// contents before that edit.
func Rename(from, to string) error {
	before, _ := os.Stat(to) // nil on the first save
	deadline := time.Now().Add(retryTimeout)
	for delay := time.Millisecond; ; delay = min(2*delay, 100*time.Millisecond) {
		err := os.Rename(from, to)
		if err == nil || !blockedByReader(err) || time.Now().After(deadline) {
			return err
		}
		time.Sleep(delay)
		if now, _ := os.Stat(to); !sameUnchangedFile(before, now) {
			return err
		}
	}
}

// sameUnchangedFile compares two os.Stat results; nil means no such file.
func sameUnchangedFile(a, b os.FileInfo) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return os.SameFile(a, b) && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime())
}

func blockedByReader(err error) bool {
	return errors.Is(err, windows.ERROR_ACCESS_DENIED) || errors.Is(err, windows.ERROR_SHARING_VIOLATION)
}
