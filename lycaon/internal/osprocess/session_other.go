//go:build !darwin && !linux

package osprocess

// SessionMembers has no session table to read on this platform.
func SessionMembers(int) []int { return nil }

// SessionMembersChecked reports that session listing is unavailable on this platform.
func SessionMembersChecked(int) ([]int, SessionListingStatus) { return nil, SessionListingFailed }

// InSession reports false when session membership cannot be checked on this platform.
func InSession(Incarnation, int) bool { return false }

// InspectSessionMember reports uncertain when session inspection is unavailable.
func InspectSessionMember(int, int) (Incarnation, SessionInspection) {
	return Incarnation{}, SessionMemberUncertain
}
