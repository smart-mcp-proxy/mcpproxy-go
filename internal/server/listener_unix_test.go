//go:build (linux || darwin) && !windows

package server

import (
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"golang.org/x/sys/unix"
)

// newTestUnixListener creates a tray socket listener in a short /tmp directory
// (macOS caps socket paths at 104 bytes) whose peer check expects uid.
func newTestUnixListener(t *testing.T, uid uint32) (*Listener, *unixListener, string) {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "mcpx-uds-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socketPath := filepath.Join(dir, "s.sock")

	ln, err := createUnixListenerPlatform(socketPath, zap.NewNop())
	require.NoError(t, err)
	ul, ok := ln.Listener.(*unixListener)
	require.True(t, ok)
	ul.expectedUID.Store(uid)
	return ln, ul, socketPath
}

type acceptResult struct {
	conn net.Conn
	err  error
}

// acceptInBackground runs one accept call and returns its result channel. The
// cleanup closes the listener first, so a pending accept returns, and then
// closes any connection it returned, also on a failed test.
func acceptInBackground(t *testing.T, accept func() (net.Conn, error), closeListener func() error) <-chan acceptResult {
	t.Helper()
	ch := make(chan acceptResult, 1)
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		c, err := accept()
		ch <- acceptResult{c, err}
	}()
	t.Cleanup(func() {
		// Close in the background so a Close that blocks (the mux waits for its
		// accept loops) also fails here after five seconds instead of hanging.
		go func() { _ = closeListener() }()
		select {
		case <-finished:
		case <-time.After(5 * time.Second):
			t.Error("accept did not return after the listener closed")
			go func() { // close whatever it returns late
				if r := <-ch; r.conn != nil {
					_ = r.conn.Close()
				}
			}()
			return
		}
		select {
		case r := <-ch: // not consumed by the test
			if r.conn != nil {
				_ = r.conn.Close()
			}
		default:
		}
	})
	return ch
}

// requireClosedByServer asserts the server closed conn without sending anything.
func requireClosedByServer(t *testing.T, conn net.Conn) {
	t.Helper()
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
	n, err := conn.Read(make([]byte, 1))
	require.Equal(t, 0, n)
	require.ErrorIs(t, err, io.EOF, "the server should close a refused peer")
}

// Issue #2125: a peer with another UID used to make Accept return an error,
// which the multiplex listener treats as fatal, so `mcpproxy serve` exited.
// The refused peer must be closed and the listener must keep serving.
func TestUnixListener_ForeignPeerDoesNotStopMux(t *testing.T) {
	ownUID := uint32(os.Getuid())
	ln, ul, socketPath := newTestUnixListener(t, ownUID+1) // our own dial looks foreign

	mux := &multiplexListener{listeners: []*Listener{ln}, logger: zap.NewNop()}
	accepted := acceptInBackground(t, mux.Accept, mux.Close)

	foreign, err := net.Dial("unix", socketPath)
	require.NoError(t, err)
	defer foreign.Close()
	requireClosedByServer(t, foreign)

	select {
	case r := <-accepted:
		if r.conn != nil {
			_ = r.conn.Close()
		}
		t.Fatalf("mux.Accept returned after a refused peer: conn=%v err=%v", r.conn, r.err)
	case <-time.After(200 * time.Millisecond):
	}

	// The same listener still accepts a peer with the expected UID.
	ul.expectedUID.Store(ownUID)
	own, err := net.Dial("unix", socketPath)
	require.NoError(t, err)
	defer own.Close()

	select {
	case r := <-accepted:
		if r.conn != nil {
			defer r.conn.Close()
		}
		require.NoError(t, r.err)
		require.NotNil(t, r.conn)
	case <-time.After(5 * time.Second):
		t.Fatal("mux.Accept did not return the connection from the expected UID")
	}
}

// Closing the listener still ends Accept with the underlying listener's error.
func TestUnixListener_AcceptReturnsErrorAfterClose(t *testing.T) {
	ln, _, _ := newTestUnixListener(t, uint32(os.Getuid()))

	done := make(chan error, 1)
	go func() {
		c, err := ln.Accept()
		if c != nil {
			_ = c.Close()
		}
		done <- err
	}()
	time.Sleep(50 * time.Millisecond)
	require.NoError(t, ln.Close())

	select {
	case err := <-done:
		require.True(t, errors.Is(err, net.ErrClosed), "got %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("Accept did not return after Close")
	}
}

// Reading the peer's credentials must leave the accepted socket non-blocking,
// or read deadlines (http.Server's ReadHeaderTimeout, shutdown) stop working on
// it. UnixConn.File().Fd() used to switch the shared socket to blocking mode.
func TestUnixListener_AcceptedConnStaysNonBlocking(t *testing.T) {
	ln, _, socketPath := newTestUnixListener(t, uint32(os.Getuid()))
	accepted := acceptInBackground(t, ln.Accept, ln.Close)

	client, err := net.Dial("unix", socketPath)
	require.NoError(t, err)
	defer client.Close()

	var server net.Conn
	select {
	case r := <-accepted:
		if r.conn != nil {
			defer r.conn.Close()
		}
		require.NoError(t, r.err)
		server = r.conn
	case <-time.After(5 * time.Second):
		t.Fatal("Accept did not return the connection")
	}

	unixConn, ok := server.(*net.UnixConn)
	require.True(t, ok)
	raw, err := unixConn.SyscallConn()
	require.NoError(t, err)
	var flags int
	var flagsErr error
	require.NoError(t, raw.Control(func(fd uintptr) {
		flags, flagsErr = unix.FcntlInt(fd, unix.F_GETFL, 0)
	}))
	require.NoError(t, flagsErr)
	require.NotZero(t, flags&unix.O_NONBLOCK, "the accepted socket was switched to blocking mode")
}
