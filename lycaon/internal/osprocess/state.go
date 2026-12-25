package osprocess

// ProcessState is the kernel scheduling state observed for one verified incarnation.
type ProcessState uint8

const (
	StateUnknown ProcessState = iota
	StateRunning
	StateStopped
	StateExited
)

// SessionInspection classifies whether a candidate PID listed in a session is
// verified to belong to that session, proven exited or replaced, or could not
// be verified due to an uncertain inspection error.
type SessionInspection uint8

const (
	SessionMemberVerified SessionInspection = iota
	SessionMemberAbsentOrReplaced
	SessionMemberUncertain
)

// SessionListingStatus classifies the completeness of a session-table scan.
type SessionListingStatus uint8

const (
	SessionListingComplete SessionListingStatus = iota
	SessionListingIncomplete
	SessionListingFailed
)
