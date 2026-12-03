//go:build darwin || freebsd

package stdiobridge

import (
	"errors"
	"net"
	"os"

	"golang.org/x/sys/unix"
)

// peerIsCurrentUser reports whether the peer of a Unix socket runs as the
// current user (FR-003, LOCAL_PEERCRED).
func peerIsCurrentUser(conn net.Conn) error {
	uc, ok := conn.(*net.UnixConn)
	if !ok {
		return errors.New("not a unix socket")
	}
	raw, err := uc.SyscallConn()
	if err != nil {
		return err
	}
	var cred *unix.Xucred
	var credErr error
	if err := raw.Control(func(fd uintptr) {
		cred, credErr = unix.GetsockoptXucred(int(fd), unix.SOL_LOCAL, unix.LOCAL_PEERCRED)
	}); err != nil {
		return err
	}
	if credErr != nil {
		return credErr
	}
	if int(cred.Uid) != os.Geteuid() {
		return errPeerRejected
	}
	return nil
}
