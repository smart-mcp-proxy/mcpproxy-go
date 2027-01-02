//go:build !windows

package sandbox

import (
	"context"
	"errors"
)

// WrapMXC always fails here: MXC's process containers exist on Windows only.
func WrapMXC(context.Context, MXCSpec) (*MXCCommand, error) {
	return nil, errors.New("MXC runs on Windows only")
}
