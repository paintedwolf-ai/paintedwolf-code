//go:build unix && !darwin && !linux

package exec

// awaitLeaderExit cannot observe an exit without reaping on this platform.
func awaitLeaderExit(int) bool { return false }

// leaderExited cannot observe an exit without reaping on this platform.
func leaderExited(int) bool { return false }
