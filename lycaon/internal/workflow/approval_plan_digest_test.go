package workflow

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/blueprint"
	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/testutil"
	workflowblueprintfiles "github.com/lycaon/lycaon/internal/workflow/blueprintfiles"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowgates "github.com/lycaon/lycaon/internal/workflow/gates"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

type hookBlueprintGetter struct {
	base     workflowblueprintfiles.Getter
	afterGet func(ctx context.Context, projectID, path string, bp *api.Blueprint) error
}

func (g *hookBlueprintGetter) Get(ctx context.Context, projectID, path string) (*api.Blueprint, error) {
	bp, err := g.base.Get(ctx, projectID, path)
	if err != nil {
		return nil, err
	}
	if g.afterGet != nil {
		if err := g.afterGet(ctx, projectID, path, bp); err != nil {
			return nil, err
		}
	}
	return bp, nil
}

func setupPlanRunAtApprove(t *testing.T) (*RunManager, *api.WorkflowRun, *blueprint.Manager, string, context.Context) {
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
	if run.CurrentPhase != "approve" {
		t.Fatalf("phase = %q want approve", run.CurrentPhase)
	}
	return mgr, run, blueprintMgr, projectDir, ctx
}

func TestApprovePlanRejectsContentChangeBetweenReads(t *testing.T) {
	mgr, run, blueprintMgr, projectDir, ctx := setupPlanRunAtApprove(t)

	current, err := mgr.Store.Runs.Get(ctx, run.ID)
	testutil.FailErr(t, "Get run before approve", err)
	reviewed, err := blueprintMgr.Get(ctx, run.ProjectID, run.BlueprintPath)
	testutil.FailErr(t, "Get reviewed blueprint", err)
	reviewedDigest := workflowdef.HashBlueprintContent(reviewed.Content)
	mutatedContent := reviewed.Content + "\n- Unreviewed post-read change\n"
	mutatedDigest := workflowdef.HashBlueprintContent(mutatedContent)

	mutated := false
	mgr.Approvals.Getter = &hookBlueprintGetter{
		base: mgr.Approvals.Getter,
		afterGet: func(ctx context.Context, projectID, path string, _ *api.Blueprint) error {
			if mutated {
				return nil
			}
			mutated = true
			_, err := blueprintMgr.Update(ctx, projectID, path, &mutatedContent, nil)
			return err
		},
	}

	advanced, err := mgr.Approvals.ApprovePlan(ctx, run.ProjectID, run.BlueprintPath, projectDir, run.ID, current.Revision, reviewedDigest)
	if !errors.Is(err, runstate.ErrBlueprintApprovalConflict) {
		t.Fatalf("ApprovePlan err = %v want runstate.ErrBlueprintApprovalConflict (run=%+v)", err, advanced)
	}
	if !mutated {
		t.Fatal("expected test hook to mutate blueprint between reads")
	}

	afterRun, err := mgr.Store.Runs.Get(ctx, run.ID)
	testutil.FailErr(t, "Get run after rejected approve", err)
	if afterRun.CurrentPhase != "approve" || afterRun.Revision != current.Revision {
		t.Fatalf("run changed after conflict: phase=%q rev=%d want phase=approve rev=%d", afterRun.CurrentPhase, afterRun.Revision, current.Revision)
	}

	vars, err := mgr.Store.Runs.GetScaffoldVars(ctx, run.ID)
	testutil.FailErr(t, "GetScaffoldVars after conflict", err)
	if workflowgates.SatisfiedInVars(vars, "human_approval") {
		t.Fatal("human_approval gate must not be satisfied after digest conflict")
	}
	if conditions.DotPathTruthy(vars, "human_approval.issued") {
		t.Fatal("human_approval.issued must remain false after digest conflict")
	}
	if hash, ok := runstate.DotPathString(vars, "human_approval.blueprint_hash"); ok && hash != "" {
		t.Fatalf("human_approval.blueprint_hash = %q want empty after digest conflict", hash)
	}

	matchedReviewed, err := mgr.Approvals.Records.BlueprintApprovalMatches(ctx, run.ProjectID, run.BlueprintPath, run.ID, current.Revision, reviewedDigest)
	testutil.FailErr(t, "BlueprintApprovalMatches reviewed", err)
	if matchedReviewed {
		t.Fatal("reviewed digest must not be recorded after conflict")
	}
	matchedMutated, err := mgr.Approvals.Records.BlueprintApprovalMatches(ctx, run.ProjectID, run.BlueprintPath, run.ID, current.Revision, mutatedDigest)
	testutil.FailErr(t, "BlueprintApprovalMatches mutated", err)
	if matchedMutated {
		t.Fatal("mutated digest must not be recorded after conflict")
	}

	bp, err := blueprintMgr.Get(ctx, run.ProjectID, run.BlueprintPath)
	testutil.FailErr(t, "Get blueprint after conflict", err)
	if bp.Status != api.BlueprintStatusDraft {
		t.Fatalf("blueprint status = %q want %q", bp.Status, api.BlueprintStatusDraft)
	}
}

func TestApprovePlanUnchangedAndRepeatedRequest(t *testing.T) {
	mgr, run, blueprintMgr, projectDir, ctx := setupPlanRunAtApprove(t)

	current, err := mgr.Store.Runs.Get(ctx, run.ID)
	testutil.FailErr(t, "Get run before approve", err)
	reviewed, err := blueprintMgr.Get(ctx, run.ProjectID, run.BlueprintPath)
	testutil.FailErr(t, "Get reviewed blueprint", err)
	reviewedDigest := workflowdef.HashBlueprintContent(reviewed.Content)

	wakeCount := 0
	mgr.Approvals.OnHumanApprovalAdvanced = func(_ context.Context, _ *api.WorkflowRun) {
		wakeCount++
	}

	synced, err := mgr.Approvals.ApprovePlan(ctx, run.ProjectID, run.BlueprintPath, projectDir, run.ID, current.Revision, reviewedDigest)
	testutil.FailErr(t, "ApprovePlan unchanged", err)
	if synced.CurrentPhase == "approve" {
		t.Fatal("unchanged ApprovePlan must advance past approve")
	}
	if wakeCount != 1 {
		t.Fatalf("wakeCount = %d want 1", wakeCount)
	}

	vars, err := mgr.Store.Runs.GetScaffoldVars(ctx, run.ID)
	testutil.FailErr(t, "GetScaffoldVars after approve", err)
	hash, ok := runstate.DotPathString(vars, "human_approval.blueprint_hash")
	if !ok || hash != reviewedDigest {
		t.Fatalf("human_approval.blueprint_hash = %q (ok=%v) want %q", hash, ok, reviewedDigest)
	}

	afterFirst, err := mgr.Store.Runs.Get(ctx, run.ID)
	testutil.FailErr(t, "Get run after first approve", err)

	replayed, err := mgr.Approvals.ApprovePlan(ctx, run.ProjectID, run.BlueprintPath, projectDir, run.ID, current.Revision, reviewedDigest)
	testutil.FailErr(t, "ApprovePlan repeated", err)
	if replayed == nil || replayed.ID != run.ID {
		t.Fatalf("replayed run = %+v want ID %q", replayed, run.ID)
	}
	if replayed.Revision != afterFirst.Revision || replayed.CurrentPhase != afterFirst.CurrentPhase {
		t.Fatalf("replayed state = (phase=%q rev=%d) want (phase=%q rev=%d)", replayed.CurrentPhase, replayed.Revision, afterFirst.CurrentPhase, afterFirst.Revision)
	}
	if wakeCount != 1 {
		t.Fatalf("repeated ApprovePlan wakeCount = %d want 1", wakeCount)
	}
}

func TestSyncHumanApprovalFromChatSucceedsWithoutDigest(t *testing.T) {
	mgr, run, blueprintMgr, projectDir, ctx := setupPlanRunAtApprove(t)

	reviewed, err := blueprintMgr.Get(ctx, run.ProjectID, run.BlueprintPath)
	testutil.FailErr(t, "Get reviewed blueprint", err)
	reviewedDigest := workflowdef.HashBlueprintContent(reviewed.Content)

	synced, err := mgr.Approvals.SyncHumanApproval(ctx, run.ID, projectDir)
	testutil.FailErr(t, "SyncHumanApproval from chat", err)
	if synced == nil || synced.CurrentPhase == "approve" {
		t.Fatalf("chat SyncHumanApproval must advance past approve; got %+v", synced)
	}

	vars, err := mgr.Store.Runs.GetScaffoldVars(ctx, run.ID)
	testutil.FailErr(t, "GetScaffoldVars after chat approval", err)
	if !workflowgates.SatisfiedInVars(vars, "human_approval") {
		t.Fatal("chat SyncHumanApproval must satisfy human_approval gate")
	}
	hash, ok := runstate.DotPathString(vars, "human_approval.blueprint_hash")
	if !ok || hash != reviewedDigest {
		t.Fatalf("chat approval blueprint_hash = %q (ok=%v) want %q", hash, ok, reviewedDigest)
	}
}
