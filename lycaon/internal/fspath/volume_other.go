//go:build !linux && !darwin

package fspath

import "errors"

// MountPoints is not available on this system.
func MountPoints() ([]string, error) { return nil, errors.ErrUnsupported }
