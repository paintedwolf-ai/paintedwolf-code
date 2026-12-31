package workflow

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowgates "github.com/lycaon/lycaon/internal/workflow/gates"
	workflowphases "github.com/lycaon/lycaon/internal/workflow/phases"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/internal/workflow/runstate/runstatetest"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestSyncHumanApprovalRejectsWhenNotReady(t *testing.T) {
	mgr, _, _, projectDir := testManagerWithRegistry(t)
	ctx := context.Background()
	run, err := mgr.Starts.StartHuman(ctx, "sess-1", api.StartWorkflowRunRequest{
		WorkflowID: "plan", WorkflowVersion: "1.0.1", Request: "test request",
	})
	testutil.FailErr(t, "StartHuman", err)
	run = completePlanIntakeT(ctx, t, mgr, run)
	run, err = completePlanResearchAtDepthNone(ctx, mgr, run)
	testutil.FailErr(t, "completePlanResearchAtDepthNone", err)

	manifest, err := mgr.Resolver.ForRun(ctx, run)
	testutil.FailErr(t, "manifestForRun", err)
	vars, err := mgr.Store.Runs.GetScaffoldVars(ctx, run.ID)
	testutil.FailErr(t, "GetScaffoldVars", err)
	vars = runstate.SetHostVar(vars, "phase_skipped.review", true)
	vars, err = workflowphases.ApplyPhaseOnEnter(ctx, workflowphases.PhaseEnterRequest{
		SessionID: run.SessionID, Manifest: manifest, PhaseID: "approve",
		Vars: vars, BlueprintPath: run.BlueprintPath,
	})
	testutil.FailErr(t, "workflowphases.ApplyPhaseOnEnter approve", err)
	run.CurrentPhase = "approve"
	testutil.FailErr(t, "CommitState", runstatetest.SaveVars(ctx, mgr.Store, run, projectDir, vars))

	synced, err := syncHumanApprovalForTest(ctx, mgr, run.ID, projectDir)
	if !errors.Is(err, runstate.ErrHumanApprovalNotReady) {
		t.Fatalf("SyncHumanApproval err = %v want runstate.ErrHumanApprovalNotReady", err)
	}
	if synced == nil || synced.CurrentPhase != "approve" {
		t.Fatalf("run must stay on approve; got %+v", synced)
	}
	vars, err = mgr.Store.Runs.GetScaffoldVars(ctx, run.ID)
	testutil.FailErr(t, "GetScaffoldVars after reject", err)
	if workflowgates.SatisfiedInVars(vars, "human_approval") {
		t.Fatal("human_approval must not be satisfied when not ready")
	}
}

func TestPlanApprovalAdvancesWhenReady(t *testing.T) {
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
	if run.CurrentPhase != "approve" {
		t.Fatalf("phase = %q want approve", run.CurrentPhase)
	}

	vars, err := mgr.Store.Runs.GetScaffoldVars(ctx, run.ID)
	testutil.FailErr(t, "GetScaffoldVars", err)
	awaiting, err := mgr.Approvals.AwaitsHumanApproval(ctx, run, vars)
	testutil.FailErr(t, "AwaitsHumanApproval", err)
	if !awaiting {
		t.Fatal("a valid plan on the approval phase must await approval")
	}
	if workflowgates.SatisfiedInVars(vars, "human_approval") {
		t.Fatal("human_approval satisfied before the plan was approved")
	}
	unchanged, err := mgr.Store.Runs.Get(ctx, run.ID)
	testutil.FailErr(t, "Get after evaluating approval", err)
	if unchanged.Revision != run.Revision {
		t.Fatalf("evaluating approval moved the run from revision %d to %d", run.Revision, unchanged.Revision)
	}
	plan, err := blueprintMgr.Get(ctx, run.ProjectID, run.BlueprintPath)
	testutil.FailErr(t, "get unapproved blueprint", err)
	if plan.Status != api.BlueprintStatusDraft {
		t.Fatalf("unapproved blueprint status = %q want draft", plan.Status)
	}

	wakeCount := 0
	var wokenRunID string
	mgr.Children.EnsurePhaseWork = func(_ context.Context, active *api.WorkflowRun, req PhaseWorkRequest) (WakeOutcome, error) {
		if active.SessionID != run.SessionID {
			t.Fatalf("wake hook session=%q", active.SessionID)
		}
		if req.NudgeCoordinator {
			wakeCount++
			wokenRunID = active.ID
			return WakeOutcomeWoken, nil
		}
		return WakeOutcomeHeld, nil
	}
	reviewed, err := blueprintMgr.Get(ctx, run.ProjectID, run.BlueprintPath)
	testutil.FailErr(t, "Get reviewed blueprint", err)
	synced, err := mgr.Approvals.ApprovePlan(ctx, run.ProjectID, run.BlueprintPath, projectDir, run.ID, unchanged.Revision, workflowdef.HashBlueprintContent(reviewed.Content))
	testutil.FailErr(t, "ApprovePlan", err)
	if synced.CurrentPhase == "approve" {
		t.Fatal("ready approve must auto-advance past approve")
	}
	if wakeCount != 1 || wokenRunID == "" || wokenRunID == run.ID {
		t.Fatalf("approval that synchronously starts a child must wake the active child once; got count=%d runID=%q parentID=%q", wakeCount, wokenRunID, run.ID)
	}
	_, err = mgr.Approvals.ApprovePlan(ctx, run.ProjectID, run.BlueprintPath, projectDir, run.ID, unchanged.Revision, workflowdef.HashBlueprintContent(reviewed.Content))
	testutil.FailErr(t, "repeat ApprovePlan", err)
	if wakeCount != 1 {
		t.Fatalf("repeat approval hook count = %d want 1", wakeCount)
	}
	approved, err := blueprintMgr.Get(ctx, run.ProjectID, run.BlueprintPath)
	testutil.FailErr(t, "Get approved blueprint", err)
	if approved.Status != api.BlueprintStatusApproved {
		t.Fatalf("approved blueprint status = %q", approved.Status)
	}
	changed := approved.Content + "\n"
	updated, err := blueprintMgr.Update(ctx, run.ProjectID, run.BlueprintPath, &changed, nil)
	testutil.FailErr(t, "edit approved blueprint", err)
	superseded, err := blueprintMgr.Get(ctx, run.ProjectID, updated.Path)
	testutil.FailErr(t, "Get edited blueprint", err)
	if superseded.Status != api.BlueprintStatusDraft {
		t.Fatalf("edited blueprint status = %q want draft", superseded.Status)
	}
}

func TestTrySatisfyHumanApprovalFromChatBailsWhenNotReady(t *testing.T) {
	mgr, _, _, projectDir := testManagerWithRegistry(t)
	ctx := context.Background()
	run, err := mgr.Starts.StartHuman(ctx, "sess-1", api.StartWorkflowRunRequest{
		WorkflowID: "options", WorkflowVersion: "1.0.1",
	})
	testutil.FailErr(t, "StartHuman options", err)
	vars, err := mgr.Store.Runs.GetScaffoldVars(ctx, run.ID)
	testutil.FailErr(t, "GetScaffoldVars", err)
	manifest, err := mgr.Resolver.ForRun(ctx, run)
	testutil.FailErr(t, "manifestForRun", err)
	vars, err = workflowphases.ApplyPhaseOnEnter(ctx, workflowphases.PhaseEnterRequest{
		SessionID: run.SessionID, Manifest: manifest, PhaseID: "select",
		Vars: vars,
	})
	testutil.FailErr(t, "workflowphases.ApplyPhaseOnEnter select", err)
	run.CurrentPhase = "select"
	testutil.FailErr(t, "CommitState", runstatetest.SaveVars(ctx, mgr.Store, run, projectDir, vars))

	testutil.FailErr(t, "TryResolveUserFeedback", mgr.Feedback.TryResolveUserFeedback(ctx, run.SessionID, "", testutil.HostOwner().ID, "yes"))
	vars, err = mgr.Store.Runs.GetScaffoldVars(ctx, run.ID)
	testutil.FailErr(t, "GetScaffoldVars after chat", err)
	if workflowgates.SatisfiedInVars(vars, "human_approval") {
		t.Fatal("chat must not satisfy human_approval when not ready")
	}
}

func TestOptionsTerminalApprovalDoesNotWakeAmbientImplementation(t *testing.T) {
	mgr, sessStore, blueprintMgr, projectDir := testManagerWithRegistry(t)
	ctx := workflowCaller(t, sessStore)
	run, err := mgr.Starts.StartHuman(ctx, "sess-1", api.StartWorkflowRunRequest{
		WorkflowID: "options", WorkflowVersion: "1.0.1", Request: "compare options",
	})
	testutil.FailErr(t, "StartHuman options", err)
	content := "---\nstatus: draft\ncriterion: minimal surface\nwinner: package function\n---\nKeep the package API.\n"
	_, err = blueprintMgr.Update(ctx, run.ProjectID, run.BlueprintPath, &content, nil)
	testutil.FailErr(t, "write Options selection", err)

	manifest, err := mgr.Resolver.ForRun(ctx, run)
	testutil.FailErr(t, "manifestForRun", err)
	vars, err := mgr.Store.Runs.GetScaffoldVars(ctx, run.ID)
	testutil.FailErr(t, "GetScaffoldVars", err)
	vars, err = workflowphases.ApplyPhaseOnEnter(ctx, workflowphases.PhaseEnterRequest{
		SessionID: run.SessionID, Manifest: manifest, PhaseID: "select",
		Vars: vars, BlueprintPath: run.BlueprintPath,
	})
	testutil.FailErr(t, "workflowphases.ApplyPhaseOnEnter select", err)
	run.CurrentPhase = "select"
	testutil.FailErr(t, "CommitState select", runstatetest.SaveVars(ctx, mgr.Store, run, projectDir, vars))
	current, err := mgr.Store.Runs.Get(ctx, run.ID)
	testutil.FailErr(t, "Get current run", err)
	reviewed, err := blueprintMgr.Get(ctx, run.ProjectID, run.BlueprintPath)
	testutil.FailErr(t, "Get reviewed blueprint", err)

	completedCount := 0
	mgr.Children.OnRunCompleted = func(_ context.Context, completed *api.WorkflowRun) {
		completedCount++
		if completed.ID != run.ID || completed.Status != api.WorkflowRunStatusComplete {
			t.Fatalf("unexpected completion: %+v", completed)
		}
	}
	phaseWakeCount := 0
	phaseEnterCount := 0
	mgr.Children.EnsurePhaseWork = func(_ context.Context, _ *api.WorkflowRun, req PhaseWorkRequest) (WakeOutcome, error) {
		if req.NudgeCoordinator {
			phaseWakeCount++
		}
		return WakeOutcomeWoken, nil
	}
	mgr.Phases.PhaseEnterHook = func(context.Context, *workflowphases.RunContext, workflowdef.PhaseDef) error {
		phaseEnterCount++
		return nil
	}
	completed, err := mgr.Approvals.ApprovePlan(ctx, run.ProjectID, run.BlueprintPath, projectDir, run.ID, current.Revision, workflowdef.HashBlueprintContent(reviewed.Content))
	testutil.FailErr(t, "ApprovePlan", err)
	if completed.Status != api.WorkflowRunStatusComplete || completed.CurrentPhase != "done" {
		t.Fatalf("completed run = status %q phase %q", completed.Status, completed.CurrentPhase)
	}
	if completedCount != 1 {
		t.Fatalf("completion notifications=%d want 1", completedCount)
	}
	_, err = mgr.Approvals.ApprovePlan(ctx, run.ProjectID, run.BlueprintPath, projectDir, run.ID, current.Revision, workflowdef.HashBlueprintContent(reviewed.Content))
	testutil.FailErr(t, "replay approval", err)
	if completedCount != 1 {
		t.Fatalf("replayed approval repeated completion notification: %d", completedCount)
	}
	if phaseWakeCount != 0 || phaseEnterCount != 0 {
		t.Fatalf("terminal approval callbacks: phase=%d enter=%d", phaseWakeCount, phaseEnterCount)
	}
}
