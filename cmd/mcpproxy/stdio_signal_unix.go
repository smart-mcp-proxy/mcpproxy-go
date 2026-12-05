//go:build !windows

package main

import (
	"os/signal"
	"syscall"
)

// ignoreSIGPIPE makes a write to a closed stdout return EPIPE instead of
// killing the process, so the bridge's stdout-failure shutdown runs (FR-015).
func ignoreSIGPIPE() { signal.Ignore(syscall.SIGPIPE) }
