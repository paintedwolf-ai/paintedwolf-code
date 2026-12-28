package workflow

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/testutil"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowlifecycle "github.com/lycaon/lycaon/internal/workflow/lifecycle"
	workflowphases "github.com/lycaon/lycaon/internal/workflow/phases"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

type failOnceWorkerReport struct {
	failed  atomic.Bool
	reports atomic.Int32
	err     error
}

func (f *failOnceWorkerReport) CancelWorkersByRunID(context.Context, string, string) error {
	return nil
}
func (f *failOnceWorkerReport) SettleWorkerCancellationsByRunID(context.Context, string, string) error {
	return nil
}
func (f *failOnceWorkerReport) WithdrawPlannedWorkersByRunID(context.Context, string) error {
	return nil
}
func (f *failOnceWorkerReport) ReportWorkersHeldByPause(context.Context, string, string) error {
	if f.failed.CompareAndSwap(false, true) {
		return f.err
	}
	f.reports.Add(1)
	return nil
}

// TestCommandRepeatsReconcileAfterFollowUpFailure verifies one shared rule for
// every workflow command repeat (with expected_revision): recognize the repeat
// before comparing revision, reconcile any failed follow-up once, reject a
// different request at the old revision, and do nothing on a repeat after full
// success.
func TestCommandRepeatsReconcileAfterFollowUpFailure(t *testing.T) {
	transientErr := errors.New("transient follow-up failure")
	t.Run("approve_plan", func(t *testing.T) { testRepeatApprovePlan(t, transientErr) })
	t.Run("replay_start", func(t *testing.T) { testRepeatStart(t, transientErr) })
	t.Run("advance", func(t *testing.T) { testRepeatAdvance(t, transientErr) })
	t.Run("fire_transition", func(t *testing.T) { testRepeatFireTransition(t, transientErr) })
	t.Run("cancel_child_with_expected_revision", func(t *testing.T) { testRepeatCancelChild(t, transientErr) })
	t.Run("cancel_root_with_expected_revision", func(t *testing.T) { testRepeatCancelRoot(t) })
	t.Run("pause", func(t *testing.T) { testRepeatPause(t, transientErr) })
	t.Run("resume", func(t *testing.T) { testRepeatResume(t, transientErr) })
	t.Run("fail", func(t *testing.T) { testRepeatFail(t, transientErr) })
}

func testRepeatApprovePlan(t *testing.T, transientErr error) {
	t.Helper()
	mgr, repositories, blueprintMgr, projectDir := testManagerWithRegistry(t)
	ctx := workflowCaller(t, repositories)
	run, err := mgr.Starts.StartHuman(ctx, "sess-1", api.StartWorkflowRunRequest{
		WorkflowID: "plan", WorkflowVersion: "1.0.1", Request: "test request",
	})
	testutil.FailErr(t, "StartHuman", err)
	run = completePlanIntakeT(ctx, t, mgr, run)
	run, err = completePlanResearchAtDepthNone(ctx, mgr, run)
	testutil.FailErr(t, "completePlanResearchAtDepthNone", err)
	seedValidPlanContent(t, blueprintMgr, run.BlueprintPath)
	run, err = advancePlanThroughExpand(ctx, mgr, run)
	testutil.FailErr(t, "advancePlanThroughExpand", err)
	run, err = completePlanReviewAtDepthNone(ctx, mgr, run)
	testutil.FailErr(t, "completePlanReviewAtDepthNone", err)
	current, err := mgr.Store.Runs.Get(ctx, run.ID)
	testutil.FailErr(t, "reload approve run", err)
	reviewed, err := blueprintMgr.Get(ctx, run.ProjectID, run.BlueprintPath)
	testutil.FailErr(t, "get reviewed blueprint", err)
	digest := workflowdef.HashBlueprintContent(reviewed.Content)

	var failOnce atomic.Bool
	failOnce.Store(true)
	var wakes atomic.Int32
	origRuns := mgr.Children.Runs
	mgr.Children.Runs = &failOnceGetVarsRepo{RunsRepository: origRuns, fail: &failOnce, err: transientErr}
	mgr.Children.EnsurePhaseWork = func(_ context.Context, _ *api.WorkflowRun, req PhaseWorkRequest) (WakeOutcome, error) {
		if req.NudgeCoordinator {
			wakes.Add(1)
			return WakeOutcomeWoken, nil
		}
		return WakeOutcomeHeld, nil
	}

	if _, err := mgr.Approvals.ApprovePlan(ctx, run.ProjectID, run.BlueprintPath, projectDir, run.ID, current.Revision, digest); !errors.Is(err, transientErr) {
		t.Fatalf("first ApprovePlan err = %v, want %v", err, transientErr)
	}
	stuck, err := mgr.Store.Runs.Get(ctx, run.ID)
	testutil.FailErr(t, "reload stuck run", err)
	if stuck.CurrentPhase != "approve" {
		t.Fatalf("expected run still on approve after failed follow-up, got %q", stuck.CurrentPhase)
	}

	advanced, err := mgr.Approvals.ApprovePlan(ctx, run.ProjectID, run.BlueprintPath, projectDir, run.ID, current.Revision, digest)
	testutil.FailErr(t, "repeat ApprovePlan recovers", err)
	if advanced.CurrentPhase == "approve" {
		t.Fatal("repeat ApprovePlan did not advance past approve")
	}
	wakesAfterRecovery := wakes.Load()
	if wakesAfterRecovery != 1 {
		t.Fatalf("wakes after repeat ApprovePlan = %d, want 1", wakesAfterRecovery)
	}

	again, err := mgr.Approvals.ApprovePlan(ctx, run.ProjectID, run.BlueprintPath, projectDir, run.ID, current.Revision, digest)
	testutil.FailErr(t, "second repeat ApprovePlan", err)
	if again.Revision != advanced.Revision || wakes.Load() != wakesAfterRecovery {
		t.Fatalf("second repeat changed rev (%d->%d) or wakes (%d->%d)", advanced.Revision, again.Revision, wakesAfterRecovery, wakes.Load())
	}
}

func testRepeatStart(t *testing.T, transientErr error) {
	t.Helper()
	manifest := workflowdef.Manifest{
		ID: "repeat-start", Version: "1.0.0", Name: "Repeat Start",
		Phases:   []string{"work", "done"},
		Controls: workflowdef.ManifestControls{},
		PhaseDefs: []workflowdef.PhaseDef{
			{ID: "work", ActivityLabel: "Work", Next: "done"},
			{ID: "done", ActivityLabel: "Done", Terminal: true},
		},
	}
	f := newChildBindingFixture(t, manifest)
	ctx := t.Context()

	var failOnce atomic.Bool
	failOnce.Store(true)
	var wakes atomic.Int32
	f.mgr.Children.EnsurePhaseWork = func(_ context.Context, _ *api.WorkflowRun, req PhaseWorkRequest) (WakeOutcome, error) {
		if failOnce.Swap(false) {
			return WakeOutcomeError, transientErr
		}
		if req.NudgeCoordinator {
			wakes.Add(1)
			return WakeOutcomeWoken, nil
		}
		return WakeOutcomeHeld, nil
	}

	req := api.StartWorkflowRunRequest{
		OperationID: uuid.NewString(), WorkflowID: manifest.ID, WorkflowVersion: manifest.Version, Request: "go",
	}
	if _, err := f.mgr.Starts.StartHuman(ctx, f.sess.ID, req); !errors.Is(err, transientErr) {
		t.Fatalf("first StartHuman err = %v, want %v", err, transientErr)
	}
	if wakes.Load() != 0 {
		t.Fatalf("wakes after failed start = %d, want 0", wakes.Load())
	}

	replayed, err := f.mgr.Starts.StartHuman(ctx, f.sess.ID, req)
	testutil.FailErr(t, "repeat StartHuman reconciles", err)
	if replayed == nil || replayed.Status != api.WorkflowRunStatusRunning {
		t.Fatalf("replayed start = %+v", replayed)
	}
	if wakes.Load() != 1 {
		t.Fatalf("wakes after repeat StartHuman = %d, want 1", wakes.Load())
	}

	again, err := f.mgr.Starts.StartHuman(ctx, f.sess.ID, req)
	testutil.FailErr(t, "second repeat StartHuman", err)
	if again.Revision != replayed.Revision || wakes.Load() != 1 {
		t.Fatalf("second repeat changed state or wakes: rev=%d/%d wakes=%d", again.Revision, replayed.Revision, wakes.Load())
	}
}

func testRepeatAdvance(t *testing.T, transientErr error) {
	t.Helper()
	manifest := workflowdef.Manifest{
		ID: "repeat-advance", Version: "1.0.0", Name: "Repeat Advance",
		Phases:   []string{"first", "second", "done"},
		Controls: workflowdef.ManifestControls{},
		PhaseDefs: []workflowdef.PhaseDef{
			{ID: "first", ActivityLabel: "First", Next: "second"},
			{ID: "second", ActivityLabel: "Second", Next: "done"},
			{ID: "done", ActivityLabel: "Done", Terminal: true},
		},
	}
	f := newChildBindingFixture(t, manifest)
	ctx := t.Context()
	run, err := f.mgr.Starts.StartHuman(ctx, f.sess.ID, api.StartWorkflowRunRequest{
		WorkflowID: manifest.ID, WorkflowVersion: manifest.Version, Request: "go",
	})
	testutil.FailErr(t, "StartHuman", err)

	var failOnce atomic.Bool
	failOnce.Store(true)
	var wakes atomic.Int32
	f.mgr.Children.EnsurePhaseWork = func(_ context.Context, _ *api.WorkflowRun, req PhaseWorkRequest) (WakeOutcome, error) {
		if failOnce.Swap(false) {
			return WakeOutcomeError, transientErr
		}
		if req.NudgeCoordinator {
			wakes.Add(1)
			return WakeOutcomeWoken, nil
		}
		return WakeOutcomeHeld, nil
	}

	cmdCtx := runstate.WithExpectedRevision(ctx, run.Revision)
	if _, err := f.mgr.Phases.Advance(cmdCtx, run.ID); !errors.Is(err, transientErr) {
		t.Fatalf("first Advance err = %v, want %v", err, transientErr)
	}
	if wakes.Load() != 0 {
		t.Fatalf("wakes after failed Advance = %d, want 0", wakes.Load())
	}

	// Different command at the old revision must stay a revision conflict.
	if _, err := f.mgr.Controls.Pause(cmdCtx, run.ID, "other"); !errors.Is(err, runstate.ErrRevisionConflict) {
		t.Fatalf("different command at old rev err = %v, want ErrRevisionConflict", err)
	}

	replayed, err := f.mgr.Phases.Advance(cmdCtx, run.ID)
	testutil.FailErr(t, "repeat Advance reconciles", err)
	if replayed.CurrentPhase != "second" || wakes.Load() != 1 {
		t.Fatalf("repeat Advance = (phase=%q wakes=%d), want (second, 1)", replayed.CurrentPhase, wakes.Load())
	}

	again, err := f.mgr.Phases.Advance(cmdCtx, run.ID)
	testutil.FailErr(t, "second repeat Advance", err)
	if again.Revision != replayed.Revision || wakes.Load() != 1 {
		t.Fatalf("second repeat Advance changed rev or wakes: rev=%d/%d wakes=%d", again.Revision, replayed.Revision, wakes.Load())
	}
}

func testRepeatFireTransition(t *testing.T, transientErr error) {
	t.Helper()
	manifest := workflowdef.Manifest{
		ID: "repeat-fire", Version: "1.0.0", Name: "Repeat Fire",
		Phases:   []string{"first", "alt", "done"},
		Controls: workflowdef.ManifestControls{},
		PhaseDefs: []workflowdef.PhaseDef{
			{
				ID: "first", ActivityLabel: "First", Next: "done",
				Transitions: []workflowdef.PhaseTransitionDef{{ID: "go_alt", To: "alt", Actors: []string{workflowdef.TransitionActorHuman}}},
			},
			{ID: "alt", ActivityLabel: "Alt", Next: "done"},
			{ID: "done", ActivityLabel: "Done", Terminal: true},
		},
	}
	f := newChildBindingFixture(t, manifest)
	ctx := t.Context()
	run, err := f.mgr.Starts.StartHuman(ctx, f.sess.ID, api.StartWorkflowRunRequest{
		WorkflowID: manifest.ID, WorkflowVersion: manifest.Version, Request: "go",
	})
	testutil.FailErr(t, "StartHuman", err)

	var failOnce atomic.Bool
	failOnce.Store(true)
	var wakes atomic.Int32
	f.mgr.Children.EnsurePhaseWork = func(_ context.Context, _ *api.WorkflowRun, req PhaseWorkRequest) (WakeOutcome, error) {
		if failOnce.Swap(false) {
			return WakeOutcomeError, transientErr
		}
		if req.NudgeCoordinator {
			wakes.Add(1)
			return WakeOutcomeWoken, nil
		}
		return WakeOutcomeHeld, nil
	}

	cmdCtx := runstate.WithExpectedRevision(ctx, run.Revision)
	if _, err := f.mgr.Phases.FireTransition(cmdCtx, run.ID, "go_alt", workflowdef.TransitionActorHuman); !errors.Is(err, transientErr) {
		t.Fatalf("first FireTransition err = %v, want %v", err, transientErr)
	}
	if _, err := f.mgr.Controls.Pause(cmdCtx, run.ID, "other"); !errors.Is(err, runstate.ErrRevisionConflict) {
		t.Fatalf("different command at old rev err = %v, want ErrRevisionConflict", err)
	}

	replayed, err := f.mgr.Phases.FireTransition(cmdCtx, run.ID, "go_alt", workflowdef.TransitionActorHuman)
	testutil.FailErr(t, "repeat FireTransition", err)
	if replayed.CurrentPhase != "alt" || wakes.Load() != 1 {
		t.Fatalf("repeat FireTransition = (phase=%q wakes=%d), want (alt, 1)", replayed.CurrentPhase, wakes.Load())
	}

	again, err := f.mgr.Phases.FireTransition(cmdCtx, run.ID, "go_alt", workflowdef.TransitionActorHuman)
	testutil.FailErr(t, "second repeat FireTransition", err)
	if again.Revision != replayed.Revision || wakes.Load() != 1 {
		t.Fatalf("second repeat FireTransition changed rev or wakes")
	}
}

func testRepeatCancelChild(t *testing.T, transientErr error) {
	t.Helper()
	parentManifest, childManifest := simpleParentChildManifests("repeat-cancel-parent", "repeat-cancel-child")
	f := newChildBindingFixture(t, parentManifest, childManifest)
	ctx := t.Context()
	parent, err := f.mgr.Starts.StartHuman(ctx, f.sess.ID, api.StartWorkflowRunRequest{
		WorkflowID: parentManifest.ID, WorkflowVersion: parentManifest.Version, Request: "go",
	})
	testutil.FailErr(t, "StartHuman parent", err)
	child, err := f.wfStore.Runs.LatestChildByParentRunID(ctx, parent.ID)
	testutil.FailErr(t, "load child", err)

	var failOnce atomic.Bool
	failOnce.Store(true)
	f.mgr.Children.Runs = &failOnceGetVarsRepo{RunsRepository: f.mgr.Children.Runs, fail: &failOnce, err: transientErr}

	cmdCtx := runstate.WithExpectedRevision(ctx, child.Revision)
	if _, err := f.mgr.Controls.Cancel(cmdCtx, child.ID, "stop child"); !errors.Is(err, transientErr) {
		t.Fatalf("first Cancel(child) err = %v, want %v", err, transientErr)
	}
	parentStillWaiting, err := f.wfStore.Runs.Get(ctx, parent.ID)
	testutil.FailErr(t, "reload parent after failed reconcile", err)
	if parentStillWaiting.Status != api.WorkflowRunStatusPausedOnChild {
		t.Fatalf("parent status = %q, want paused_on_child before retry", parentStillWaiting.Status)
	}

	// Different reason at the old revision stays a revision conflict.
	if _, err := f.mgr.Controls.Cancel(cmdCtx, child.ID, "different reason"); !errors.Is(err, runstate.ErrRevisionConflict) {
		t.Fatalf("Cancel(child) with different reason at old rev err = %v, want ErrRevisionConflict", err)
	}

	// Same request with expected_revision catches up and settles the parent.
	replayed, err := f.mgr.Controls.Cancel(cmdCtx, child.ID, "stop child")
	testutil.FailErr(t, "repeat Cancel(child) settles parent", err)
	if replayed.Status != api.WorkflowRunStatusCanceled {
		t.Fatalf("replayed child status = %q, want canceled", replayed.Status)
	}
	settledParent, err := f.wfStore.Runs.Get(ctx, parent.ID)
	testutil.FailErr(t, "reload settled parent", err)
	if settledParent.Status == api.WorkflowRunStatusPausedOnChild {
		t.Fatalf("parent remained paused_on_child after repeat Cancel(child)")
	}
}

func testRepeatCancelRoot(t *testing.T) {
	t.Helper()
	parentManifest, childManifest := simpleParentChildManifests("repeat-cancel-root-parent", "repeat-cancel-root-child")
	f := newChildBindingFixture(t, parentManifest, childManifest)
	ctx := t.Context()
	parent, err := f.mgr.Starts.StartHuman(ctx, f.sess.ID, api.StartWorkflowRunRequest{
		WorkflowID: parentManifest.ID, WorkflowVersion: parentManifest.Version, Request: "go",
	})
	testutil.FailErr(t, "StartHuman parent", err)
	parent, err = f.wfStore.Runs.Get(ctx, parent.ID)
	testutil.FailErr(t, "reload parent", err)

	cmdCtx := runstate.WithExpectedRevision(ctx, parent.Revision)
	canceled, err := f.mgr.Controls.Cancel(cmdCtx, parent.ID, "stop root")
	testutil.FailErr(t, "first Cancel(root)", err)
	if canceled.Status != api.WorkflowRunStatusCanceled {
		t.Fatalf("root status = %q, want canceled", canceled.Status)
	}

	// Different reason at old revision stays a revision conflict.
	if _, err := f.mgr.Controls.Cancel(cmdCtx, parent.ID, "different reason"); !errors.Is(err, runstate.ErrRevisionConflict) {
		t.Fatalf("Cancel(root) with different reason at old rev err = %v, want ErrRevisionConflict", err)
	}

	// Repeat with same expected_revision and reason succeeds via the tree receipt.
	replayed, err := f.mgr.Controls.Cancel(cmdCtx, parent.ID, "stop root")
	testutil.FailErr(t, "repeat Cancel(root)", err)
	if replayed.Status != api.WorkflowRunStatusCanceled || replayed.Revision != canceled.Revision {
		t.Fatalf("repeat Cancel(root) = (%q, rev %d), want (canceled, rev %d)", replayed.Status, replayed.Revision, canceled.Revision)
	}
}

func testRepeatPause(t *testing.T, transientErr error) {
	t.Helper()
	manifest := workflowdef.Manifest{
		ID: "repeat-pause", Version: "1.0.0", Name: "Repeat Pause",
		Phases:    []string{"work", "done"},
		Controls:  workflowdef.ManifestControls{},
		PhaseDefs: []workflowdef.PhaseDef{{ID: "work", ActivityLabel: "Work", Next: "done"}, {ID: "done", ActivityLabel: "Done", Terminal: true}},
	}
	f := newChildBindingFixture(t, manifest)
	ctx := t.Context()
	workers := &failOnceWorkerReport{err: transientErr}
	f.mgr.Controls.Cleanup.Workers = workers
	f.mgr.Children.Cleanup = &workflowlifecycle.Cleanup{Intents: f.wfStore.Teardowns, Runs: f.wfStore.Runs, Resolver: &f.mgr.Resolver, Workers: workers}

	run, err := f.mgr.Starts.StartHuman(ctx, f.sess.ID, api.StartWorkflowRunRequest{
		WorkflowID: manifest.ID, WorkflowVersion: manifest.Version, Request: "go",
	})
	testutil.FailErr(t, "StartHuman", err)

	cmdCtx := runstate.WithExpectedRevision(ctx, run.Revision)
	paused, err := f.mgr.Controls.Pause(cmdCtx, run.ID, "hold")
	testutil.FailErr(t, "first Pause", err)
	if paused.Status != api.WorkflowRunStatusPaused || workers.reports.Load() != 0 {
		t.Fatalf("after first Pause: status=%q reports=%d", paused.Status, workers.reports.Load())
	}
	if _, err := f.mgr.Controls.Pause(cmdCtx, run.ID, "other"); !errors.Is(err, runstate.ErrRevisionConflict) {
		t.Fatalf("Pause with different reason at old rev err = %v, want ErrRevisionConflict", err)
	}
	replayed, err := f.mgr.Controls.Pause(cmdCtx, run.ID, "hold")
	testutil.FailErr(t, "repeat Pause", err)
	if replayed.Revision != paused.Revision || workers.reports.Load() != 1 {
		t.Fatalf("after repeat Pause: rev=%d/%d reports=%d", replayed.Revision, paused.Revision, workers.reports.Load())
	}
}

func testRepeatResume(t *testing.T, transientErr error) {
	t.Helper()
	manifest := workflowdef.Manifest{
		ID: "repeat-resume", Version: "1.0.0", Name: "Repeat Resume",
		Phases:    []string{"work", "done"},
		Controls:  workflowdef.ManifestControls{},
		PhaseDefs: []workflowdef.PhaseDef{{ID: "work", ActivityLabel: "Work", Next: "done"}, {ID: "done", ActivityLabel: "Done", Terminal: true}},
	}
	f := newChildBindingFixture(t, manifest)
	ctx := t.Context()
	run, err := f.mgr.Starts.StartHuman(ctx, f.sess.ID, api.StartWorkflowRunRequest{
		WorkflowID: manifest.ID, WorkflowVersion: manifest.Version, Request: "go",
	})
	testutil.FailErr(t, "StartHuman", err)
	paused, err := f.mgr.Controls.Pause(ctx, run.ID, "hold")
	testutil.FailErr(t, "Pause", err)

	var failOnce atomic.Bool
	failOnce.Store(true)
	var wakes atomic.Int32
	f.mgr.Children.EnsurePhaseWork = func(_ context.Context, _ *api.WorkflowRun, req PhaseWorkRequest) (WakeOutcome, error) {
		if failOnce.Swap(false) {
			return WakeOutcomeError, transientErr
		}
		if req.NudgeCoordinator {
			wakes.Add(1)
			return WakeOutcomeWoken, nil
		}
		return WakeOutcomeHeld, nil
	}

	cmdCtx := runstate.WithExpectedRevision(ctx, paused.Revision)
	if _, err := f.mgr.Controls.Resume(cmdCtx, run.ID); !errors.Is(err, transientErr) {
		t.Fatalf("first Resume err = %v, want %v", err, transientErr)
	}
	if _, err := f.mgr.Controls.Pause(cmdCtx, run.ID, "other"); !errors.Is(err, runstate.ErrRevisionConflict) {
		t.Fatalf("different command at old rev err = %v, want ErrRevisionConflict", err)
	}
	replayed, err := f.mgr.Controls.Resume(cmdCtx, run.ID)
	testutil.FailErr(t, "repeat Resume", err)
	if replayed.Status != api.WorkflowRunStatusRunning || wakes.Load() != 1 {
		t.Fatalf("repeat Resume = (status=%q wakes=%d), want (running, 1)", replayed.Status, wakes.Load())
	}
	again, err := f.mgr.Controls.Resume(cmdCtx, run.ID)
	testutil.FailErr(t, "second repeat Resume", err)
	if again.Revision != replayed.Revision || wakes.Load() != 1 {
		t.Fatalf("second repeat Resume changed rev or wakes")
	}
}

func testRepeatFail(t *testing.T, transientErr error) {
	t.Helper()
	parentManifest, childManifest := simpleParentChildManifests("repeat-fail-parent", "repeat-fail-child")
	f := newChildBindingFixture(t, parentManifest, childManifest)
	ctx := t.Context()
	parent, err := f.mgr.Starts.StartHuman(ctx, f.sess.ID, api.StartWorkflowRunRequest{
		WorkflowID: parentManifest.ID, WorkflowVersion: parentManifest.Version, Request: "go",
	})
	testutil.FailErr(t, "StartHuman parent", err)
	child, err := f.wfStore.Runs.LatestChildByParentRunID(ctx, parent.ID)
	testutil.FailErr(t, "load child", err)

	var failOnce atomic.Bool
	failOnce.Store(true)
	f.mgr.Children.Runs = &failOnceGetVarsRepo{RunsRepository: f.mgr.Children.Runs, fail: &failOnce, err: transientErr}

	failure := api.WorkflowFailure{Code: "step_failed", Message: "boom"}
	cmdCtx := runstate.WithExpectedRevision(ctx, child.Revision)
	if _, err := f.mgr.Controls.Fail(cmdCtx, child.ID, failure); !errors.Is(err, transientErr) {
		t.Fatalf("first Fail err = %v, want %v", err, transientErr)
	}
	if _, err := f.mgr.Controls.Fail(cmdCtx, child.ID, api.WorkflowFailure{Code: "other", Message: "other"}); !errors.Is(err, runstate.ErrRevisionConflict) {
		t.Fatalf("Fail with different payload at old rev err = %v, want ErrRevisionConflict", err)
	}
	replayed, err := f.mgr.Controls.Fail(cmdCtx, child.ID, failure)
	testutil.FailErr(t, "repeat Fail", err)
	if replayed.Status != api.WorkflowRunStatusFailed {
		t.Fatalf("replayed fail status = %q, want failed", replayed.Status)
	}
	settledParent, err := f.wfStore.Runs.Get(ctx, parent.ID)
	testutil.FailErr(t, "reload settled parent", err)
	if settledParent.Status == api.WorkflowRunStatusPausedOnChild {
		t.Fatalf("parent remained paused_on_child after repeat Fail")
	}
}

type failOnceGetVarsRepo struct {
	runstate.RunsRepository
	fail *atomic.Bool
	err  error
}

func (r *failOnceGetVarsRepo) GetScaffoldVars(ctx context.Context, runID string) (map[string]any, error) {
	if r.fail.Swap(false) {
		return nil, r.err
	}
	return r.RunsRepository.GetScaffoldVars(ctx, runID)
}

func simpleParentChildManifests(parentID, childID string) (workflowdef.Manifest, workflowdef.Manifest) {
	child := workflowdef.Manifest{
		ID: childID, Version: "1.0.0", Name: "Simple Child",
		Phases:    []string{"work", "done"},
		Controls:  workflowdef.ManifestControls{},
		PhaseDefs: []workflowdef.PhaseDef{{ID: "work", ActivityLabel: "Work", Next: "done"}, {ID: "done", ActivityLabel: "Done", Terminal: true}},
	}
	parent := workflowdef.Manifest{
		ID: parentID, Version: "1.0.0", Name: "Simple Parent",
		Phases:   []string{"call_child", "done"},
		Controls: workflowdef.ManifestControls{PhaseAdvance: workflowdef.PhaseAdvanceHost},
		PhaseDefs: []workflowdef.PhaseDef{
			{
				ID: "call_child", ActivityLabel: "Call Child",
				InvokeWorkflow: &workflowdef.InvokeWorkflowSpec{WorkflowID: childID, Version: "1.0.0", Blueprint: workflowdef.ChildBlueprintNone},
				InvokeTrigger:  workflowdef.InvokeTriggerPhaseEnter,
				CompleteWhen:   "gates_satisfied",
				Gates:          []string{"child_run_complete"},
				Next:           "done",
			},
			{ID: "done", ActivityLabel: "Done", Terminal: true},
		},
	}
	return parent, child
}

// Keep workflowphases import referenced for PhaseEnterHook assertions if needed.
var _ = (*workflowphases.RunContext)(nil)
