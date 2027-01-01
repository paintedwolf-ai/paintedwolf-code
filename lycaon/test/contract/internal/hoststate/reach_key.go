package hoststate

import "github.com/lycaon/lycaon/internal/toolreach"

// ReachKey identifies what a frozen request can call. Equal keys mean equal
// answers to every toolreach question.
type ReachKey struct {
	tools    string
	programs *toolreach.ProgramTable
}

// ReachKey covers the inputs of a.Reach: offered and loadable tools, their
// argument schemas and program admission. It reports false when a.Reach cannot
// be compared exactly.
func (a TurnAuthority) ReachKey() (ReachKey, bool) {
	if a.ProgramTable == nil {
		return ReachKey{}, false
	}
	tools, err := digestAdmittedValue([]any{a.Offered, a.Reader.Requestable(), a.Schemas, a.PostLoadSchemas})
	return ReachKey{tools: tools, programs: a.ProgramTable}, err == nil
}
