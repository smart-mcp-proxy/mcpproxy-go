//go:build windows

package server

import (
	"net"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestIsTemporaryAcceptError_WindowsExhaustion(t *testing.T) {
	for _, errno := range windowsTemporaryAcceptErrnos {
		// TCP: wrapped by net.TCPListener.Accept.
		err := &net.OpError{Op: "accept", Net: "tcp", Err: os.NewSyscallError("socket", errno)}
		require.True(t, isTemporaryAcceptError(err), "tcp %v must be retried", errno)
		// Named pipe: go-winio returns the bare errno.
		require.True(t, isTemporaryAcceptError(errno), "pipe %v must be retried", errno)
	}
}
