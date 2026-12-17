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
func renameReplacing(from, to string) error {
	deadline := time.Now().Add(renameRetryTimeout)
	for delay := time.Millisecond; ; delay = min(2*delay, 100*time.Millisecond) {
		err := os.Rename(from, to)
		if err == nil || !renameBlockedByReader(err) || time.Now().After(deadline) {
			return err
		}
		time.Sleep(delay)
	}
}

func renameBlockedByReader(err error) bool {
	return errors.Is(err, windows.ERROR_ACCESS_DENIED) || errors.Is(err, windows.ERROR_SHARING_VIOLATION)
}
