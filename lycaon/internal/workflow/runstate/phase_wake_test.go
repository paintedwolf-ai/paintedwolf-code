package runstate_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestPhaseWakeFromVarsFollowsCommittedRevisionAndFallsBackCleanly(t *testing.T) {
	run := &api.WorkflowRun{ID: "run-1", Revision: 3, CurrentPhase: "review"}
	vars := runstate.StampPhaseWake(nil, runstate.PhaseWakeRecord{
		Revision:            3,
		Kind:                runstate.PhaseWakeEntry,
		Phase:               "review",
		PreviousPhase:       "critique",
		AfterApprovalCancel: true,
	})
	got := runstate.PhaseWakeFromVars(vars, run)
	if got.Kind != runstate.PhaseWakeEntry || got.Phase != "review" || got.PreviousPhase != "critique" || !got.AfterApprovalCancel {
		t.Fatalf("matching revision = %+v", got)
	}

	// Advancing revision without stamping (e.g. Pause -> Resume) falls back to ordinary resume
	// and never carries AfterApprovalCancel forward.
	later := &api.WorkflowRun{ID: "run-1", Revision: 4, CurrentPhase: "review"}
	gotLater := runstate.PhaseWakeFromVars(vars, later)
	if gotLater.Kind != runstate.PhaseWakeResume || gotLater.PreviousPhase != "review" || gotLater.AfterApprovalCancel {
		t.Fatalf("later revision = %+v, want ordinary resume without AfterApprovalCancel", gotLater)
	}

	// Initial revision 1 without an explicit stamp is an initial entry.
	initial := &api.WorkflowRun{ID: "run-1", Revision: 1, CurrentPhase: "start"}
	gotInit := runstate.PhaseWakeFromVars(nil, initial)
	if gotInit.Kind != runstate.PhaseWakeEntry || gotInit.PreviousPhase != "" || gotInit.AfterApprovalCancel {
		t.Fatalf("initial revision = %+v, want initial entry", gotInit)
	}

	// Phase-entry bookkeeping carries a matching wake record to the next revision.
	carried := runstate.CarryPhaseWakeRevision(vars, run)
	gotCarried := runstate.PhaseWakeFromVars(carried, &api.WorkflowRun{ID: "run-1", Revision: 4, CurrentPhase: "review"})
	if gotCarried.Kind != runstate.PhaseWakeEntry || gotCarried.Revision != 4 || gotCarried.PreviousPhase != "critique" || !gotCarried.AfterApprovalCancel {
		t.Fatalf("carried revision = %+v, want entry at revision 4", gotCarried)
	}
}
