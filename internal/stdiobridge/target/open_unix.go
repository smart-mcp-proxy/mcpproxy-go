//go:build !windows

package target

import (
	"os"
	"syscall"
)

// openNoBlock opens path without blocking on a FIFO with no writer
// (FR-002a, FR-004).
func openNoBlock(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
}
