package settings

import (
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/testutil"
)

func namedWrite(tool string, targets ...hitl.NativePathTarget) hitl.ProposedAction {
	action := ladderAction()
	action.Invocation = hitl.ActionInvocation{Tool: tool, EntryTool: "command", NativePathTargets: targets}
	for _, target := range targets {
		action.Invocation.Files = append(action.Invocation.Files, target.Path)
	}
	return action
}

// A rule on every write follows what the call declares. The name of the tool
// changes nothing.
func TestWriteRuleFollowsTheDeclaredEffect(t *testing.T) {
	written, read := hitl.NativePathTarget{Path: "/tmp/proj/a.txt", Write: true}, hitl.NativePathTarget{Path: "/tmp/proj/a.txt"}
	effect := func(action hitl.ProposedAction, writes bool) hitl.ProposedAction {
		action.Invocation.OperationWrites = &writes
		return action
	}
	for _, tc := range []struct {
		name   string
		action hitl.ProposedAction
		writes bool
	}{
		{"named file", namedWrite("any", read, written), true},
		{"file only read", effect(namedWrite("any", read), false), false},
		{"effect without a file", effect(namedWrite("any"), true), true},
		{"writer's form that only reads", effect(namedWrite("delete"), false), false},
	} {
		for _, stored := range []ApprovalEffect{ApprovalEffectDeny, ApprovalEffectAsk} {
			approvals := ladderGate(t)
			testutil.FailErr(t, "store rule", approvals.store.PutGlobal(ApprovalConfig{Rules: []ApprovalRule{{Category: ApprovalCategoryTool, Pattern: ToolClassWrite, Effect: stored}}}))
			result, err := approvals.Evaluate(t.Context(), tc.action)
			testutil.FailErr(t, "evaluate "+tc.name, err)
			if result.Denied != (tc.writes && stored == ApprovalEffectDeny) || result.Required() != (tc.writes && stored == ApprovalEffectAsk) {
				t.Errorf("%s under %s: denied = %t, asked = %t, want a match = %t", tc.name, stored, result.Denied, result.Required(), tc.writes)
			}
		}
	}
}

// A remembered answer for a write names its file. An answer for a tool that was
// asked while reading does not reach a file the same tool writes.
func TestRememberedWriteNamesItsFile(t *testing.T) {
	first, second := filepath.Join("/tmp/proj", "a.txt"), filepath.Join("/tmp/proj", "b.txt")
	write := func(path string) hitl.NativePathTarget { return hitl.NativePathTarget{Path: path, Write: true} }
	if got := GrantPredicateForAction(namedWrite("sed", write(first))); got.Category != ApprovalCategoryPath || got.Pattern != first {
		t.Errorf("one file: %+v", got)
	}
	if got := GrantPredicateForAction(namedWrite("copy", hitl.NativePathTarget{Path: first}, write(second))); got.Category != ApprovalCategoryPath || got.Pattern != "" {
		t.Errorf("two files: %+v, want only the exact action", got)
	}

	grant := func(rule ApprovalRule) hitl.ApprovalGrant {
		offer := ladderGate(t).makeGrantOffer(namedWrite("sed", write(first)), rule, hitl.ApprovalGrantScopeChat, hitl.BoundaryWitness(hitl.Contained{}), "")
		return offer.Grant
	}
	path := grant(ApprovalRule{Category: ApprovalCategoryPath, Pattern: first})
	tool := grant(ApprovalRule{Category: ApprovalCategoryTool, Pattern: "sed"})
	for _, tc := range []struct {
		name   string
		grant  hitl.ApprovalGrant
		action hitl.ProposedAction
		want   bool
	}{
		{"same file", path, namedWrite("sed", write(first)), true},
		{"other file", path, namedWrite("sed", write(second)), false},
		{"tool read", tool, namedWrite("sed", hitl.NativePathTarget{Path: second}), true},
		{"tool write", tool, namedWrite("sed", write(second)), false},
	} {
		if got := grantMatchesAction(tc.grant, tc.action); got != tc.want {
			t.Errorf("%s: covered = %t, want %t", tc.name, got, tc.want)
		}
	}
}
