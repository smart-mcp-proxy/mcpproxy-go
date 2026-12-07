//go:build unix

package server

import (
	"errors"
	"syscall"
)

// isPlatformTemporaryAcceptError reports transient accept errors that
// Temporary() does not mark as such on this platform. syscall.Errno.Temporary
// covers EMFILE and ENFILE (internal/poll already retries ECONNABORTED) but not the memory shortages
// accept(2) also reports, nor ENOSPC, which Go's accept returns when the
// accepted socket cannot be registered with the poller (Linux:
// fs.epoll.max_user_watches reached).
func isPlatformTemporaryAcceptError(err error) bool {
	return errors.Is(err, syscall.ENOBUFS) || errors.Is(err, syscall.ENOMEM) || errors.Is(err, syscall.ENOSPC)
}
