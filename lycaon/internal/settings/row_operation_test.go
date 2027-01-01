package settings

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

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
// lasting name and by one for each released tool that it stands for. The chat's
// answer holds for what the rule is about: that one operation, or every one that
// stands for the tool. It holds for nothing else, and its card names each act.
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
				rules := NewRuleApprovalGate(store, emptySources())
				result, err := rules.Evaluate(t.Context(), action)
				testutil.FailErr(t, "judge the row", err)
				if result.Denied != (effect == ApprovalEffectDeny) || !result.Denied && !result.Required() {
					t.Errorf("%s under %s for %s: %+v", id, effect, name, result)
					continue
				}
				if result.Denied {
					continue
				}
				offers, err := rules.GrantOffers(action, result)
				testutil.FailErr(t, "offer answers", err)
				chat := slices.IndexFunc(offers, func(offer hitl.ApprovalGrantOffer) bool {
					return offer.Scope == hitl.ApprovalGrantScopeChat && offer.Rung == hitl.ApprovalRungChat
				})
				if chat < 0 {
					t.Errorf("%s under a rule for %s offers no answer for the chat: %+v", id, name, offers)
					continue
				}
				for _, other := range rows {
					covered := other.Invocation.Tool == id || name != id && slices.Contains(other.Invocation.Row.ReleasedTools, name)
					if got := grantMatchesAction(offers[chat].Grant, other); got != covered {
						t.Errorf("an answer about %s, asked by a rule for %s, holds for %s: %t", id, name, other.Invocation.Tool, got)
					}
					if named := strings.Contains(offers[chat].Coverage, other.Invocation.Row.Title); named != covered {
						t.Errorf("the card for %s, asked by a rule for %s, names %q: %t in %q", id, name, other.Invocation.Row.Title, named, offers[chat].Coverage)
					}
				}
			}
		}
	}
}
