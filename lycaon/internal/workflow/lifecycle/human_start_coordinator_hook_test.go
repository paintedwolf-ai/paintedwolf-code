package lifecycle_test

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workflow"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestHumanWorkflowStartInvokesPhaseAutoAdvancedHook(t *testing.T) {
	mgr, sessionID, _, _ := testWorkflowManager(t)
	ctx := context.Background()

	var hooked bool
	var newPhase string
	mgr.Children.EnsurePhaseWork = func(_ context.Context, run *api.WorkflowRun, req workflow.PhaseWorkRequest) (workflow.WakeOutcome, error) {
		if !req.NudgeCoordinator {
			return workflow.WakeOutcomeHeld, nil
		}
		if run.SessionID != sessionID {
			t.Fatalf("session_id = %q", run.SessionID)
		}
		newPhase = run.CurrentPhase
		hooked = true
		return workflow.WakeOutcomeWoken, nil
	}

	_, err := mgr.Starts.StartHuman(ctx, sessionID, api.StartWorkflowRunRequest{
		WorkflowID:      "plan",
		WorkflowVersion: "1.0.1",
		Request:         "test request",
	})
	testutil.FailErr(t, "mgr.StartHuman failed", err)
	if !hooked {
		t.Fatal("expected EnsurePhaseWork nudge on human workflow start")
	}
	if newPhase != "research" {
		t.Fatalf("phase = %q, want research", newPhase)
	}
}

func TestRejectedCoordinatorWorkflowStartDoesNotInvokePhaseAutoAdvancedHook(t *testing.T) {
	mgr, sessionID, _, _ := testWorkflowManager(t)
	ctx := context.Background()

	hooked := false
	mgr.Children.EnsurePhaseWork = func(_ context.Context, _ *api.WorkflowRun, req workflow.PhaseWorkRequest) (workflow.WakeOutcome, error) {
		if req.NudgeCoordinator {
			hooked = true
		}
		return workflow.WakeOutcomeWoken, nil
	}

	_, err := mgr.Starts.Start(ctx, sessionID, api.StartWorkflowRunRequest{
		WorkflowID:      "plan",
		WorkflowVersion: "1.0.1",
	})
	if !errors.Is(err, runstate.ErrWorkflowStartRequiresHumanApproval) {
		t.Fatalf("Start error = %v, want runstate.ErrWorkflowStartRequiresHumanApproval", err)
	}
	if hooked {
		t.Fatal("rejected coordinator start should not schedule phase-advanced loop wake")
	}
}
