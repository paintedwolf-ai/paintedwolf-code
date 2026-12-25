package hitl

import "github.com/lycaon/lycaon/internal/projectroot"

// FoundFile is a file a call came to without naming it.
type FoundFile struct {
	// Path is canonical. Named is how a call would name the file: relative
	// inside the project, else the path itself.
	Path, Named string
	// Places tell where the file lies for path rules. ReadHolds without rules
	// need none.
	Places projectroot.FilePlaces
}

// HeldRead says why a call may not read a file without an answer. Both are
// empty when the host refuses the file without naming a place.
type HeldRead struct {
	// Location titles the sensitive place the file belongs to.
	Location string
	// Rule is the pattern of the person's path rule that holds it.
	Rule string
}

// ReadHolds answers for one call which files it may find but not read, because
// a call that named one would be asked about it or refused.
type ReadHolds struct {
	// Key names the rules and approvals the answers follow from.
	Key string
	// Ruled says that path rules can hold a file.
	Ruled bool
	// Of judges a read of one file.
	Of func(FoundFile) (HeldRead, bool)
}
