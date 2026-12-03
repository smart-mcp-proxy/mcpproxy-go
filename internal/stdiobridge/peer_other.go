//go:build !linux && !darwin && !freebsd && !windows

package stdiobridge

import (
	"errors"
	"net"
)

// peerIsCurrentUser cannot determine the peer's user on this platform, so
// every IPC peer is refused (FR-003: an undeterminable user is closed).
func peerIsCurrentUser(net.Conn) error {
	return errors.New("peer user cannot be determined on this platform")
}
