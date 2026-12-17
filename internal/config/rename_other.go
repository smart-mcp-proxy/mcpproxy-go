//go:build !windows

package config

import "os"

func renameReplacing(from, to string) error { return os.Rename(from, to) }
