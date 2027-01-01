package runtime_test

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/reviewcoverage"
	"github.com/lycaon/lycaon/internal/testutil"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowruntime "github.com/lycaon/lycaon/internal/workflow/runtime"
	"github.com/lycaon/lycaon/pkg/api"
)

type preparationRepairCapture struct{ calls int }

func (r *preparationRepairCapture) BlockContract(context.Context, string, error) error {
	r.calls++
	return nil
}

// namelessCoverage has an obligation that no verdict can name.
type namelessCoverage struct{}

func (namelessCoverage) CoverageFacts(context.Context, *api.WorkflowRun, workflowdef.Manifest) (reviewcoverage.Facts, error) {
	return reviewcoverage.Facts{Obligations: []reviewcoverage.Fact{{}}}, nil
}

func TestCoordinatorProjectionDoesNotRecordReviewHold(t *testing.T) {
	mgr, _, _, _ := testManagerWithRegistry(t)
	manifest := workflowdef.FinalizeManifest(workflowdef.Manifest{ID: "covered", Version: "1.0.0", PhaseDefs: []workflowdef.PhaseDef{{
		ID: "judge", ReviewLoop: &workflowdef.ReviewLoopDef{EvidenceKey: "judged", IterationCap: 1, VerdictSchema: map[string]string{
			"verdict": "APPROVED|NEEDS_REVISION", "coverage": workflowdef.VerdictCoverageType,
		}},
	}}})
	mgr.Resolver.Overlay = workflowdef.NewRegistry(map[string]workflowdef.Manifest{"covered@1.0.0": manifest})
	_, err := startRun(t.Context(), mgr, "sess-1", "covered", "1.0.0")
	testutil.FailErr(t, "start run", err)
	repairs := &preparationRepairCapture{}
	loader := &workflowruntime.CoordinatorFrames{Runs: mgr.Store.Runs, Resolver: &mgr.Resolver, Snapshots: mgr.Snapshots,
		Policy: mgr.Policy, Obligations: mgr.Obligations, Repairs: repairs,
		Coverage: namelessCoverage{},
	}
	if _, err := loader.ProjectCoordinatorTurnFrame(t.Context(), "sess-1", nil); err == nil {
		t.Fatal("projection accepted an invalid review contract")
	}
	if repairs.calls != 0 {
		t.Fatal("projection recorded a review hold")
	}
	if _, err := loader.BuildCoordinatorTurnFrame(t.Context(), "sess-1", nil); err == nil {
		t.Fatal("normal turn accepted an invalid review contract")
	}
	if repairs.calls != 1 {
		t.Fatalf("normal turn recorded %d review holds, want 1", repairs.calls)
	}
}
