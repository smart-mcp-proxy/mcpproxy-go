//go:build windows

package stdiobridge

import (
	"errors"
	"net"

	"golang.org/x/sys/windows"
)

// peerIsCurrentUser reports whether the server process of a named pipe runs
// as the current user (FR-003: GetNamedPipeServerProcessId and the process
// token's user).
func peerIsCurrentUser(conn net.Conn) error {
	fd, ok := conn.(interface{ Fd() uintptr })
	if !ok {
		return errors.New("not a named pipe")
	}
	var pid uint32
	if err := windows.GetNamedPipeServerProcessId(windows.Handle(fd.Fd()), &pid); err != nil {
		return err
	}
	peer, err := processUserSID(pid)
	if err != nil {
		return err
	}
	self, err := processUserSID(windows.GetCurrentProcessId())
	if err != nil {
		return err
	}
	if !windows.EqualSid(peer, self) {
		return errPeerRejected
	}
	return nil
}

func processUserSID(pid uint32) (*windows.SID, error) {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return nil, err
	}
	defer func() { _ = windows.CloseHandle(h) }()
	var tok windows.Token
	if err := windows.OpenProcessToken(h, windows.TOKEN_QUERY, &tok); err != nil {
		return nil, err
	}
	defer func() { _ = tok.Close() }()
	user, err := tok.GetTokenUser()
	if err != nil {
		return nil, err
	}
	return user.User.Sid.Copy()
}
