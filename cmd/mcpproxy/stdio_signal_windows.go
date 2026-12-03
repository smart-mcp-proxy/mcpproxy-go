//go:build windows

package main

// ignoreSIGPIPE is a no-op on Windows, which has no SIGPIPE.
func ignoreSIGPIPE() {}
