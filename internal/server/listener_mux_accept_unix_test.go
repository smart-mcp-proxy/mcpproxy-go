//go:build unix

package server

import (
	"net"
	"os"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestIsTemporaryAcceptError_MemoryShortage(t *testing.T) {
	for _, errno := range []syscall.Errno{syscall.ENOBUFS, syscall.ENOMEM, syscall.ENOSPC, syscall.ENFILE} {
		err := &net.OpError{Op: "accept", Net: "tcp", Err: os.NewSyscallError("accept", errno)}
		require.True(t, isTemporaryAcceptError(err), "%v must be retried", errno)
		// Poller registration errors arrive unwrapped by os.SyscallError.
		require.True(t, isTemporaryAcceptError(&net.OpError{Op: "accept", Net: "tcp", Err: errno}), "bare %v must be retried", errno)
	}
}
