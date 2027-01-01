package workflow

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowphases "github.com/lycaon/lycaon/internal/workflow/phases"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestFireTransitionStartsChildBeforePublishAndDespiteEnterHookError(t *testing.T) {
	ctx := t.Context()
	parentManifest := workflowdef.Manifest{
		ID:      "parent-fire-child",
		Version: "1.0.0",
		Name:    "Parent Fire Child",
		Phases:  []string{"draft", "execute", "done"},
		PhaseDefs: []workflowdef.PhaseDef{
			{
				ID:            "draft",
				ActivityLabel: "Draft",
				Transitions: []workflowdef.PhaseTransitionDef{
					{ID: "go_execute", To: "execute", Actors: []string{workflowdef.TransitionActorCoordinator}},
				},
			},
			{
				ID:            "execute",
				ActivityLabel: "Execute",
				InvokeWorkflow: &workflowdef.InvokeWorkflowSpec{
					WorkflowID: "child-x", Version: "1.0.0", Blueprint: workflowdef.ChildBlueprintNone,
				},
				InvokeTrigger: workflowdef.InvokeTriggerPhaseEnter,
				CompleteWhen:  "gates_satisfied",
				Gates:         []string{"child_run_complete"},
				Next:          "done",
			},
			{ID: "done", ActivityLabel: "Done", Terminal: true},
		},
	}
	f := newChildBindingFixture(t, parentManifest, simpleChildManifest("child-x"))

	parent, err := f.mgr.Starts.StartHuman(ctx, f.sess.ID, api.StartWorkflowRunRequest{
		WorkflowID: "parent-fire-child", WorkflowVersion: "1.0.0", Request: "fire",
	})
	testutil.FailErr(t, "start parent", err)

	var announcedRunning bool
	f.mgr.Children.EnsurePhaseWork = func(_ context.Context, r *api.WorkflowRun, req PhaseWorkRequest) (WakeOutcome, error) {
		if req.NudgeCoordinator && r != nil && r.ID == parent.ID {
			announcedRunning = true
		}
		return WakeOutcomeWoken, nil
	}
	hookErr := errors.New("phase enter hook failed")
	f.mgr.Phases.PhaseEnterHook = func(_ context.Context, rc *workflowphases.RunContext, _ workflowdef.PhaseDef) error {
		if rc.Phase == "execute" {
			return hookErr
		}
		return nil
	}

	_, err = f.mgr.Phases.FireTransition(ctx, parent.ID, "go_execute", workflowdef.TransitionActorCoordinator)
	if !errors.Is(err, hookErr) {
		t.Fatalf("FireTransition err = %v, want %v", err, hookErr)
	}
	if announcedRunning {
		t.Fatal("OnPhaseAutoAdvanced fired for parent before child start paused it")
	}
	child, err := f.wfStore.Runs.LatestChildByParentRunID(ctx, parent.ID)
	testutil.FailErr(t, "get child", err)
	if child == nil || child.Status != api.WorkflowRunStatusRunning {
		t.Fatalf("child = %+v, want running child started despite enter hook error", child)
	}
}

func TestRepeatCancelCatchesUpCleanupAndReconcilesParent(t *testing.T) {
	ctx := t.Context()
	parentManifest := plainChildParentManifest("parent-repeat-cancel", "Parent Repeat Cancel", "child-x")
	f := newChildBindingFixture(t, parentManifest, simpleChildManifest("child-x"))

	parent, err := f.mgr.Starts.StartHuman(ctx, f.sess.ID, api.StartWorkflowRunRequest{
		WorkflowID: "parent-repeat-cancel", WorkflowVersion: "1.0.0", Request: "repeat cancel",
	})
	testutil.FailErr(t, "start parent", err)
	child, err := f.wfStore.Runs.LatestChildByParentRunID(ctx, parent.ID)
	testutil.FailErr(t, "get child", err)

	// Cancel the child directly without reconciling its parent to simulate a
	// crash between commit and parent reconciliation.
	_, err = f.mgr.Controls.CancelRun(ctx, child.ID, 0, "first cancel", false)
	testutil.FailErr(t, "CancelRun child", err)
	stuckParent, err := f.wfStore.Runs.Get(ctx, parent.ID)
	testutil.FailErr(t, "reload stuck parent", err)
	if stuckParent.Status != api.WorkflowRunStatusPausedOnChild {
		t.Fatalf("parent status before repeat cancel = %q, want paused_on_child", stuckParent.Status)
	}

	// Repeating Cancel on the already-canceled child must reconcile the parent.
	_, err = f.mgr.Controls.Cancel(ctx, child.ID, "repeat cancel")
	testutil.FailErr(t, "repeat Cancel child", err)
	reloadedParent, err := f.wfStore.Runs.Get(ctx, parent.ID)
	testutil.FailErr(t, "reload parent after repeat cancel", err)
	if reloadedParent.Status != api.WorkflowRunStatusRunning {
		t.Fatalf("parent status after repeat cancel = %q, want running", reloadedParent.Status)
	}

	// Repeating Cancel on an already-canceled root run succeeds and converges cleanup.
	_, err = f.mgr.Controls.Cancel(ctx, parent.ID, "cancel root")
	testutil.FailErr(t, "cancel root", err)
	_, err = f.mgr.Controls.Cancel(ctx, parent.ID, "repeat cancel root")
	testutil.FailErr(t, "repeat cancel root", err)

	// Canceling a completed run still returns NotRunnableError.
	doneParent, err := f.mgr.Starts.StartHuman(ctx, f.sess.ID, api.StartWorkflowRunRequest{
		WorkflowID: "child-x", WorkflowVersion: "1.0.0", Request: "complete then cancel",
	})
	testutil.FailErr(t, "start complete run", err)
	_, err = f.mgr.Phases.Advance(ctx, doneParent.ID)
	testutil.FailErr(t, "advance to complete", err)
	_, err = f.mgr.Controls.Cancel(ctx, doneParent.ID, "cancel completed")
	var notRunnable *runstate.NotRunnableError
	if !errors.As(err, &notRunnable) {
		t.Fatalf("Cancel completed err = %v, want NotRunnableError", err)
	}
}

func TestReconcilePausedOnChildMissingBindingOrChildHoldsRun(t *testing.T) {
	ctx := t.Context()

	t.Run("missing_binding", func(t *testing.T) {
		parentManifest := plainChildParentManifest("parent-missing-binding", "Parent Missing Binding", "child-x")
		f := newChildBindingFixture(t, parentManifest, simpleChildManifest("child-x"))
		parent, err := f.mgr.Starts.StartHuman(ctx, f.sess.ID, api.StartWorkflowRunRequest{
			WorkflowID: "parent-missing-binding", WorkflowVersion: "1.0.0", Request: "missing binding",
		})
		testutil.FailErr(t, "start parent", err)

		// Clear child_run.id while parent remains paused_on_child.
		_, err = f.db.ExecContext(ctx, `UPDATE workflow_runs SET vars_json = '{}' WHERE id = ?`, parent.ID)
		testutil.FailErr(t, "clear scaffold vars", err)

		if _, err := f.mgr.Children.ReconcileRun(ctx, parent.ID); err == nil {
			t.Fatal("ReconcileRun on paused_on_child without child_run.id = nil, want error")
		}
		testutil.FailErr(t, "RecoverOpenRuns", f.mgr.Children.RecoverOpenRuns(ctx))
		got, err := f.wfStore.Runs.Get(ctx, parent.ID)
		testutil.FailErr(t, "reload parent", err)
		if got.Status != api.WorkflowRunStatusPaused || got.PauseReason != PauseReasonRecoveryHeld {
			t.Fatalf("parent = (%q, %q), want (paused, %q)", got.Status, got.PauseReason, PauseReasonRecoveryHeld)
		}
	})

	t.Run("missing_child_row", func(t *testing.T) {
		parentManifest := plainChildParentManifest("parent-missing-child", "Parent Missing Child", "child-x")
		f := newChildBindingFixture(t, parentManifest, simpleChildManifest("child-x"))
		parent, err := f.mgr.Starts.StartHuman(ctx, f.sess.ID, api.StartWorkflowRunRequest{
			WorkflowID: "parent-missing-child", WorkflowVersion: "1.0.0", Request: "missing child",
		})
		testutil.FailErr(t, "start parent", err)

		_, err = f.db.ExecContext(ctx, `UPDATE workflow_runs SET vars_json = '{"child_run":{"id":"no-such-child"}}' WHERE id = ?`, parent.ID)
		testutil.FailErr(t, "point at missing child", err)

		if _, err := f.mgr.Children.ReconcileRun(ctx, parent.ID); !errors.Is(err, runstate.ErrNotFound) {
			t.Fatalf("ReconcileRun on missing child err = %v, want ErrNotFound", err)
		}
		testutil.FailErr(t, "RecoverOpenRuns", f.mgr.Children.RecoverOpenRuns(ctx))
		got, err := f.wfStore.Runs.Get(ctx, parent.ID)
		testutil.FailErr(t, "reload parent", err)
		if got.Status != api.WorkflowRunStatusPaused || got.PauseReason != PauseReasonRecoveryHeld {
			t.Fatalf("parent = (%q, %q), want (paused, %q)", got.Status, got.PauseReason, PauseReasonRecoveryHeld)
		}
	})
}

func TestFireTransitionSamePhaseAnnouncesAndRunsEnterHook(t *testing.T) {
	ctx := t.Context()
	manifest := workflowdef.Manifest{
		ID:      "chosen-same-phase",
		Version: "1.0.0",
		Name:    "Chosen Same Phase",
		Phases:  []string{"loop", "done"},
		PhaseDefs: []workflowdef.PhaseDef{
			{
				ID:            "loop",
				ActivityLabel: "Loop",
				Transitions: []workflowdef.PhaseTransitionDef{
					{ID: "retry", To: "loop", Actors: []string{workflowdef.TransitionActorCoordinator}},
				},
				Next: "done",
			},
			{ID: "done", ActivityLabel: "Done", Terminal: true},
		},
	}
	f := newChildBindingFixture(t, manifest)

	run, err := f.mgr.Starts.StartHuman(ctx, f.sess.ID, api.StartWorkflowRunRequest{
		WorkflowID: "chosen-same-phase", WorkflowVersion: "1.0.0", Request: "same phase",
	})
	testutil.FailErr(t, "start run", err)

	var enterCalls, reenterCalls, announced int
	f.mgr.Phases.PhaseEnterHook = func(_ context.Context, rc *workflowphases.RunContext, _ workflowdef.PhaseDef) error {
		if rc.Phase == "loop" {
			enterCalls++
		}
		return nil
	}
	f.mgr.Phases.PhaseReenterHook = func(_ context.Context, _ *workflowphases.RunContext, _ workflowdef.PhaseDef) {
		reenterCalls++
	}
	f.mgr.Children.EnsurePhaseWork = func(_ context.Context, r *api.WorkflowRun, req PhaseWorkRequest) (WakeOutcome, error) {
		if req.NudgeCoordinator && r != nil && r.CurrentPhase == "loop" {
			announced++
		}
		return WakeOutcomeWoken, nil
	}

	_, err = f.mgr.Phases.FireTransition(ctx, run.ID, "retry", workflowdef.TransitionActorCoordinator)
	testutil.FailErr(t, "FireTransition same phase", err)
	if enterCalls != 1 {
		t.Fatalf("PhaseEnterHook calls = %d, want 1", enterCalls)
	}
	if reenterCalls != 0 {
		t.Fatalf("PhaseReenterHook calls = %d, want 0", reenterCalls)
	}
	if announced != 1 {
		t.Fatalf("OnPhaseAutoAdvanced calls = %d, want 1", announced)
	}
}

func TestReconcileForgetsWokenOnTerminalRun(t *testing.T) {
	ctx := t.Context()
	f := newChildBindingFixture(t, simpleChildManifest("child-x"))
	run, err := f.mgr.Starts.StartHuman(ctx, f.sess.ID, api.StartWorkflowRunRequest{
		WorkflowID: "child-x", WorkflowVersion: "1.0.0", Request: "forget gates",
	})
	testutil.FailErr(t, "start run", err)
	f.mgr.Children.woken.claim(run.ID, run.Revision)

	_, err = f.mgr.Phases.Advance(ctx, run.ID)
	testutil.FailErr(t, "advance to complete", err)

	f.mgr.Children.woken.mu.Lock()
	_, wokenPresent := f.mgr.Children.woken.entry[run.ID]
	f.mgr.Children.woken.mu.Unlock()
	if wokenPresent {
		t.Fatalf("woken still holds entry for completed run %q", run.ID)
	}
}
