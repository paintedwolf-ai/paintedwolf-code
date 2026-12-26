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
