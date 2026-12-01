package promptloop

import (
	"github.com/lycaon/lycaon/pkg/api"
	"testing"
)

func TestRecoveryTargetRequiresCurrentHumanOrProvenPath(t *testing.T) {
	human := api.Message{Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "Build tic tac toe in src/game.py in the project with alt.word.py."}
	plan := func(target string) string {
		return "Operation: [" + target + "] Implement the board model.\nCheck: Verify the initial board."
	}
	for _, item := range []struct {
		target string
		want   bool
	}{{"tic tac toe", true}, {"src/game.py", true}, {"it", false}, {"game", false}, {"game.py", false}, {"word.py", false}, {"in the", false}, {"in src/game", false}, {"a missing target", false}} {
		if got := groundedRecoveryPlan(plan(item.target), []api.Message{human}); got != item.want {
			t.Errorf("%q grounded=%v", item.target, got)
		}
	}
	r := &api.ToolResult{Tool: "read", ToolCallID: "one", ToolArgs: map[string]any{"path": "actual.py"}, Invocation: &api.InvocationReceipt{ID: "receipt", Tool: "read", ToolCallID: "one", Invoked: true, Status: api.InvocationStatusCompleted}}
	rows := []api.Message{human, {Role: api.MessageRoleTool, Content: "arbitrary detector output", ToolResult: r}}
	if !groundedRecoveryPlan(plan("actual.py"), rows) || groundedRecoveryPlan(plan("detector output"), rows) {
		t.Fatal("untrusted text replaced the structured target")
	}
	r.Invocation.Status = api.InvocationStatusRejected
	if groundedRecoveryPlan(plan("actual.py"), rows) {
		t.Fatal("rejected path accepted")
	}
}

func TestStockPlannerOperationGrounding(t *testing.T) {
	history := []api.Message{{Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "Use the requested tool to print cedar-check for the sample.txt check. Report what the tool printed."}}
	for _, sample := range []struct {
		body  string
		valid bool
	}{
		{"Operation: [Use the requested tool to print cedar-check for the sample.txt check.]\nCheck: Output of the `cedar-check` command.", true},
		{"Operation: Print cedar-check once with Python.\nCheck: Read the printed value.", true},
		{"Operation: Write a completely unrelated file.\nCheck: Read the new file.", false},
		{"Operation: Drop missing.sample.txt in place.\nCheck: Read the new file.", false},
	} {
		if groundedRecoveryPlan(sample.body, history) != sample.valid {
			t.Errorf("unexpected grounding for %q", sample.body)
		}
	}
}
