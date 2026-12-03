//go:build !nogui && !headless && windows

package tray

import "golang.org/x/sys/windows"

func showSignInDialog(title, message string) bool {
	const idOK = 1
	t, _ := windows.UTF16PtrFromString(title)
	m, _ := windows.UTF16PtrFromString(message)
	ret, _ := windows.MessageBox(0, m, t, windows.MB_OKCANCEL|windows.MB_ICONWARNING|windows.MB_TOPMOST|windows.MB_SETFOREGROUND)
	return ret == idOK
}
