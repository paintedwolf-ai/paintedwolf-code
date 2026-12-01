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
