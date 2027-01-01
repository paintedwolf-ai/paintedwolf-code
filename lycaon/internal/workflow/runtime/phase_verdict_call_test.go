package runtime_test

import (
	workflowruntime "github.com/lycaon/lycaon/internal/workflow/runtime"

	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// A review phase's turn states the decisions that its verdict takes.
func TestFrameLoaderAttachesThePhaseVerdict(t *testing.T) {
	mgr, _, blueprintMgr, _ := testManagerWithRegistry(t)
	walkPlanRunToReview(t.Context(), t, mgr, blueprintMgr, "sess-1")
	loader := &workflowruntime.CoordinatorFrames{Runs: mgr.Store.Runs, Resolver: &mgr.Resolver, Snapshots: mgr.Snapshots, Policy: mgr.Policy, Obligations: mgr.Obligations}
	frame, err := loader.BuildCoordinatorTurnFrame(t.Context(), "sess-1", nil)
	testutil.FailErr(t, "build frame", err)
	exit := frame.Runtime.PhaseExit
	if exit == nil || len(exit.VerdictMembers) == 0 {
		t.Fatalf("phase exit = %+v, want the verdict's members", exit)
	}
	for _, decision := range []string{"APPROVED", "NEEDS_REVISION"} {
		if !strings.Contains(exit.VerdictOutline, decision) {
			t.Errorf("verdict outline %q lacks %s", exit.VerdictOutline, decision)
		}
	}
}
