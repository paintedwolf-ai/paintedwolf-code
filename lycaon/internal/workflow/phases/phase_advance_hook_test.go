package phases_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/vocabulary"
	workflow "github.com/lycaon/lycaon/internal/workflow"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowpersistence "github.com/lycaon/lycaon/internal/workflow/persistence"
	workflowphases "github.com/lycaon/lycaon/internal/workflow/phases"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/internal/workflow/workflowtest"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestTryAutoAdvanceInvokesPhaseAdvancedHook(t *testing.T) {
	sqlDB := testdbfixture.Open(t, "auto-advance-hook.db")

	store := store.NewSQL(sqlDB)
	hookManifest := workflowdef.FinalizeManifest(workflowdef.Manifest{
		ID:       "hook-test",
		Version:  "1.0.0",
		Controls: workflowdef.ManifestControls{PhaseAdvance: workflowdef.PhaseAdvanceHost},
		PhaseDefs: []workflowdef.PhaseDef{
			{ID: "stub", CompleteWhen: vocabulary.CompleteWhenGatesSatisfied, Gates: []string{"plan_stub_valid"}, Next: "done"},
			{ID: "done"},
		},
	})
	manifestReg := workflowdef.NewRegistry(map[string]workflowdef.Manifest{
		workflowdef.ManifestKey(hookManifest.ID, hookManifest.Version): hookManifest,
	})
	wfStore := workflowpersistence.New(sqlDB)
	mgr := workflow.NewManager(wfStore, store, manifestReg, nil)
	dir := t.TempDir()
	workflowtest.WireBlueprintDeps(mgr, dir)

	ctx := context.Background()

	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, dir)

	sess, err := store.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session in store", err)
	run, err := mgr.Starts.StartHuman(ctx, sess.ID, api.StartWorkflowRunRequest{WorkflowID: "hook-test", WorkflowVersion: "1.0.0"})
	testutil.FailErr(t, "mgr.StartHuman failed", err)
	if run.CurrentPhase != "stub" {
		t.Fatalf("phase = %q want stub", run.CurrentPhase)
	}

	var hooked bool
	mgr.Children.EnsurePhaseWork = func(_ context.Context, r *api.WorkflowRun, req workflow.PhaseWorkRequest) (workflow.WakeOutcome, error) {
		if !req.NudgeCoordinator || r == nil {
			return workflow.WakeOutcomeHeld, nil
		}
		if r.SessionID != sess.ID || r.ID != run.ID {
			t.Fatalf("hook session=%q run=%q", r.SessionID, r.ID)
		}
		if r.CurrentPhase != "done" {
			t.Fatalf("phase %q want done", r.CurrentPhase)
		}
		hooked = true
		return workflow.WakeOutcomeWoken, nil
	}

	vars, err := wfStore.Runs.GetScaffoldVars(ctx, run.ID)
	testutil.FailErr(t, "wfStore.Runs.GetScaffoldVars failed", err)
	vars = runstate.SetGateSatisfied(vars, "plan_stub_valid", true)
	if err := wfStore.State.UpdateVars(ctx, run, sess.WorkspacePath, vars); err != nil {
		testutil.FailErr(t, "wfStore.State.UpdateVars failed", err)
	}

	if _, err := mgr.Phases.TryAutoAdvance(ctx, run.ID); err != nil {
		testutil.FailErr(t, "mgr.Phases.TryAutoAdvance failed", err)
	}
	if !hooked {
		t.Fatal("expected OnPhaseAutoAdvanced hook")
	}
	updated, err := mgr.Store.Runs.Get(ctx, run.ID)
	testutil.FailErr(t, "mgr.Get failed", err)
	if updated.CurrentPhase != "done" {
		t.Fatalf("phase = %q", updated.CurrentPhase)
	}
}

type failOnceChildStarts struct {
	runstate.StartsRepository
	remaining atomic.Int32
	err       error
}

func (f *failOnceChildStarts) StartChild(ctx context.Context, parent, child *api.WorkflowRun, mutation runstate.ChildStartMutation) error {
	if f.remaining.Add(-1) >= 0 {
		return f.err
	}
	return f.StartsRepository.StartChild(ctx, parent, child, mutation)
}

func newChildInvokeManifestFixture(t *testing.T, dbName string) (*workflow.RunManager, *runstate.Repository, *api.Session, *failOnceChildStarts) {
	t.Helper()
	sqlDB := testdbfixture.Open(t, dbName)
	sessStore := store.NewSQL(sqlDB)
	childManifest := workflowdef.FinalizeManifest(workflowdef.Manifest{
		ID:       "sub-work",
		Version:  "1.0.0",
		Controls: workflowdef.ManifestControls{PhaseAdvance: workflowdef.PhaseAdvanceHost},
		PhaseDefs: []workflowdef.PhaseDef{
			{ID: "work", CompleteWhen: vocabulary.CompleteWhenGatesSatisfied, Gates: []string{"plan_stub_valid"}, Next: "done"},
			{ID: "done", Terminal: true},
		},
	})
	parentManifest := workflowdef.FinalizeManifest(workflowdef.Manifest{
		ID:       "parent-flow",
		Version:  "1.0.0",
		Controls: workflowdef.ManifestControls{PhaseAdvance: workflowdef.PhaseAdvanceHost},
		PhaseDefs: []workflowdef.PhaseDef{
			{
				ID:           "plan",
				CompleteWhen: vocabulary.CompleteWhenGatesSatisfied,
				Gates:        []string{"plan_stub_valid"},
				Next:         "delegate",
				Transitions:  []workflowdef.PhaseTransitionDef{{ID: "go-delegate", To: "delegate", Actors: []string{string(workflowdef.TransitionActorHuman)}}},
			},
			{
				ID:             "delegate",
				CompleteWhen:   vocabulary.CompleteWhenGatesSatisfied,
				Gates:          []string{"child_run_complete"},
				InvokeWorkflow: &workflowdef.InvokeWorkflowSpec{WorkflowID: "sub-work", Version: "1.0.0", Blueprint: workflowdef.ChildBlueprintNone},
				InvokeTrigger:  workflowdef.InvokeTriggerPhaseEnter,
				Next:           "done",
			},
			{ID: "done", Terminal: true},
		},
	})
	manifestReg := workflowdef.NewRegistry(map[string]workflowdef.Manifest{
		workflowdef.ManifestKey(childManifest.ID, childManifest.Version):   childManifest,
		workflowdef.ManifestKey(parentManifest.ID, parentManifest.Version): parentManifest,
	})
	wfStore := workflowpersistence.New(sqlDB)
	mgr := workflow.NewManager(wfStore, sessStore, manifestReg, nil)
	dir := t.TempDir()
	workflowtest.WireBlueprintDeps(mgr, dir)
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, dir)
	sess, err := sessStore.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	failStarts := &failOnceChildStarts{StartsRepository: mgr.Children.Starts, err: errors.New("transient start child failure")}
	mgr.Children.Starts = failStarts
	return mgr, wfStore, sess, failStarts
}

func TestFireTransitionPublishesPhaseAdvancedWhenEntryStepsFail(t *testing.T) {
	for _, tc := range []struct {
		name      string
		failHook  bool
		failChild bool
	}{
		{name: "phase_enter_hook_fails", failHook: true},
		{name: "invoke_child_fails", failChild: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			mgr, _, sess, failStarts := newChildInvokeManifestFixture(t, "fire-"+tc.name+".db")
			run, err := mgr.Starts.StartHuman(ctx, sess.ID, api.StartWorkflowRunRequest{WorkflowID: "parent-flow", WorkflowVersion: "1.0.0"})
			testutil.FailErr(t, "StartHuman", err)

			var ensured, nudged int
			mgr.Children.EnsurePhaseWork = func(_ context.Context, r *api.WorkflowRun, req workflow.PhaseWorkRequest) (workflow.WakeOutcome, error) {
				if r != nil && r.CurrentPhase == "delegate" {
					ensured++
					if req.NudgeCoordinator {
						nudged++
					}
				}
				return workflow.WakeOutcomeHeld, nil
			}
			if tc.failHook {
				// Prevent child start from pausing parent so phase work runs on the running parent.
				failStarts.remaining.Store(1)
				mgr.Phases.PhaseEnterHook = func(context.Context, *workflowphases.RunContext, workflowdef.PhaseDef) error {
					return errors.New("transient entry hook failure")
				}
			}
			if tc.failChild {
				failStarts.remaining.Store(1)
			}

			_, err = mgr.Phases.FireTransition(ctx, run.ID, "go-delegate", workflowdef.TransitionActorHuman)
			if err == nil {
				t.Fatal("expected FireTransition to return entry error")
			}
			if ensured != 1 || nudged != 0 {
				t.Fatalf("EnsurePhaseWork on failed phase_enter child = (ensured=%d, nudged=%d), want (1, 0)", ensured, nudged)
			}
		})
	}
}

func TestFailedInvokeChildPublishesAndRecoversOnRetryAndRestart(t *testing.T) {
	ctx := t.Context()
	mgr, wfStore, sess, failStarts := newChildInvokeManifestFixture(t, "invoke-retry.db")
	run, err := mgr.Starts.StartHuman(ctx, sess.ID, api.StartWorkflowRunRequest{WorkflowID: "parent-flow", WorkflowVersion: "1.0.0"})
	testutil.FailErr(t, "StartHuman", err)

	var ensured, parentNudged, childNudged int
	mgr.Children.EnsurePhaseWork = func(_ context.Context, r *api.WorkflowRun, req workflow.PhaseWorkRequest) (workflow.WakeOutcome, error) {
		if r != nil && r.CurrentPhase == "delegate" {
			ensured++
			if req.NudgeCoordinator {
				parentNudged++
			}
		}
		if r != nil && r.WorkflowID == "sub-work" && req.NudgeCoordinator {
			childNudged++
		}
		return workflow.WakeOutcomeWoken, nil
	}
	failStarts.remaining.Store(1)

	vars, err := wfStore.Runs.GetScaffoldVars(ctx, run.ID)
	testutil.FailErr(t, "GetScaffoldVars", err)
	vars = runstate.SetGateSatisfied(vars, "plan_stub_valid", true)
	testutil.FailErr(t, "UpdateVars", wfStore.State.UpdateVars(ctx, run, sess.WorkspacePath, vars))

	if _, err := mgr.Phases.TryAutoAdvance(ctx, run.ID); err == nil {
		t.Fatal("expected first TryAutoAdvance to return InvokeChild error")
	}
	if ensured != 1 || parentNudged != 0 {
		t.Fatalf("EnsurePhaseWork on failed phase_enter child = (ensured=%d, parentNudged=%d), want (1, 0)", ensured, parentNudged)
	}
	afterFail, err := mgr.Store.Runs.Get(ctx, run.ID)
	testutil.FailErr(t, "Get run after failed invoke", err)
	if afterFail.CurrentPhase != "delegate" || afterFail.Status != api.WorkflowRunStatusRunning {
		t.Fatalf("run after failed invoke = (%q, %q), want (delegate, running)", afterFail.CurrentPhase, afterFail.Status)
	}

	// Next TryAutoAdvance retries ReconcileRun and starts the child workflow.
	retried, err := mgr.Phases.TryAutoAdvance(ctx, run.ID)
	testutil.FailErr(t, "retry TryAutoAdvance", err)
	if retried.Status != api.WorkflowRunStatusPausedOnChild {
		t.Fatalf("retried parent status = %q, want paused_on_child", retried.Status)
	}
	if parentNudged != 0 || childNudged != 1 {
		t.Fatalf("after child retry handoff nudges = (parent=%d, child=%d), want (0, 1)", parentNudged, childNudged)
	}
	child, err := mgr.Store.Runs.LatestChildByParentRunID(ctx, run.ID)
	testutil.FailErr(t, "LatestChildByParentRunID", err)
	if child == nil || child.WorkflowID != "sub-work" || child.Status != api.WorkflowRunStatusRunning {
		t.Fatalf("child = %+v, want running sub-work", child)
	}

	// Boot recovery also starts a pending phase_enter child for a running parent.
	mgr2, wfStore2, sess2, failStarts2 := newChildInvokeManifestFixture(t, "invoke-boot-recover.db")
	run2, err := mgr2.Starts.StartHuman(ctx, sess2.ID, api.StartWorkflowRunRequest{WorkflowID: "parent-flow", WorkflowVersion: "1.0.0"})
	testutil.FailErr(t, "StartHuman run2", err)
	failStarts2.remaining.Store(1)
	vars2, err := wfStore2.Runs.GetScaffoldVars(ctx, run2.ID)
	testutil.FailErr(t, "GetScaffoldVars run2", err)
	vars2 = runstate.SetGateSatisfied(vars2, "plan_stub_valid", true)
	testutil.FailErr(t, "UpdateVars run2", wfStore2.State.UpdateVars(ctx, run2, sess2.WorkspacePath, vars2))
	if _, err := mgr2.Phases.TryAutoAdvance(ctx, run2.ID); err == nil {
		t.Fatal("expected run2 TryAutoAdvance to return InvokeChild error")
	}
	testutil.FailErr(t, "RecoverOpenRuns", mgr2.Children.RecoverOpenRuns(ctx))
	recovered, err := mgr2.Store.Runs.Get(ctx, run2.ID)
	testutil.FailErr(t, "Get recovered run2", err)
	if recovered.Status != api.WorkflowRunStatusPausedOnChild {
		t.Fatalf("recovered run2 status = %q, want paused_on_child", recovered.Status)
	}
}
