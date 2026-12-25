package toolexecution_test

import (
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
)

// The real gate owns reviewed-reason coverage; the supplied detection is a
// structured producer fact, not a simulated gate verdict or an OS-boundary claim.
type reviewDetectionSource struct{ matches []hitl.DetectionMatch }

func (s reviewDetectionSource) ActionMatches(action hitl.ProposedAction, _ gate.Posture) []hitl.ActionDetection {
	var out []hitl.ActionDetection
	for _, match := range s.matches {
		detection := hitl.ActionDetection{DetectionMatch: match}
		for i := range action.Invocation.Files {
			detection.Files = append(detection.Files, i)
		}
		out = append(out, detection)
	}
	return out
}

// An approval holds for the rules and the files it named. The severity of a rule
// it named never decides whether another one is asked.
func TestAnAnsweredRuleNeverHidesAnother(t *testing.T) {
	stageApprovals(t, settings.ApprovalEffectAsk)
	root := t.TempDir()
	rule := func(id, level string) hitl.DetectionMatch {
		return hitl.DetectionMatch{PackID: "fixture", RuleID: id, RuleTitle: id, Level: level, Local: true, Tagged: true}
	}
	severe, equal, mild := rule("severe", "critical"), rule("equal", "critical"), rule("mild", "high")
	first := hitl.NativePathTarget{Path: filepath.Join(root, "first"), Write: true}
	second := hitl.NativePathTarget{Path: filepath.Join(root, "second"), Write: true}
	type step struct {
		rules []hitl.DetectionMatch
		files []hitl.NativePathTarget
	}
	for _, tc := range []struct {
		name            string
		approved, later step
		asks            bool
	}{
		{"same rule and file", step{[]hitl.DetectionMatch{severe}, []hitl.NativePathTarget{first}}, step{[]hitl.DetectionMatch{severe}, []hitl.NativePathTarget{first}}, false},
		{"milder rule comes up", step{[]hitl.DetectionMatch{severe}, []hitl.NativePathTarget{first}}, step{[]hitl.DetectionMatch{severe, mild}, []hitl.NativePathTarget{first}}, true},
		{"equal rule comes up", step{[]hitl.DetectionMatch{severe}, []hitl.NativePathTarget{first}}, step{[]hitl.DetectionMatch{severe, equal}, []hitl.NativePathTarget{first}}, true},
		{"one of two named rules remains", step{[]hitl.DetectionMatch{severe, mild}, []hitl.NativePathTarget{first}}, step{[]hitl.DetectionMatch{mild}, []hitl.NativePathTarget{first}}, false},
		{"same rule on another file", step{[]hitl.DetectionMatch{severe}, []hitl.NativePathTarget{first}}, step{[]hitl.DetectionMatch{severe}, []hitl.NativePathTarget{second}}, true},
		{"another name in the project", step{[]hitl.DetectionMatch{severe}, []hitl.NativePathTarget{{Path: "saved", Write: true}}}, step{[]hitl.DetectionMatch{severe}, []hitl.NativePathTarget{{Path: "notes.txt", Write: true}}}, true},
		{"one of two named files remains", step{[]hitl.DetectionMatch{severe}, []hitl.NativePathTarget{first, second}}, step{[]hitl.DetectionMatch{severe}, []hitl.NativePathTarget{second}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "global.yaml"))
			testutil.FailErr(t, "create review policy store", err)
			var matches []hitl.DetectionMatch
			sources := settingstest.EmptySources()
			sources.Detections = func() settings.DetectionSource { return reviewDetectionSource{matches: matches} }
			approvals := settings.NewRuleApprovalGate(store, sources)
			args := map[string]any{"command": "printf fixture"}
			req := confine.Request{Roots: []string{root}}
			call := tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: "task", ToolCallID: "call"}, Invocation: tools.Invocation{ID: "child"}, Effects: tools.InvocationEffects{CanonicalArgs: args}}
			evaluate := func(s step) (hitl.ProposedAction, *hitl.ApprovalResult) {
				t.Helper()
				matches = s.rules
				action := hitl.ProposedAction{
					Scope:      hitl.ActionScope{SessionID: "task", ProjectDir: root},
					Invocation: hitl.ActionInvocation{Tool: "command", Args: args, ActionID: call.EffectActionID(), NativePathTargets: s.files, CurrentActionReview: call.CurrentActionReview(args, req)},
					Execution:  hitl.ActionExecution{Contained: hitl.Contained{FSJailed: true, Egress: hitl.ContainedEgressProxy}},
				}
				if call.CurrentActionReview(args, req) != nil {
					action.Invocation.CurrentActionReview.ActionKey = hitl.ActionKeyForCurrentReview(action)
				}
				result, err := approvals.Evaluate(t.Context(), action)
				testutil.FailErr(t, "evaluate the action", err)
				return action, result
			}
			action, result := evaluate(tc.approved)
			if !result.Required() || len(result.Detections) != len(tc.approved.rules) {
				t.Fatalf("the approval must name every rule: %+v", result)
			}
			call.RecordCurrentActionReview(args, req, action, result)
			if _, result = evaluate(tc.later); result.Required() != tc.asks {
				t.Fatalf("asked again = %t, want %t: %+v", result.Required(), tc.asks, result)
			}
		})
	}
}
