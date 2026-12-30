//go:build !darwin && !linux

package osprocess

// Phase has no process state source on this platform.
func (Incarnation) Phase() Phase { return PhaseUnknown }
