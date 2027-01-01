package settings

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// With the sandbox switched off a program can pass a rule that denies, so it is
// asked about also with approvals turned off. The host holds the rule for its
// own commands, which are not asked about for it.
func TestAProgramWithoutASandboxAsksAboutRulesThatDoNotHold(t *testing.T) {
	neverAsk := true
	approvals := ladderGate(t)
	testutil.FailErr(t, "turn approvals off", approvals.store.PutGlobal(ApprovalConfig{Posture: gate.PostureBalanced, NeverAsk: &neverAsk}))
	for _, tc := range []struct {
		name   string
		rules  []string
		stages []toolcontract.ExecutionStage
		asks   bool
	}{
		{"no rule", nil, nil, false},
		{"program", []string{"notes.txt"}, nil, true},
		{"own command", []string{"notes.txt"}, []toolcontract.ExecutionStage{{Argv: []string{"cat", "open.txt"}}}, false},
	} {
		result, err := approvals.Evaluate(t.Context(), hitl.ProposedAction{
			Invocation: hitl.ActionInvocation{Tool: "command", Args: map[string]any{"command": "example-operation"}, BoundStages: tc.stages},
			Scope:      hitl.ActionScope{SessionID: "chat", ProjectID: "project"},
			Execution:  hitl.ActionExecution{Contained: hitl.Contained{UnheldPathRules: tc.rules}},
		})
		testutil.FailErr(t, "evaluate "+tc.name, err)
		if result.Required() != tc.asks {
			t.Errorf("%s: asks %t, want %t", tc.name, result.Required(), tc.asks)
		}
	}
}

// A new path rule must name a place. One that was saved earlier still loads.
func TestAPathRuleThatNamesNoPlaceIsRefusedWhenItIsNew(t *testing.T) {
	rule := ApprovalRule{Category: ApprovalCategoryPath, Pattern: "/", Effect: ApprovalEffectDeny}
	if ValidatePolicyRules([]ApprovalRule{rule}) == nil {
		t.Error("the rule was accepted")
	}
	path := filepath.Join(t.TempDir(), "approvals.yaml")
	testutil.FailErr(t, "write the saved rule", os.WriteFile(path, []byte("rules:\n  - {category: path, pattern: /, effect: deny}\n"), 0o600))
	store, err := NewApprovalStoreAt(path)
	testutil.FailErr(t, "load the saved rule", err)
	held := NewRuleApprovalGate(store, Sources{}).(*RuleApprovalGate).PathRules(t.Context(), hitl.ActionScope{ProjectDir: t.TempDir()})
	if len(held) != 1 || held[0].Named != "/" {
		t.Errorf("the saved rule became %+v", held)
	}
}
