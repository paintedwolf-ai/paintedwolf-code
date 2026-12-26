package workflow

import (
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/conditionstest"
	"github.com/lycaon/lycaon/internal/testutil/planapproval"
)

func TestPlanStatusVarAutoAdvances(t *testing.T) {
	mgr, repositories, blueprintMgr, projectDir := testManagerWithRegistry(t)
	setTestRegistry(t, mgr, blueprintMgr, conditionstest.DependenciesWithEvidence())
	ctx := workflowCaller(t, repositories)
	run, err := startRun(ctx, mgr, "sess-1", "plan", "1.0.1")
	testutil.FailErr(t, "startRun failed", err)
	run = completePlanIntakeT(ctx, t, mgr, run)
	seedValidPlanContent(t, blueprintMgr, run.BlueprintPath)
	run, err = advancePlanToApprovePhase(ctx, mgr, run)
	testutil.FailErr(t, "advancePlanToApprovePhase", err)
	if run.CurrentPhase != "approve" {
		t.Fatalf("phase = %q want approve", run.CurrentPhase)
	}
	run, err = planapproval.AsShown(ctx, mgr.Approvals, mgr.Store.Runs, run.ID, projectDir)
	testutil.FailErr(t, "approve plan", err)
	if run.CurrentPhase != "execute" {
		t.Fatalf("phase = %q want execute after human approval", run.CurrentPhase)
	}
}
