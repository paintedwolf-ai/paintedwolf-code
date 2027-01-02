//go:build unix && !darwin && !linux

package osprocess

// AwaitExit cannot observe an exit without reaping on this platform.
func AwaitExit(int) bool { return false }

// Exited cannot observe an exit without reaping on this platform.
func Exited(int) bool { return false }
