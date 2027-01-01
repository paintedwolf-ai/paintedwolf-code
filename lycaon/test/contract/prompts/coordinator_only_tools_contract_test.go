package contract

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/sandbox"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

// coordinatorOnlyWrites are the record operations with which a coordinator runs
// its workflow and asks the person. A worker asks its coordinator.
var coordinatorOnlyWrites = []string{
	"phase_exits.insert", "fanout_legs.insert", "verdicts.insert", "verdicts.repair",
	"workflow_compositions.insert", "workflow_saves.insert", "workflow_proposals.insert", "blueprint_plans.insert",
	"user_questions.insert", "user_questions.insert_secret",
}

// Only the coordinator profile grants these writes.
func TestOnlyTheCoordinatorRunsAWorkflow(t *testing.T) {
	t.Parallel()
	profiles, err := sandbox.LoadToolProfiles()
	contractcheck.FailErr(t, "load tool profiles", err)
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
	}
	if others == 0 {
		t.Fatal("no non-coordinator tool profiles loaded")
	}
}
