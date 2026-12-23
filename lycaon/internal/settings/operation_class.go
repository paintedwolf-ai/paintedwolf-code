package settings

import "github.com/lycaon/lycaon/internal/hitl"

// ToolClassWrite is the approval-rule pattern naming every operation that
// changes files.
const ToolClassWrite = "write"

// operationInClass reports whether the operation belongs to a rule class. The
// targets and effects it declares decide, never its name.
func operationInClass(action hitl.ProposedAction, class string) bool {
	return class == ToolClassWrite && action.Invocation.Writes()
}
