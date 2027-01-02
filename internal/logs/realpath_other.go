//go:build !windows

package logs

import "path/filepath"

// resolveDir returns the target path for dir, or "" when dir cannot be
// resolved.
func resolveDir(dir string) string {
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return ""
	}
	return resolved
}
