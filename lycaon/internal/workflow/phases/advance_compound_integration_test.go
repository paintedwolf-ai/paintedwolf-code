//go:build integration

package phases_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/conditionstest"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestAdvanceCompoundGateUnmetListsLeaves(t *testing.T) {
	mgr, repositories, blueprintMgr, projectDir := testManagerWithRegistry(t)
	setTestRegistry(t, mgr, blueprintMgr, conditionstest.Dependencies())
	ctx := context.Background()
	run, err := startRun(ctx, mgr, "sess-1", "plan", "1.0.1")
	testutil.FailErr(t, "startRun failed", err)
	run = completePlanIntakeT(ctx, t, mgr, run)
	run, err = completePlanResearchAtDepthNone(ctx, mgr, run)
	testutil.FailErr(t, "completePlanResearchAtDepthNone", err)
	seedValidPlanContent(t, blueprintMgr, run.BlueprintPath)
	run, err = advancePlanToApprovePhase(ctx, mgr, run)
	testutil.FailErr(t, "advancePlanToApprovePhase", err)
	run, err = syncHumanApprovalForTest(workflowCaller(t, repositories), mgr, run.ID, projectDir)
	testutil.FailErr(t, "SyncHumanApproval", err)
	if run.CurrentPhase != "execute" {
		t.Fatalf("phase = %q want execute", run.CurrentPhase)
	}
	before, err := mgr.Store.Runs.Get(ctx, run.ID)
	testutil.FailErr(t, "Get paused parent", err)
	auto, err := mgr.Phases.TryAutoAdvance(ctx, run.ID)
	testutil.FailErr(t, "TryAutoAdvance paused parent", err)
	if auto.Status != api.WorkflowRunStatusPausedOnChild || auto.Revision != before.Revision {
		t.Fatalf("auto-advance mutated paused parent: %+v", auto)
	}
	_, err = mgr.Controls.Pause(ctx, run.ID, "hold")
	var notRunnable *runstate.NotRunnableError
	if !errors.As(err, &notRunnable) || notRunnable.Status != api.WorkflowRunStatusPausedOnChild {
		t.Fatalf("Pause parent err = %v, want paused_on_child not runnable", err)
	}
	_, err = mgr.Phases.Advance(ctx, run.ID)
	if !errors.As(err, &notRunnable) || notRunnable.Status != api.WorkflowRunStatusPausedOnChild {
		t.Fatalf("Advance parent err = %v, want paused_on_child not runnable", err)
	}

	// Compound gate rejection lists every unmet leaf and retains them through replay.
	compoundManifest := workflowdef.FinalizeManifest(workflowdef.Manifest{
		ID:      "compound-leaves",
		Version: "1.0.0",
		PhaseDefs: []workflowdef.PhaseDef{
			{
				ID:           "check",
				CompleteWhen: "all(plan_stub_valid, human_approval)",
				Gates:        []string{"plan_stub_valid", "human_approval"},
				Next:         "done",
			},
			{ID: "done", Terminal: true, CompleteWhen: "orchestration_complete"},
		},
	})
	mgr.Resolver.Overlay = workflowdef.NewRegistry(map[string]workflowdef.Manifest{"compound-leaves@1.0.0": compoundManifest})
	sess2, err := repositories.Sessions.Create(ctx, api.CreateSessionRequest{ProjectID: run.ProjectID}, run.ProjectID)
	testutil.FailErr(t, "Create sess2", err)
	run2, err := startRun(ctx, mgr, sess2.ID, "compound-leaves", "1.0.0")
	testutil.FailErr(t, "startRun compound-leaves", err)
	cmdCtx := runstate.WithExpectedRevision(ctx, run2.Revision)
	_, firstErr := mgr.Phases.Advance(cmdCtx, run2.ID)
	firstUnmet, ok := runstate.IsPhaseGateUnmet(firstErr)
	if !ok || len(firstUnmet.FailedLeaves) < 2 {
		t.Fatalf("first compound Advance err = %v (unmet=%+v), want >=2 failed leaves", firstErr, firstUnmet)
	}
	_, replayErr := mgr.Phases.Advance(cmdCtx, run2.ID)
	replayUnmet, ok := runstate.IsPhaseGateUnmet(replayErr)
	if !ok || !slices.Equal(replayUnmet.FailedLeaves, firstUnmet.FailedLeaves) {
		t.Fatalf("replayed compound Advance unmet = %+v, want %+v", replayUnmet, firstUnmet)
	}
}
