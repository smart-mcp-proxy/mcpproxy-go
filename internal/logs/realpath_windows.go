//go:build windows

package logs

import (
	"strings"

	"golang.org/x/sys/windows"
)

// resolveDir returns the final path Windows opens for dir, or "" when dir
// cannot be resolved. filepath.EvalSymlinks does not follow every junction
// under Go 1.26 (#2612).
func resolveDir(dir string) string {
	name, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return ""
	}
	handle, err := windows.CreateFile(name, 0,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil,
		windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return ""
	}
	defer func() { _ = windows.CloseHandle(handle) }()

	buf := make([]uint16, windows.MAX_LONG_PATH)
	n, err := windows.GetFinalPathNameByHandle(handle, &buf[0], uint32(len(buf)), 0)
	if err != nil || int(n) >= len(buf) {
		return ""
	}
	target := windows.UTF16ToString(buf[:n])
	if strings.HasPrefix(target, `\\?\UNC\`) {
		return `\\` + strings.TrimPrefix(target, `\\?\UNC\`)
	}
	return strings.TrimPrefix(target, `\\?\`)
}
