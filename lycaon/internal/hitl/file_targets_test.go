package hitl

import (
	"testing"

	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestFileTargetsSayWhatIsWritten(t *testing.T) {
	const path = "/project/file"
	named := ActionInvocation{Files: []string{path}}
	bound := func(write bool) ActionInvocation {
		return ActionInvocation{Tool: toolcontract.ToolCodeRewrite, Files: []string{path}, NativePathTargets: []NativePathTarget{{Path: path, Write: write}}}
	}
	with := func(tool string) ActionInvocation { in := named; in.Tool = tool; return in }
	changed := ActionMutations{FileChanges: []api.ApprovalFileChange{{Path: path}}}
	for name, tc := range map[string]struct {
		action ProposedAction
		write  bool
	}{
		"bound operand decides over the contract": {ProposedAction{Invocation: bound(false)}, false},
		"bound write":             {ProposedAction{Invocation: bound(true)}, true},
		"tool that writes paths":  {ProposedAction{Invocation: with(toolcontract.ToolCodeRewrite)}, true},
		"tool that reads paths":   {ProposedAction{Invocation: with(toolcontract.ToolGrep)}, false},
		"tool without a contract": {ProposedAction{Invocation: with("mcp_fixture_read")}, false},
		"prepared change":         {ProposedAction{Invocation: with(toolcontract.ToolCommand), Mutations: changed}, true},
	} {
		targets := tc.action.FileTargets()
		if len(targets) != 1 || targets[0].Path != path || targets[0].Write != tc.write {
			t.Errorf("%s: %+v", name, targets)
		}
	}
}
