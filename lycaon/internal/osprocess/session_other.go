//go:build !darwin && !linux

package osprocess

import "errors"

// SessionMembers has no session table to read on this platform.
func SessionMembers(int) ([]Incarnation, error) { return nil, errors.ErrUnsupported }

// InSession has no session table to read on this platform.
func (Incarnation) InSession(int) bool { return false }
