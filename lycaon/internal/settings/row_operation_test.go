package settings

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
)

// judgedRows are the declared row operations that a rule can be about.
func judgedRows(t *testing.T) (actions []hitl.ProposedAction) {
	t.Helper()
	for _, relation := range recordrelations.All() {
		if relation.Write == nil {
			continue
		}
		for _, op := range relation.Write.Operations {
			if op.Approval.Unjudged != "" {
				continue
			}
			action := hitl.ProposedAction{Invocation: hitl.ActionInvocation{
				Tool: op.ID, Args: map[string]any{"row": "one"},
				Row: &hitl.RowOperation{Tier: op.Approval.Tier, Title: op.Approval.Title, Text: op.Approval.Title, ReleasedTools: op.ReleasedTools},
			}}
			action.Scope.SessionID, action.Scope.ProjectID = "chat", "project"
			actions = append(actions, action)
		}
	}
	return actions
}

// Every declared row operation is asked about through the gate by a rule for its
// lasting name and by one for each released tool that it stands for. A chat's
// answer about that name, or about the tool whose call the row is, holds for the
// row, and an answer about one operation never holds for another.
func TestRulesAndAnswersReachEveryRowOperation(t *testing.T) {
	rows := judgedRows(t)
	if len(rows) == 0 {
		t.Fatal("no row operation is judged")
	}
	for _, action := range rows {
		id := action.Invocation.Tool
		for _, name := range append([]string{id}, action.Invocation.Row.ReleasedTools...) {
			for _, effect := range []ApprovalEffect{ApprovalEffectAsk, ApprovalEffectDeny} {
				store, err := NewApprovalStoreAt(filepath.Join(t.TempDir(), "global.yaml"))
				testutil.FailErr(t, "create policy store", err)
				testutil.FailErr(t, "set the rule", store.PutGlobal(ApprovalConfig{Rules: []ApprovalRule{{Category: ApprovalCategoryTool, Pattern: name, Effect: effect}}}))
				result, err := NewRuleApprovalGate(store, nil).Evaluate(t.Context(), action)
				testutil.FailErr(t, "judge the row", err)
				if result.Denied != (effect == ApprovalEffectDeny) || !result.Denied && result.Allowed {
					t.Errorf("%s under %s for %s: %+v", id, effect, name, result)
				}
			}
		}
		for _, other := range rows {
			answer := hitl.ApprovalGrant{
				Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: "chat", ProjectID: "project", GrantedAt: time.Now(),
				Predicate: hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategory(ApprovalCategoryTool), Pattern: other.Invocation.Tool},
			}
			if got, want := grantMatchesAction(answer, action), other.Invocation.Tool == id; got != want {
				t.Errorf("an answer about %s holds for %s: %t", other.Invocation.Tool, id, got)
			}
			if tool := other.Invocation.Row.StandsFor(); tool != "" {
				answer.Predicate.Pattern = tool
				if got, want := grantMatchesAction(answer, action), tool == action.Invocation.Row.StandsFor(); got != want {
					t.Errorf("an answer about %s holds for %s: %t", tool, id, got)
				}
			}
		}
		for _, tool := range action.Invocation.Row.ReleasedTools {
			if coverage := coverageForRule(GrantPredicateForAction(action)); strings.Contains(coverage, tool) || strings.Contains(coverage, id) {
				t.Errorf("the offer for %s speaks of %q", id, coverage)
			}
		}
	}
}
