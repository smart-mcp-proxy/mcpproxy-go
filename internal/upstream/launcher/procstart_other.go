//go:build !linux && !darwin

package launcher

// processStartTime is not read here: on Windows the Job Object stops the
// child with mcpproxy, and other platforms have no reader, so nothing is
// recorded and nothing is reaped.
func processStartTime(int) (uint64, bool) { return 0, false }

func (r OrphanRecord) killOrphanGroup() bool { return false }

func bootID() string { return "" }
