package hitl

// HeldRead says why a found file stays out of a result.
type HeldRead struct {
	// Location titles the sensitive place it belongs to; empty when the host
	// refuses the file without naming a place.
	Location string
}

// ReadHolds answers for one call which files it may find but not read, because
// a call that named one would be asked about it or refused.
type ReadHolds struct {
	// Key names the approvals the answers follow from.
	Key string
	// Of judges a read of the file at the canonical path. Named is how a call
	// would name it: relative inside the project, else the path itself.
	Of func(path, named string) (HeldRead, bool)
}
