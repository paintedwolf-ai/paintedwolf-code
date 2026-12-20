//go:build !darwin && !linux

package osprocess

// SessionMembers has no session table to read on this platform.
func SessionMembers(int) []int { return nil }

// SessionMembersChecked reports that session listing is unavailable on this platform.
func SessionMembersChecked(int) ([]int, bool) { return nil, false }

// InSession reports false when session membership cannot be checked on this platform.
func InSession(Incarnation, int) bool { return false }
