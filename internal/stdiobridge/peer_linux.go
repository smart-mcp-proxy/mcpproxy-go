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
	overflow := overflowUID()
	if cred.Uid == overflow || int(cred.Uid) != os.Geteuid() {
		return errPeerRejected
	}
	return nil
}

// defaultOverflowUID is the kernel's default overflow uid.
const defaultOverflowUID = 65534

// overflowUID reads the kernel's overflow uid; when /proc/sys is not
// readable (e.g. a procfs mounted with subset=pid) the kernel default is
// used, so a same-user core is still reachable.
func overflowUID() uint32 {
	data, err := os.ReadFile("/proc/sys/kernel/overflowuid")
	if err != nil {
		return defaultOverflowUID
	}
	n, err := strconv.ParseUint(strings.TrimSpace(string(data)), 10, 32)
	if err != nil {
		return defaultOverflowUID
	}
	return uint32(n)
}
