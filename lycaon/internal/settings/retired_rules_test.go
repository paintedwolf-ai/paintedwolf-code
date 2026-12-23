package settings_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

func approvalStoreWithRule(t *testing.T, tool, effect string) *settings.ApprovalStore {
	t.Helper()
	path := filepath.Join(t.TempDir(), "approvals.yaml")
	body := "rules:\n  - category: tool\n    pattern: " + tool + "\n    effect: " + effect + "\n"
	testutil.FailErr(t, "store released rule", os.WriteFile(path, []byte(body), 0o600))
	store, err := settings.NewApprovalStoreAt(path)
	testutil.FailErr(t, "open approval store", err)
	return store
}

// A stored rule for a retired editor decides each change of an existing file
// and nothing else.
func TestStoredRuleForARetiredEditorDecidesEdits(t *testing.T) {
	for _, name := range toolcontract.RetiredEditors() {
		for _, effect := range []string{"deny", "ask"} {
			gate := settings.NewRuleApprovalGate(approvalStoreWithRule(t, name, effect), settingstest.EmptySources())
			for _, edits := range []bool{true, false} {
				result, err := gate.Evaluate(context.Background(), hitl.ProposedAction{Invocation: hitl.ActionInvocation{
					Tool: "write", NativePathTargets: []hitl.NativePathTarget{{Edits: edits}},
				}})
				testutil.FailErr(t, "evaluate", err)
				denied, asked := edits && effect == "deny", edits && effect == "ask"
				if result.Denied != denied || len(result.MatchedRules) > 0 != (denied || asked) {
					t.Errorf("%s %s, edits=%v: %+v", effect, name, edits, result)
				}
			}
		}
	}
}

func TestStoredDenyForADelegationToolHoldsTask(t *testing.T) {
	gate := settings.NewRuleApprovalGate(approvalStoreWithRule(t, "delegate_dispatch", "deny"), settingstest.EmptySources())
	for tool, denied := range map[string]bool{"task": true, "command": false} {
		result, err := gate.Evaluate(context.Background(), hitl.ProposedAction{Invocation: hitl.ActionInvocation{Tool: tool}})
		testutil.FailErr(t, "evaluate", err)
		if result.Denied != denied {
			t.Errorf("%s: %+v", tool, result)
		}
	}
}

// A new rule cannot name a retired tool. One that is stored can be saved again.
func TestNewRuleForARetiredToolIsRefused(t *testing.T) {
	for _, name := range toolcontract.RetiredNames() {
		rules := []settings.ApprovalRule{{Category: settings.ApprovalCategoryTool, Pattern: name, Effect: settings.ApprovalEffectDeny}}
		empty, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
		testutil.FailErr(t, "open approval store", err)
		var refusal *settings.RetiredRuleError
		if err := empty.PutGlobal(settings.ApprovalConfig{Rules: rules}); !errors.As(err, &refusal) || refusal.Tool != name {
			t.Errorf("new approval rule for %s: %v", name, err)
		}
		testutil.FailErr(t, "save a stored rule for "+name, approvalStoreWithRule(t, name, "deny").PutGlobal(settings.ApprovalConfig{Rules: rules}))

		reviews := settings.ReviewConfig{ReviewPaths: []settings.ContentReviewRule{{Path: "**", Tool: name}}}
		path := filepath.Join(t.TempDir(), "review.yaml")
		store, err := settings.NewReviewStoreAt(path)
		testutil.FailErr(t, "open review store", err)
		if err := store.PutGlobal(reviews); !errors.As(err, &refusal) || refusal.Tool != name {
			t.Errorf("new review rule for %s: %v", name, err)
		}
		testutil.FailErr(t, "store released review rule", os.WriteFile(path, []byte("review_paths:\n  - path: '**'\n    tool: "+name+"\n"), 0o600))
		store, err = settings.NewReviewStoreAt(path)
		testutil.FailErr(t, "open stored review rules", err)
		testutil.FailErr(t, "save a stored review rule for "+name, store.PutGlobal(reviews))
	}
}
