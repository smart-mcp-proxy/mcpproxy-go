//go:build windows

package auth

// tightenHMACKeyMode is a no-op on Windows, which has no POSIX mode bits.
func tightenHMACKeyMode(string) {}
