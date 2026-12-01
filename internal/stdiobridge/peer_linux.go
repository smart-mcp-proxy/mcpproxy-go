//go:build linux

package stdiobridge

import (
	"errors"
	"net"
	"os"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// peerIsCurrentUser reports whether the peer of a Unix socket runs as the
// current user (FR-003, SO_PEERCRED).
func peerIsCurrentUser(conn net.Conn) error {
	uc, ok := conn.(*net.UnixConn)
	if !ok {
		return errors.New("not a unix socket")
	}
	raw, err := uc.SyscallConn()
	if err != nil {
		return err
	}
	var cred *unix.Ucred
	var credErr error
	if err := raw.Control(func(fd uintptr) {
		cred, credErr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	}); err != nil {
		return err
	}
	if credErr != nil {
		return credErr
	}
	// An unmapped peer (another user namespace) is reported as the overflow
	// uid; it proves nothing about the peer, so it is refused even when the
	// bridge itself runs as that uid.
	overflow, ok := overflowUID()
	if !ok || cred.Uid == overflow || int(cred.Uid) != os.Getuid() {
		return errPeerRejected
	}
	return nil
}

// overflowUID reads the kernel's overflow uid. When it cannot be read the
// check fails closed: ok is false and every peer is refused.
func overflowUID() (uint32, bool) {
	data, err := os.ReadFile("/proc/sys/kernel/overflowuid")
	if err != nil {
		return 0, false
	}
	n, err := strconv.ParseUint(strings.TrimSpace(string(data)), 10, 32)
	if err != nil {
		return 0, false
	}
	return uint32(n), true
}
