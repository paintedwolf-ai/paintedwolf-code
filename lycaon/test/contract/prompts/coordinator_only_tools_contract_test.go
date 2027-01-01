package contract

import (
	"errors"
	"testing"

	"slices"

	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/toolcontract"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

// coordinatorOnlyWrites are the record operations with which a coordinator runs
// its workflow.
var coordinatorOnlyWrites = []string{
	"phase_exits.insert", "fanout_legs.insert", "verdicts.insert", "verdicts.repair",
	"workflow_compositions.insert", "workflow_saves.insert", "workflow_proposals.insert", "blueprint_plans.insert",
}

// Only the coordinator profile grants the writes of a workflow, and ask_user.
func TestOnlyTheCoordinatorRunsAWorkflow(t *testing.T) {
	t.Parallel()
	profiles, err := sandbox.LoadToolProfiles()
	contractcheck.FailErr(t, "load tool profiles", err)
	boundary := loadBundledSandboxBoundary(t)
	others := 0
	for _, prof := range profiles {
		coordinator := prof.ID == orchestration.ProfileCoordinator
		if !coordinator {
			others++
		}
		for _, op := range coordinatorOnlyWrites {
			if got := slices.Contains(prof.RecordWriteOperations, op); got != coordinator {
				t.Errorf("profile %s grants %s: %t, want %t", prof.ID, op, got, coordinator)
			}
		}
		err := boundary.AssertToolAllowed(t.Context(), prof.ID, toolcontract.ToolAskUser, sandbox.ToolAccessProfile)
		if coordinator && err != nil || !coordinator && !errors.Is(err, sandbox.ErrToolNotAllowedByProfile) {
			t.Errorf("profile %s and ask_user: %v", prof.ID, err)
		}
	}
	if others == 0 {
		t.Fatal("no non-coordinator tool profiles loaded")
	}
}
