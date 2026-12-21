//go:build !windows

package config

import "os"

func renameReplacing(from, to string) error { return os.Rename(from, to) }

// RenameReplacing is os.Rename here; see the Windows file for why it differs.
func RenameReplacing(from, to string) error { return os.Rename(from, to) }

// ReadFileWaiting is os.ReadFile here; see the Windows file for why it differs.
func ReadFileWaiting(path string) ([]byte, error) { return os.ReadFile(path) }

// BlockedByReader reports whether err is a refusal caused by another program
// holding the file; only Windows has such refusals.
func BlockedByReader(err error) bool { return false }
