//go:build !nogui && !headless && windows

package tray

import "golang.org/x/sys/windows"

// signInButton is the confirm button MB_OKCANCEL shows.
const signInButton = "OK"

func showSignInDialog(title, message string) bool {
	const idOK = 1
	t, err := windows.UTF16PtrFromString(title)
	if err != nil {
		return false
	}
	m, err := windows.UTF16PtrFromString(message)
	if err != nil {
		return false // never ask with a blank message
	}
	ret, _ := windows.MessageBox(0, m, t, windows.MB_OKCANCEL|windows.MB_ICONWARNING|windows.MB_TOPMOST|windows.MB_SETFOREGROUND)
	return ret == idOK
}
