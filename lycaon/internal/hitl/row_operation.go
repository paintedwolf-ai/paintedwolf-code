package hitl

import "github.com/lycaon/lycaon/internal/recordrelations"

// RowOperation is the declared operation of a row that the host's records take.
// The action's Tool is then the operation's lasting name.
type RowOperation struct {
	Tier recordrelations.ApprovalTier
	// Title and Text say the act in the words of its card, IfWrong what a
	// mistaken yes leads to.
	Title, Text, IfWrong string
	// ReleasedTools are the tools whose rules hold for the operation. A row
	// stands for a call of the first.
	ReleasedTools []string
	Files         []NativePathTarget
}

// StandsFor is the released tool whose saved answers hold for the row, or empty.
func (r *RowOperation) StandsFor() string {
	if r == nil || len(r.ReleasedTools) == 0 {
		return ""
	}
	return r.ReleasedTools[0]
}
