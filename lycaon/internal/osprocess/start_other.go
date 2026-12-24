//go:build !darwin && !linux

package osprocess

// Identify has no incarnation source on this platform, so no caller can prove a
// pid still names the process it recorded.
func Identify(int) (Incarnation, error) { return Incarnation{}, ErrUnidentified }

// CommandName has no process table source on this platform.
func CommandName(int) (string, bool) { return "", false }
