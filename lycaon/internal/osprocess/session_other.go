//go:build !darwin && !linux

package osprocess

// SessionMembers has no session table to read on this platform.
func SessionMembers(int) ([]Incarnation, error) { return nil, nil }

// InSession has no session table to read on this platform.
func (Incarnation) InSession(int) bool { return false }
