//go:build windows

package target

import "os"

// openNoBlock opens path for reading; Windows has no FIFO special files.
func openNoBlock(path string) (*os.File, error) {
	return os.Open(path)
}
