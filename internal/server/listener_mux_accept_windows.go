//go:build windows

package server

import (
	"errors"
	"syscall"
)

// Resource exhaustion codes. syscall.Errno.Temporary on Windows knows only its
// own invented EMFILE, so an accept that fails creating the socket for the
// next TCP connection (WSASocket / AcceptEx) or the next tray named-pipe
// instance (go-winio's NtCreateNamedPipeFile, whose listener stays usable
// after such an error) would otherwise look permanent.
const (
	wsaEMFILE              = syscall.Errno(10024) // WSAEMFILE: too many open sockets
	wsaENOBUFS             = syscall.Errno(10055) // WSAENOBUFS: no buffer space available
	errorNotEnoughMemory   = syscall.Errno(8)     // ERROR_NOT_ENOUGH_MEMORY
	errorOutOfMemory       = syscall.Errno(14)    // ERROR_OUTOFMEMORY
	errorNoSystemResources = syscall.Errno(1450)  // ERROR_NO_SYSTEM_RESOURCES
)

var windowsTemporaryAcceptErrnos = []syscall.Errno{
	wsaEMFILE, wsaENOBUFS, errorNotEnoughMemory, errorOutOfMemory, errorNoSystemResources,
}

// isPlatformTemporaryAcceptError reports transient accept errors that
// Temporary() does not mark as such on this platform.
func isPlatformTemporaryAcceptError(err error) bool {
	for _, errno := range windowsTemporaryAcceptErrnos {
		if errors.Is(err, errno) {
			return true
		}
	}
	return false
}
