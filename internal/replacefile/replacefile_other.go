//go:build !windows

// Package replacefile moves a finished temp file over the file it replaces.
package replacefile

import "os"

// Rename is os.Rename: here an open file does not stop it from being replaced.
func Rename(from, to string) error { return os.Rename(from, to) }
