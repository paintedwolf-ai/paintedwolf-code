package inputs_test

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowinputs "github.com/lycaon/lycaon/internal/workflow/inputs"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestPendingFeedbackFromVarsIncludesChoice(t *testing.T) {
	mgr, _, _, _ := testManagerWithRegistry(t)
	mgr.Resolver.Overlay = workflowdef.NewRegistry(map[string]workflowdef.Manifest{
		"ask-user-host@1.0.0": askUserTestManifest(),
	})
	ctx := context.Background()
	run, err := startRun(ctx, mgr, "sess-1", "ask-user-host", "1.0.0")
	testutil.FailErr(t, "startRun", err)

	handle, err := mgr.Asks.RequestUserInput(ctx, "sess-1", workflowinputs.UserInputRequest{
		Prompt:       "Pick a color",
		ResponseType: api.FeedbackResponseSingleChoice,
		Options:      []string{"red", "green"},
	})
	testutil.FailErr(t, "RequestUserInput", err)

	vars, err := mgr.Store.Runs.GetScaffoldVars(ctx, run.ID)
	testutil.FailErr(t, "GetScaffoldVars", err)
	pf, ok := runstate.PendingFeedbackFromVars(vars)
	if !ok || pf.PhaseID != handle.PhaseID || pf.Prompt != "Pick a color" {
		t.Fatalf("runstate.PendingFeedbackFromVars = %+v ok=%v", pf, ok)
	}
	// Response type selects the answer endpoint; options define the available choices.
	if pf.ResponseType != api.FeedbackResponseSingleChoice {
		t.Fatalf("response_type = %q want single_choice", pf.ResponseType)
	}
	if len(pf.Options) != 2 || pf.Options[0] != "red" || pf.Options[1] != "green" {
		t.Fatalf("options = %v want [red green]", pf.Options)
	}
	ui, err := mgr.Presentation.ComputeRunUI(ctx, run)
	testutil.FailErr(t, "ComputeRunUI", err)
	if ui == nil || ui.PendingFeedback == nil || ui.PendingFeedback.PhaseID != handle.PhaseID {
		t.Fatalf("run UI pending_feedback = %+v", ui)
	}
	if ui.PendingFeedback.ResponseType != api.FeedbackResponseSingleChoice || len(ui.PendingFeedback.Options) != 2 {
		t.Fatalf("run UI pending_feedback missing choice meta: %+v", ui.PendingFeedback)
	}
}
func TestPendingFeedbackFromVarsTextResponseType(t *testing.T) {
	mgr, _, _, _ := testManagerWithRegistry(t)
	mgr.Resolver.Overlay = workflowdef.NewRegistry(map[string]workflowdef.Manifest{
		"ask-user-host@1.0.0": askUserTestManifest(),
	})
	ctx := context.Background()
	run, err := startRun(ctx, mgr, "sess-1", "ask-user-host", "1.0.0")
	testutil.FailErr(t, "startRun", err)

	handle, err := mgr.Asks.RequestUserInput(ctx, "sess-1", workflowinputs.UserInputRequest{
		Prompt:       "Describe the goal",
		ResponseType: api.FeedbackResponseText,
	})
	testutil.FailErr(t, "RequestUserInput", err)

	vars, err := mgr.Store.Runs.GetScaffoldVars(ctx, run.ID)
	testutil.FailErr(t, "GetScaffoldVars", err)
	pf, ok := runstate.PendingFeedbackFromVars(vars)
	if !ok || pf.PhaseID != handle.PhaseID {
		t.Fatalf("runstate.PendingFeedbackFromVars = %+v ok=%v", pf, ok)
	}
	if pf.ResponseType != api.FeedbackResponseText || len(pf.Options) != 0 {
		t.Fatalf("text ask projection = %+v want response_type=text, no options", pf)
	}
}

func TestPendingFeedbackProjectsDeclaredDecisionOptionsAndCardinality(t *testing.T) {
	mgr, _, _, _ := testManagerWithRegistry(t)
	manifest := workflowdef.FinalizeManifest(workflowdef.Manifest{
		ID: "decision-proj", Version: "1.0.0",
		PhaseDefs: []workflowdef.PhaseDef{
			{
				ID: "pick-multi", ActivityLabel: "Picking options",
				Next: "pick-single",
				OnEnter: workflowdef.PhaseOnEnter{
					RequestUserFeedback: &workflowdef.UserFeedbackPrompt{
						Prompt:       "Select targets",
						ResponseType: api.FeedbackResponseMultiChoice,
						Options:      []string{"linux", "macos", "windows"},
						AllowOther:   true,
					},
				},
			},
			{
				ID: "pick-single", ActivityLabel: "Choosing mode",
				OnEnter: workflowdef.PhaseOnEnter{
					RequestUserFeedback: &workflowdef.UserFeedbackPrompt{
						Prompt:       "Choose one mode",
						ResponseType: api.FeedbackResponseSingleChoice,
						Options:      []string{"fast", "thorough"},
						AllowOther:   false,
					},
				},
			},
		},
	})
	mgr.Resolver.Overlay = workflowdef.NewRegistry(map[string]workflowdef.Manifest{
		"decision-proj@1.0.0": manifest,
	})
	ctx := context.Background()
	run, err := startRun(ctx, mgr, "sess-1", "decision-proj", "1.0.0")
	testutil.FailErr(t, "startRun", err)

	// 1. Direct PendingFeedbackFromVars preserves options stored by SetDecisionPending.
	vars := runstate.SetDecisionPending(map[string]any{}, "pick-single", "Choose one mode", []string{"fast", "thorough"})
	pf, ok := runstate.PendingFeedbackFromVars(vars)
	if !ok || pf.PhaseID != "pick-single" || len(pf.Options) != 2 || pf.Options[0] != "fast" || pf.Options[1] != "thorough" {
		t.Fatalf("PendingFeedbackFromVars(user_decision) = %+v ok=%v", pf, ok)
	}

	// 2. ComputeRunUI projects multi_choice cardinality, effective options, and allow_other
	// even without a transcript announcement.
	_, err = mgr.Vars.Stamp(ctx, run.ID, func(_ context.Context, _ *api.WorkflowRun, cur map[string]any) (map[string]any, bool, error) {
		return runstate.SetDecisionPending(cur, "pick-multi", "Select targets", []string{"linux", "macos", "windows"}), true, nil
	})
	testutil.FailErr(t, "stamp pick-multi", err)
	ui, err := mgr.Presentation.ComputeRunUI(ctx, run)
	testutil.FailErr(t, "ComputeRunUI pick-multi", err)
	if ui == nil || ui.PendingFeedback == nil {
		t.Fatalf("expected ui.PendingFeedback for pick-multi, got %+v", ui)
	}
	if ui.PendingFeedback.ResponseType != api.FeedbackResponseMultiChoice || !ui.PendingFeedback.AllowOther {
		t.Fatalf("pick-multi projection = %+v want multi_choice allow_other=true", ui.PendingFeedback)
	}
	if len(ui.PendingFeedback.Options) != 3 || ui.PendingFeedback.Options[0] != "linux" || ui.PendingFeedback.Options[2] != "windows" {
		t.Fatalf("pick-multi options = %v want [linux macos windows]", ui.PendingFeedback.Options)
	}

	// 3. Existing stored run whose user_decision vars omit options still projects declared options and allow_other=false.
	_, err = mgr.Vars.Stamp(ctx, run.ID, func(_ context.Context, _ *api.WorkflowRun, cur map[string]any) (map[string]any, bool, error) {
		next := runstate.CloneAskVars(cur)
		next["user_decision"] = map[string]any{
			"pick-single": map[string]any{
				"prompt":  "Choose one mode",
				"pending": true,
			},
		}
		return next, true, nil
	})
	testutil.FailErr(t, "stamp legacy pick-single", err)
	uiLegacy, err := mgr.Presentation.ComputeRunUI(ctx, run)
	testutil.FailErr(t, "ComputeRunUI legacy pick-single", err)
	if uiLegacy == nil || uiLegacy.PendingFeedback == nil {
		t.Fatalf("expected ui.PendingFeedback for legacy pick-single, got %+v", uiLegacy)
	}
	if uiLegacy.PendingFeedback.ResponseType != api.FeedbackResponseSingleChoice || uiLegacy.PendingFeedback.AllowOther {
		t.Fatalf("legacy pick-single projection = %+v want single_choice allow_other=false", uiLegacy.PendingFeedback)
	}
	if len(uiLegacy.PendingFeedback.Options) != 2 || uiLegacy.PendingFeedback.Options[0] != "fast" || uiLegacy.PendingFeedback.Options[1] != "thorough" {
		t.Fatalf("legacy pick-single options = %v want [fast thorough]", uiLegacy.PendingFeedback.Options)
	}
}

func TestResolvePendingFeedbackStopsOnMissingPhase(t *testing.T) {
	mgr, _, _, _ := testManagerWithRegistry(t)
	manifest := askUserTestManifest()
	mgr.Resolver.Overlay = workflowdef.NewRegistry(map[string]workflowdef.Manifest{
		"ask-user-host@1.0.0": manifest,
	})
	ctx := context.Background()
	run, err := startRun(ctx, mgr, "sess-1", "ask-user-host", "1.0.0")
	testutil.FailErr(t, "startRun", err)

	_, err = mgr.Vars.Stamp(ctx, run.ID, func(_ context.Context, _ *api.WorkflowRun, vars map[string]any) (map[string]any, bool, error) {
		vars["user_decision"] = map[string]any{
			"choice": map[string]any{"pending": true, "prompt": "Pick a color"},
		}
		return vars, true, nil
	})
	testutil.FailErr(t, "stamp pending decision", err)

	// A pending decision whose key is not in the current phase's intake is ignored.
	testutil.FailErr(t, "TryResolveUserFeedback ignores unowned key", mgr.Feedback.TryResolveUserFeedback(ctx, "sess-1", "reply-msg-1", "person-1", "red"))

	withoutPhases := manifest
	withoutPhases.Phases = nil
	withoutPhases.PhaseDefs = nil
	mgr.Feedback.Resolver.Runs = nil
	mgr.Feedback.Resolver.Overlay = workflowdef.NewRegistry(map[string]workflowdef.Manifest{
		"ask-user-host@1.0.0": withoutPhases,
	})

	err = mgr.Feedback.TryResolveUserFeedback(ctx, "sess-1", "reply-msg-2", "person-1", "red")
	var missing *workflowdef.PhaseMissingError
	if !errors.As(err, &missing) {
		t.Fatalf("TryResolveUserFeedback error = %v, want PhaseMissingError", err)
	}
}
