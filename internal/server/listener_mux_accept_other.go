//go:build !unix && !windows

package server

// isPlatformTemporaryAcceptError: no extra transient accept errors are known
// on this platform beyond what Temporary() reports.
func isPlatformTemporaryAcceptError(error) bool { return false }
