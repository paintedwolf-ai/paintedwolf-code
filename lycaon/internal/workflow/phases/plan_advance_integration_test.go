//go:build integration

package phases_test

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/conditionstest"
	"github.com/lycaon/lycaon/internal/testutil/planapproval"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestAdvanceToImplementRequiresWorkflowReady(t *testing.T) {
	mgr, repositories, blueprintMgr, projectDir := testManagerWithRegistry(t)
	setTestRegistry(t, mgr, blueprintMgr, conditionstest.DependenciesWithEvidence())
	ctx := context.Background()

	run, err := startRun(ctx, mgr, "sess-1", "plan", "1.0.1")
	testutil.FailErr(t, "startRun failed", err)
	run = completePlanIntakeT(ctx, t, mgr, run)
	seedValidPlanContent(t, blueprintMgr, run.BlueprintPath)
	run, err = advancePlanToApprovePhase(ctx, mgr, run)
	testutil.FailErr(t, "advancePlanToApprovePhase", err)
	run, err = planapproval.AsShown(workflowCaller(t, repositories), mgr.Approvals, mgr.Store.Runs, run.ID, projectDir)
	testutil.FailErr(t, "approve plan", err)
	if run.CurrentPhase != "execute" {
		t.Fatalf("phase = %q want execute", run.CurrentPhase)
	}
}

func TestAdvanceToImplementInvokesChildWithoutEntryGate(t *testing.T) {
	mgr, repositories, blueprintMgr, projectDir := testManagerWithRegistry(t)
	setTestRegistry(t, mgr, blueprintMgr, conditionstest.DependenciesWithEvidence())
	ctx := context.Background()

	run, err := startRun(ctx, mgr, "sess-1", "plan", "1.0.1")
	testutil.FailErr(t, "startRun failed", err)
	run = completePlanIntakeT(ctx, t, mgr, run)
	seedValidPlanContent(t, blueprintMgr, run.BlueprintPath)
	run, err = advancePlanToApprovePhase(ctx, mgr, run)
	testutil.FailErr(t, "advancePlanToApprovePhase", err)
	run, err = planapproval.AsShown(workflowCaller(t, repositories), mgr.Approvals, mgr.Store.Runs, run.ID, projectDir)
	testutil.FailErr(t, "approve plan", err)
	parent, err := mgr.Store.Runs.Get(ctx, run.ID)
	testutil.FailErr(t, "Get parent", err)
	if parent.Status != api.WorkflowRunStatusPausedOnChild {
		t.Fatalf("parent status = %q want paused_on_child", parent.Status)
	}
}
