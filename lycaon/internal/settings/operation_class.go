package settings

import "github.com/lycaon/lycaon/internal/hitl"

// toolClassFileEdit is the class of the retired editing tools: the operation
// replaces the content of a file that exists.
const toolClassFileEdit = "file_edit"

// operationInClass reports whether the operation of action belongs to class.
// Its declared targets decide.
func operationInClass(action hitl.ProposedAction, class string) bool {
	if class != toolClassFileEdit {
		return false
	}
	for _, target := range action.Invocation.NativePathTargets {
		if target.Edits {
			return true
		}
	}
	return false
}
