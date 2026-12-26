package hitl

import (
	"maps"
	"slices"

	"github.com/lycaon/lycaon/internal/toolcontract"
)

// Edits reports an action that replaces the content of a file that exists.
func (in ActionInvocation) Edits() bool {
	return slices.ContainsFunc(in.NativePathTargets, func(target NativePathTarget) bool { return target.Edits })
}

// FormerTools lists the retired tools whose work the action does, so that a
// rule written for one still finds it. Multi-stage commands ask each stage for
// itself.
func (in ActionInvocation) FormerTools() []string {
	edits := in.Edits()
	if len(in.BoundStages) == 0 {
		return toolcontract.FormerTools(in.Tool, edits)
	}
	found := map[string]bool{}
	for _, stage := range in.BoundStages {
		for _, name := range toolcontract.FormerToolsForStage(stage, edits) {
			found[name] = true
		}
	}
	for _, name := range toolcontract.FormerTools(in.Tool, edits) {
		found[name] = true
	}
	if len(found) == 0 {
		return nil
	}
	return slices.Sorted(maps.Keys(found))
}
