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
func renameReplacing(from, to string) error { return RenameReplacing(from, to) }

// RenameReplacing is renameReplacing for other packages that replace a file
// other programs read (the Connect wizard's client configs).
func RenameReplacing(from, to string) error {
	before, _ := os.Stat(to) // nil on the first save
	deadline := time.Now().Add(renameRetryTimeout)
	for delay := time.Millisecond; ; delay = min(2*delay, 100*time.Millisecond) {
		err := os.Rename(from, to)
		if err == nil || !renameBlockedByReader(err) || time.Now().After(deadline) {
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

// BlockedByReader reports whether err is a refusal caused by another program
// holding the file (the errors RenameReplacing and ReadFileWaiting wait out).
func BlockedByReader(err error) bool { return renameBlockedByReader(err) }

func renameBlockedByReader(err error) bool {
	return errors.Is(err, windows.ERROR_ACCESS_DENIED) || errors.Is(err, windows.ERROR_SHARING_VIOLATION)
}

// ReadFileWaiting is os.ReadFile, repeated for up to renameRetryTimeout while
// Windows refuses to open the file because another program (a virus scanner,
// the indexer, the client itself) holds it without sharing. A refusal that
// lasts is returned unchanged, so a file that is really unreadable is still
// reported with its own error.
func ReadFileWaiting(path string) ([]byte, error) {
	deadline := time.Now().Add(renameRetryTimeout)
	for delay := time.Millisecond; ; delay = min(2*delay, 100*time.Millisecond) {
		b, err := os.ReadFile(path)
		if err == nil || !renameBlockedByReader(err) || time.Now().After(deadline) {
			return b, err
		}
		time.Sleep(delay)
	}
}
