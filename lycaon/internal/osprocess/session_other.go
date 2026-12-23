//go:build !darwin && !linux

package osprocess

// SessionMembers has no session table to read on this platform.
func SessionMembers(int) []int { return nil }

// SessionMembersChecked reports that session listing is unavailable on this platform.
func SessionMembersChecked(int) ([]int, SessionListingStatus) { return nil, SessionListingFailed }

// InspectSessionMember reports uncertain when session inspection is unavailable.
func InspectSessionMember(int, int) (Incarnation, SessionInspection) {
	return Incarnation{}, SessionMemberUncertain
}
