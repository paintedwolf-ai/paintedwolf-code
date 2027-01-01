package tools

import (
	"context"
	"maps"
	"slices"

	"github.com/lycaon/lycaon/internal/pathrule"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/pkg/api"
)

// ProjectChangeRule is a project's own rule that forbids a call to change the
// project's files. It is decided when the call starts and holds until it ends.
type ProjectChangeRule struct {
	// Rule names the project's rule: its code, message and file.
	Rule pathrule.Rule
	// Reject is the refusal of the whole call by that rule.
	Reject *toolrejection.ToolReject
}

// ClosedFolders are the path rules that hold the project's rule for the call.
func (r *ProjectChangeRule) ClosedFolders(tc ToolContext) []pathrule.Rule {
	if r == nil {
		return nil
	}
	return pathrule.ClosedToChanges(tc.RuleFolders(), r.Rule)
}

// checkProjectChangeRule refuses changes to the project's files that the
// project's own rule forbids.
func (tc ToolContext) checkProjectChangeRule(ctx context.Context, changes []FileChange) error {
	var places []string
	for _, change := range changes {
		if change.Preview.Target == FileChangeTargetIndex {
			continue
		}
		places = append(places, change.Path)
		if change.Preview.Operation != string(api.SourceChangeOpCreate) {
			places = append(places, change.FromPath)
		}
	}
	if reject := tc.RefusedProjectChange(places...); reject != nil {
		return reject
	}
	return ctx.Err()
}

// RefusedProjectChange is the refusal of a change at these places by the
// project's own rule, or nil.
func (tc ToolContext) RefusedProjectChange(places ...string) *toolrejection.ToolReject {
	rule := tc.Files.ChangeRule
	if rule == nil {
		return nil
	}
	closed := pathrule.Close(rule.ClosedFolders(tc))
	var held []string
	for _, place := range places {
		if place == "" || slices.Contains(held, place) {
			continue
		}
		if _, closed := closed.At(place, pathrule.Write); closed {
			held = append(held, place)
		}
	}
	if len(held) == 0 {
		return nil
	}
	reject := *rule.Reject
	reject.Data = maps.Clone(reject.Data)
	reject.Data["path"], reject.Data["rule_paths"] = held[0], held
	return &reject
}
