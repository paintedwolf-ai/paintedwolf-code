package settings_test

import (
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

func TestNativeCommandRulesFollowReachedArgv(t *testing.T) {
	for _, effect := range []settings.ApprovalEffect{settings.ApprovalEffectAsk, settings.ApprovalEffectDeny} {
		t.Run(string(effect), func(t *testing.T) {
			stageBundledApprovals(t, []settings.ApprovalRule{{
				Category: settings.ApprovalCategoryCommand, Pattern: "sort -o*", Effect: effect,
			}})
			store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "global.yaml"))
			testutil.FailErr(t, "create approval store", err)
			approval := settings.NewRuleApprovalGate(store, settingstest.EmptySources())
			action := hitl.ProposedAction{Invocation: hitl.ActionInvocation{
				Tool: "sort", Args: map[string]any{"command": "echo harmless"},
				BoundStages: []toolcontract.ExecutionStage{{
					Argv: []string{"sort", "-o", "sorted.txt", "data.txt"}, Pipeline: toolcontract.PipelinePosition{Before: "echo harmless"},
				}},
			}}
			result, err := approval.Evaluate(t.Context(), action)
			testutil.FailErr(t, "evaluate native rule", err)
			if result.Denied != (effect == settings.ApprovalEffectDeny) || !result.Denied && !result.Required() {
				t.Fatalf("native %s rule was missed: %+v", effect, result)
			}
			if len(result.MatchedRules) != 1 || result.MatchedRules[0].Command != "sort -o sorted.txt data.txt" {
				t.Fatalf("native rule citation = %+v", result.MatchedRules)
			}
			action.Invocation.BoundStages[0].Argv = []string{"sort", "data.txt"}
			action.Invocation.BoundStages[0].Pipeline.Before = "sort -o sorted.txt data.txt"
			action.Invocation.Args["command"] = "sort -o sorted.txt data.txt"
			result, err = approval.Evaluate(t.Context(), action)
			testutil.FailErr(t, "evaluate unmatched argv", err)
			if len(result.MatchedRules) != 0 {
				t.Fatalf("display or arguments supplied command authority: %+v", result.MatchedRules)
			}
		})
	}
}

// A rule saved for the verify tool judges the commands of a check, and no other
// command of the same program.
func TestRulesForVerifyJudgeTheCommandsOfACheck(t *testing.T) {
	for _, effect := range []settings.ApprovalEffect{settings.ApprovalEffectAsk, settings.ApprovalEffectDeny} {
		t.Run(string(effect), func(t *testing.T) {
			stageBundledApprovals(t, []settings.ApprovalRule{{
				Category: settings.ApprovalCategoryTool, Pattern: "verify", Effect: effect,
			}})
			store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "global.yaml"))
			testutil.FailErr(t, "create approval store", err)
			approval := settings.NewRuleApprovalGate(store, settingstest.EmptySources())
			child := hitl.ProposedAction{Invocation: hitl.ActionInvocation{
				Tool: "go", ActionEntry: hitl.ActionEntry{EntryTool: "command", Check: true},
				BoundStages: []toolcontract.ExecutionStage{{Argv: []string{"go", "mod", "init", "example.com/x"}}},
			}}
			result, err := approval.Evaluate(t.Context(), child)
			testutil.FailErr(t, "evaluate check command", err)
			if result.Denied != (effect == settings.ApprovalEffectDeny) || !result.Denied && !result.Required() {
				t.Fatalf("verify %s rule was missed: %+v", effect, result)
			}
			child.Invocation.Check = false
			result, err = approval.Evaluate(t.Context(), child)
			testutil.FailErr(t, "evaluate other command", err)
			if result.Denied || len(result.MatchedRules) != 0 {
				t.Fatalf("a verify rule judged a command outside the check: %+v", result)
			}
		})
	}
}

// A stored rule for any name of an operation judges the operation under every
// other name it runs under.
func TestToolRulesReachEveryNameOfAnOperation(t *testing.T) {
	operations, err := toolcontract.CommandOperations()
	testutil.FailErr(t, "list command operations", err)
	for _, retired := range operations {
		names, err := toolcontract.OperationNames(retired)
		testutil.FailErr(t, "names of "+retired, err)
		stageBundledApprovals(t, []settings.ApprovalRule{{Category: settings.ApprovalCategoryTool, Pattern: retired, Effect: settings.ApprovalEffectDeny}})
		store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "global.yaml"))
		testutil.FailErr(t, "create approval store", err)
		approval := settings.NewRuleApprovalGate(store, settingstest.EmptySources())
		forms, _ := toolcontract.RetiredCommandForms(retired)
		for _, name := range append(names, forms...) {
			result, err := approval.Evaluate(t.Context(), hitl.ProposedAction{Invocation: hitl.ActionInvocation{Tool: name}})
			testutil.FailErr(t, "evaluate "+name, err)
			if !result.Denied {
				t.Errorf("a rule on %s missed %s", retired, name)
			}
		}
	}
}

func TestNativeRuleSpecificityFollowsTheBoundForm(t *testing.T) {
	for _, exact := range []string{"kill", "command_stop", "process_signal", "command"} {
		for _, first := range []bool{false, true} {
			rules := []settings.ApprovalRule{
				{Category: settings.ApprovalCategoryTool, Pattern: exact, Effect: settings.ApprovalEffectAsk},
				{Category: settings.ApprovalCategoryTool, Pattern: "*", Effect: settings.ApprovalEffectAsk},
			}
			if !first {
				rules[0], rules[1] = rules[1], rules[0]
			}
			stageBundledApprovals(t, rules)
			store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "global.yaml"))
			testutil.FailErr(t, "create approval store", err)
			approval := settings.NewRuleApprovalGate(store, settingstest.EmptySources())
			for _, form := range []string{"kill", "pkill"} {
				action := hitl.ProposedAction{Invocation: hitl.ActionInvocation{
					Tool: "process_signal", NativeCommand: form, ActionEntry: hitl.ActionEntry{EntryTool: "command"},
				}}
				result, err := approval.Evaluate(t.Context(), action)
				testutil.FailErr(t, "evaluate process rule", err)
				want := exact
				if exact == "kill" && form == "pkill" {
					want = "*"
				}
				if !result.Required() || len(result.MatchedRules) != 1 || result.MatchedRules[0].Pattern != want {
					t.Errorf("%s under %+v matched %+v, want %s", form, rules, result.MatchedRules, want)
				}
			}
		}
	}
}

// A rule about a program's stage is cited over one that also covers the
// command that ran it, however either is written.
func TestStageRuleOutranksARuleAboutItsEntry(t *testing.T) {
	action := hitl.ProposedAction{Invocation: hitl.ActionInvocation{Tool: "delete", NativeCommand: "rm", ActionEntry: hitl.ActionEntry{EntryTool: "command"}}}
	for _, stage := range []string{"rm", "delete", "del*"} {
		for _, entry := range []string{"command", "comm*", "*"} {
			stageBundledApprovals(t, []settings.ApprovalRule{
				{Category: settings.ApprovalCategoryTool, Pattern: entry, Effect: settings.ApprovalEffectAsk},
				{Category: settings.ApprovalCategoryTool, Pattern: stage, Effect: settings.ApprovalEffectAsk},
			})
			store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "global.yaml"))
			testutil.FailErr(t, "create approval store", err)
			result, err := settings.NewRuleApprovalGate(store, settingstest.EmptySources()).Evaluate(t.Context(), action)
			testutil.FailErr(t, "evaluate stage", err)
			if len(result.MatchedRules) != 1 || result.MatchedRules[0].Pattern != stage {
				t.Errorf("%s and %s matched %+v", stage, entry, result.MatchedRules)
			}
		}
	}
}
