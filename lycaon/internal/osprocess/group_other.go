//go:build !darwin && !linux

package osprocess

import "errors"

// GroupCommands has no process groups to read on this platform.
func GroupCommands(int) ([]string, error) {
	return nil, errors.ErrUnsupported
}
