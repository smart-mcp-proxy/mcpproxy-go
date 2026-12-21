//go:build !linux && !darwin

package runtime

// exchangeFiles has no atomic exchange on this platform (Windows included:
// slice 2 uses the never-overwrite fallback there, see research R9).
func exchangeFiles(_, _ string) (ok bool, err error) { return false, nil }
