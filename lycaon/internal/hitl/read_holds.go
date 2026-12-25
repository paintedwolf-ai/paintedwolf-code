package hitl

import "github.com/lycaon/lycaon/internal/projectroot"

// ReadHolds answers for one call which files a person's path rules keep it from
// reading without an answer of its own.
type ReadHolds struct {
	// Key names the rules and approvals the answers follow from.
	Key string
	// Of returns the rule that holds a read of the file at path.
	Of func(path string, places projectroot.FilePlaces) (ApprovalRuleMatch, bool)
}
