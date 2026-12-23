package hitl

import (
	"slices"

	"github.com/lycaon/lycaon/internal/toolcontract"
)

// Edits reports an action that replaces the content of a file that exists.
func (in ActionInvocation) Edits() bool {
	return slices.ContainsFunc(in.NativePathTargets, func(target NativePathTarget) bool { return target.Edits })
}

// FormerTools lists the retired tools whose work the action does, so that a
// rule written for one still finds it.
func (in ActionInvocation) FormerTools() []string {
	return slices.DeleteFunc(toolcontract.RetiredNames(), func(name string) bool {
		if toolcontract.RetiredEditor(name) {
			return !in.Edits()
		}
		return toolcontract.ClassesOf(in.Tool)&toolcontract.ClassesOf(name) == 0
	})
}
