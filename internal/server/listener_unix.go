//go:build (linux || darwin) && !windows

package server

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"time"

	"go.uber.org/zap"
)

// createUnixListenerPlatform creates a Unix domain socket listener
// This is the Unix/Linux/macOS implementation
func createUnixListenerPlatform(socketPath string, logger *zap.Logger) (*Listener, error) {
	logger.Info("Creating Unix domain socket listener", zap.String("path", socketPath))

	// Ensure parent directory exists with secure permissions
	dir := filepath.Dir(socketPath)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, fmt.Errorf("cannot create socket directory: %w", err)
	}

	// Clean up stale socket if it exists
	if err := cleanupStaleSocket(socketPath, logger); err != nil {
		return nil, fmt.Errorf("cannot cleanup stale socket: %w", err)
	}

	// Create the Unix socket listener
	ln, err := net.Listen("unix", socketPath)
	if err != nil {
		return nil, fmt.Errorf("cannot create Unix socket: %w", err)
	}

	// Set secure permissions on the socket file (user read/write only)
	if err := os.Chmod(socketPath, 0600); err != nil {
		ln.Close()
		os.Remove(socketPath)
		return nil, fmt.Errorf("cannot set socket permissions: %w", err)
	}

	// Verify ownership
	if err := verifySocketOwnership(socketPath, logger); err != nil {
		ln.Close()
		os.Remove(socketPath)
		return nil, fmt.Errorf("socket ownership verification failed: %w", err)
	}

	ul := &unixListener{
		Listener:   ln,
		socketPath: socketPath,
		logger:     logger,
	}
	ul.expectedUID.Store(uint32(os.Getuid()))

	listener := &Listener{
		Listener: ul,
		Source:   ConnectionSourceTray,
		Address:  socketPath,
	}

	logger.Info("Unix domain socket listener created",
		zap.String("path", socketPath),
		zap.String("permissions", "0600"))

	return listener, nil
}

// cleanupStaleSocket removes a stale socket file left by a crashed process
func cleanupStaleSocket(socketPath string, logger *zap.Logger) error {
	// Check if socket file exists
	if _, err := os.Stat(socketPath); os.IsNotExist(err) {
		return nil // No cleanup needed
	}

	logger.Info("Socket file exists, checking if stale", zap.String("path", socketPath))

	// Try to connect to the socket with a short timeout
	conn, err := net.DialTimeout("unix", socketPath, 1*time.Second)
	if err == nil {
		// Socket is active, another process is using it
		conn.Close()
		return fmt.Errorf("socket is in use by another process")
	}

	// Socket exists but not accepting connections → stale socket
	logger.Info("Removing stale socket file", zap.String("path", socketPath))
	if err := os.Remove(socketPath); err != nil {
		return fmt.Errorf("cannot remove stale socket: %w", err)
	}

	return nil
}

// verifySocketOwnership checks that the socket is owned by the current user
func verifySocketOwnership(socketPath string, logger *zap.Logger) error {
	info, err := os.Stat(socketPath)
	if err != nil {
		return fmt.Errorf("cannot stat socket: %w", err)
	}

	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("cannot get socket ownership info")
	}

	currentUID := uint32(os.Getuid())
	if stat.Uid != currentUID {
		return fmt.Errorf("socket not owned by current user (uid=%d, expected=%d)", stat.Uid, currentUID)
	}

	logger.Debug("Socket ownership verified",
		zap.String("path", socketPath),
		zap.Uint32("uid", stat.Uid))

	return nil
}

// unixListener wraps net.Listener to add cleanup on close
type unixListener struct {
	net.Listener
	socketPath string
	logger     *zap.Logger
	// expectedUID is the only peer UID allowed to connect: the process's own.
	// Atomic so tests can change it while Accept is blocked.
	expectedUID atomic.Uint32
}

// Close closes the listener and removes the socket file
func (ul *unixListener) Close() error {
	ul.logger.Info("Closing Unix domain socket listener", zap.String("path", ul.socketPath))

	// Close the listener first
	err := ul.Listener.Close()

	// Remove the socket file
	if removeErr := os.Remove(ul.socketPath); removeErr != nil {
		ul.logger.Warn("Failed to remove socket file", zap.Error(removeErr), zap.String("path", ul.socketPath))
	} else {
		ul.logger.Debug("Socket file removed", zap.String("path", ul.socketPath))
	}

	return err
}

// Accept returns the next connection whose peer has the expected UID.
//
// A peer that fails verification (another UID, or credentials that cannot be
// read) is closed, logged and skipped: it is a refusal of that one peer, not a
// listener failure. Only errors from the underlying listener are returned, so
// the multiplex listener, which treats any Accept error as fatal, keeps serving
// (issue #2125: `sudo mcpproxy --system status` used to stop the service).
func (ul *unixListener) Accept() (net.Conn, error) {
	for {
		conn, err := ul.Listener.Accept()
		if err != nil {
			return nil, err
		}

		ucred, err := ul.verifyPeer(conn)
		if err != nil {
			_ = conn.Close()
			ul.logger.Warn("Rejected Unix socket connection",
				zap.Error(err),
				zap.String("path", ul.socketPath))
			continue
		}

		ul.logger.Debug("Accepted connection with verified UID",
			zap.Uint32("uid", ucred.Uid),
			zap.Uint32("gid", ucred.Gid),
			zap.Int32("pid", ucred.Pid))

		return conn, nil
	}
}

// verifyPeer reads the peer's credentials and checks its UID against the
// expected one. A non-nil error means the connection must be refused.
func (ul *unixListener) verifyPeer(conn net.Conn) (*Ucred, error) {
	unixConn, ok := conn.(*net.UnixConn)
	if !ok {
		return nil, fmt.Errorf("not a Unix connection")
	}

	// Read the peer credentials on the connection's own descriptor through
	// SyscallConn. UnixConn.File().Fd() would put the shared socket into
	// blocking mode, so read deadlines (ReadHeaderTimeout, shutdown) stop
	// working for that connection.
	raw, err := unixConn.SyscallConn()
	if err != nil {
		return nil, fmt.Errorf("cannot get connection file descriptor: %w", err)
	}
	var ucred *Ucred
	var credErr error
	if err := raw.Control(func(fd uintptr) {
		// SO_PEERCRED (Linux) or LOCAL_PEERCRED (BSD/macOS)
		ucred, credErr = getPeerCredentials(int(fd))
	}); err != nil {
		return nil, fmt.Errorf("cannot get connection file descriptor: %w", err)
	}
	if credErr != nil {
		return nil, fmt.Errorf("cannot get peer credentials: %w", credErr)
	}

	expectedUID := ul.expectedUID.Load()
	if ucred.Uid != expectedUID {
		return nil, fmt.Errorf("connection from different user (uid=%d, expected=%d)", ucred.Uid, expectedUID)
	}

	return ucred, nil
}

// Ucred holds Unix credentials
type Ucred struct {
	Pid int32
	Uid uint32
	Gid uint32
}

// getPeerCredentials gets the credentials of the peer connected to the socket
// Platform-specific implementations in listener_linux.go and listener_darwin.go
func getPeerCredentials(fd int) (*Ucred, error) {
	return getPeerCredentialsPlatform(fd)
}

// createNamedPipeListenerPlatform is a stub for Unix platforms (not supported)
func createNamedPipeListenerPlatform(pipeName string, logger *zap.Logger) (*Listener, error) {
	return nil, fmt.Errorf("named pipes are only supported on Windows")
}
