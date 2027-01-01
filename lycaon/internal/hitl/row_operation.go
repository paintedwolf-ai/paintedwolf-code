package hitl

import (
	"slices"

	"github.com/lycaon/lycaon/internal/recordrelations"
)

// RowOperation is the declared operation of a row that the host's records take.
// The action's Tool is then the operation's lasting name.
type RowOperation struct {
	Tier recordrelations.ApprovalTier
	// Title and Text say the act in the words of its card, IfWrong what a
	// mistaken yes leads to.
	Title, Text, IfWrong string
	// ReleasedTools are the tools whose rules and answers hold for the operation.
	ReleasedTools []string
	Files         []NativePathTarget
}

// StandsFor reports whether the row stands for a call of the released tool.
func (r *RowOperation) StandsFor(tool string) bool {
	return r != nil && tool != "" && slices.Contains(r.ReleasedTools, tool)
}
