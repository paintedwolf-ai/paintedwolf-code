package runstate_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestPhaseWakeFromVarsFollowsCommittedEntryAndFallsBackCleanly(t *testing.T) {
	run := &api.WorkflowRun{ID: "run-1", Revision: 3, CurrentPhase: "review"}
	vars := runstate.StampPhaseWake(nil, runstate.PhaseWakeRecord{
		EntryID:       3,
		Kind:          runstate.PhaseWakeEntry,
		Phase:         "review",
		PreviousPhase: "critique",
	})
	got := runstate.PhaseWakeFromVars(vars, run)
	if got.EntryID != 3 || got.Kind != runstate.PhaseWakeEntry || got.Phase != "review" || got.PreviousPhase != "critique" {
		t.Fatalf("matching entry = %+v", got)
	}

	// Unrelated var writes that bump run.Revision preserve the committed EntryID and Kind.
	laterWrite := &api.WorkflowRun{ID: "run-1", Revision: 4, CurrentPhase: "review"}
	gotLater := runstate.PhaseWakeFromVars(vars, laterWrite)
	if gotLater.EntryID != 3 || gotLater.Kind != runstate.PhaseWakeEntry || gotLater.PreviousPhase != "critique" {
		t.Fatalf("after unrelated write = %+v, want preserved entry 3", gotLater)
	}

	// A genuine transition or resume stamps a new EntryID.
	resumedVars := runstate.StampPhaseWake(vars, runstate.PhaseWakeRecord{
		EntryID:       5,
		Kind:          runstate.PhaseWakeResume,
		Phase:         "review",
		PreviousPhase: "review",
	})
	gotResumed := runstate.PhaseWakeFromVars(resumedVars, &api.WorkflowRun{ID: "run-1", Revision: 5, CurrentPhase: "review"})
	if gotResumed.EntryID != 5 || gotResumed.Kind != runstate.PhaseWakeResume {
		t.Fatalf("after resume = %+v, want resume entry 5", gotResumed)
	}

	// Initial revision 1 without an explicit stamp is an initial entry with EntryID 1.
	initial := &api.WorkflowRun{ID: "run-1", Revision: 1, CurrentPhase: "start"}
	gotInit := runstate.PhaseWakeFromVars(nil, initial)
	if gotInit.EntryID != 1 || gotInit.Kind != runstate.PhaseWakeEntry || gotInit.PreviousPhase != "" {
		t.Fatalf("initial revision = %+v, want initial entry 1", gotInit)
	}
}
