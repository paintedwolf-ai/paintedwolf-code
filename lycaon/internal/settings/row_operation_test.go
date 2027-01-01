package settings

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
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
				covers := func(other hitl.ProposedAction) bool {
					return other.Invocation.Tool == id || name != id && slices.Contains(other.Invocation.Row.ReleasedTools, name)
				}
				// Two operations can be the same act in words.
				acts := map[string]bool{}
				for _, other := range rows {
					acts[other.Invocation.Row.Title] = acts[other.Invocation.Row.Title] || covers(other)
				}
				for _, other := range rows {
					covered := covers(other)
					if got := grantMatchesAction(offers[chat].Grant, other); got != covered {
						t.Errorf("an answer about %s, asked by a rule for %s, holds for %s: %t", id, name, other.Invocation.Tool, got)
					}
					if named := strings.Contains(offers[chat].Coverage, "“"+other.Invocation.Row.Title+"”"); named != acts[other.Invocation.Row.Title] {
						t.Errorf("the card for %s, asked by a rule for %s, names %q: %t in %q", id, name, other.Invocation.Row.Title, named, offers[chat].Coverage)
					}
				}
			}
		}
	}
}

// Nothing of a row that is judged is missing from the card that approves it: not
// its act, its words, a file, or what a mistaken yes leads to. This holds for
// every declared operation, alone and next to another in one commit, and whether
// a rule about the act or the place of a file asks.
func TestEveryRowIsStatedOnTheCardThatApprovesIt(t *testing.T) {
	outside, project := t.TempDir(), t.TempDir()
	const gateSentence = "What the question itself warns of."
	review := func(action hitl.ProposedAction, name string, byFile bool) *hitl.PreparedApproval {
		t.Helper()
		row := *action.Invocation.Row
		row.Text, row.IfWrong = "The words of "+name+".", "What a wrong "+name+" leads to."
		row.Files = []hitl.NativePathTarget{{Path: filepath.Join(outside, name)}, {Path: filepath.Join(project, name), Write: true}}
		action.Invocation.Args = map[string]any{"row": name}
		action.Invocation.Row, action.Invocation.NativePathTargets = &row, row.Files
		action.Invocation.Files = []string{row.Files[0].Path, row.Files[1].Path}
		action.Scope.ProjectDir = project
		config := ApprovalConfig{Posture: gate.PostureBalanced}
		if !byFile {
			config.Posture = gate.PostureLight
			config.Rules = []ApprovalRule{{Category: ApprovalCategoryTool, Pattern: action.Invocation.Tool, Effect: ApprovalEffectAsk}}
		}
		store, err := NewApprovalStoreAt(filepath.Join(t.TempDir(), "global.yaml"))
		testutil.FailErr(t, "create policy store", err)
		testutil.FailErr(t, "set the policy", store.PutGlobal(config))
		rules := NewRuleApprovalGate(store, emptySources())
		result, err := rules.Evaluate(t.Context(), action)
		testutil.FailErr(t, "judge the row", err)
		if !result.Required() {
			t.Fatalf("%s, by file %t, is not asked about: %+v", name, byFile, result)
		}
		offers, err := rules.GrantOffers(action, result)
		testutil.FailErr(t, "offer answers", err)
		request := hitl.CheckpointRequest{
			SessionID: "chat", ProjectID: "project", ToolCallID: "call", Kind: api.CheckpointKindToolApproval, Title: row.Title,
			ProposedAction: &action, Decision: result.Decision, GrantOffers: offers, ApprovalMatches: result.MatchedRules,
			Explanation: &hitl.ApprovalExplanation{What: "What changes.", IfWrong: gateSentence},
		}
		request.ApprovalPlan, err = hitl.CompileCheckpointApprovalPlan(request)
		testutil.FailErr(t, "compile the card", err)
		return &hitl.PreparedApproval{Request: request}
	}
	rows := judgedRows(t)
	for i, first := range rows {
		second := rows[(i+1)%len(rows)]
		for _, asked := range [][]bool{{false}, {true}, {false, false}, {false, true}, {true, false}, {true, true}} {
			t.Run(fmt.Sprintf("%s/by file %v", first.Invocation.Tool, asked), func(t *testing.T) {
				var reviews []*hitl.PreparedApproval
				for n, byFile := range asked {
					reviews = append(reviews, review([]hitl.ProposedAction{first, second}[n], fmt.Sprintf("row%d", n), byFile))
				}
				joined, plan, _, err := hitl.ComposeRowApprovals("call", reviews)
				testutil.FailErr(t, "join the rows on one card", err)
				var targets []string
				for _, target := range plan.Subject.Targets {
					targets = append(targets, target.Label)
				}
				act, subject := plan.Presentation.Tool, strings.Join(targets, "\n")
				for _, one := range reviews {
					row := one.Request.ProposedAction.Invocation.Row
					if !strings.Contains(act, row.Title) || !strings.Contains(subject, row.Text) || strings.Count(plan.Presentation.IfWrong, row.IfWrong) != 1 {
						t.Errorf("the card leaves out a part of %+v: act %q, subject %q, if wrong %q", row, act, subject, plan.Presentation.IfWrong)
					}
					for _, file := range row.Files {
						if !strings.Contains(subject, file.Path) {
							t.Errorf("the card leaves out %q: %q", file.Path, subject)
						}
					}
					if ClassifyTier(joined) < ClassifyTier(*one.Request.ProposedAction) {
						t.Errorf("the joined change is easier to undo than %+v", row)
					}
				}
				last := reviews[len(reviews)-1].Request.ProposedAction.Invocation.Row
				before := hitl.GrantKey(joined)
				last.Files[1].Path += ".other"
				if changed, _, _, err := hitl.ComposeRowApprovals("call", reviews); err != nil || hitl.GrantKey(changed) == before {
					t.Errorf("an answer about one file counts for another: %v", err)
				}
			})
		}
	}
}
