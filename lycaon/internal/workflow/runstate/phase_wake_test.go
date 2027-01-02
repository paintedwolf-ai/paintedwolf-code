package runstate_test

import (
	"encoding/json"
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

func TestPhaseWakeOwedRoundTripAndMatchingClear(t *testing.T) {
	run := &api.WorkflowRun{ID: "run-1", Revision: 3, CurrentPhase: "review"}
	vars := runstate.StampPhaseWake(nil, runstate.PhaseWakeRecord{
		EntryID:       3,
		Kind:          runstate.PhaseWakeEntry,
		Phase:         "review",
		PreviousPhase: "plan",
		WakeOwed:      true,
	})
	rec, ok := runstate.CommittedPhaseWakeFromVars(vars, run)
	if !ok || !rec.WakeOwed || rec.EntryID != 3 {
		t.Fatalf("committed wake = (%+v, %v), want WakeOwed=true EntryID=3", rec, ok)
	}

	// Stale entry ID or wrong phase cannot clear the newer entry's WakeOwed.
	if _, changed := runstate.ClearPhaseWakeOwed(vars, run, 2, "review"); changed {
		t.Fatal("stale entry ID unexpectedly cleared WakeOwed")
	}
	if _, changed := runstate.ClearPhaseWakeOwed(vars, run, 3, "plan"); changed {
		t.Fatal("wrong phase unexpectedly cleared WakeOwed")
	}

	// Matching (entryID, phase) clears WakeOwed once; repeating is a no-op.
	cleared, changed := runstate.ClearPhaseWakeOwed(vars, run, 3, "review")
	if !changed {
		t.Fatal("matching ClearPhaseWakeOwed did not report change")
	}
	recAfter, ok := runstate.CommittedPhaseWakeFromVars(cleared, run)
	if !ok || recAfter.WakeOwed || recAfter.EntryID != 3 {
		t.Fatalf("after clear = (%+v, %v), want WakeOwed=false EntryID=3", recAfter, ok)
	}
	if _, changedAgain := runstate.ClearPhaseWakeOwed(cleared, run, 3, "review"); changedAgain {
		t.Fatal("second ClearPhaseWakeOwed unexpectedly reported change")
	}

	// A resumed frame acknowledges delivery and retains its original entry metadata across JSON reload.
	resumedRun := &api.WorkflowRun{ID: "run-1", Revision: 5, CurrentPhase: "review"}
	resumedVars := runstate.StampPhaseWake(cleared, runstate.PhaseWakeRecord{
		EntryID:           5,
		ObligationEntryID: 3,
		Kind:              runstate.PhaseWakeResume,
		Phase:             "review",
		PreviousPhase:     "plan",
		WakeOwed:          true,
	})
	acked, ackChanged := runstate.ClearPhaseWakeOwed(resumedVars, resumedRun, 5, "review")
	if !ackChanged {
		t.Fatal("matching ClearPhaseWakeOwed on resumed frame did not report change")
	}
	raw, err := json.Marshal(acked)
	if err != nil {
		t.Fatalf("marshal acked vars: %v", err)
	}
	var reloaded map[string]any
	if err := json.Unmarshal(raw, &reloaded); err != nil {
		t.Fatalf("unmarshal reloaded vars: %v", err)
	}
	recReloaded, ok := runstate.CommittedPhaseWakeFromVars(reloaded, resumedRun)
	if !ok || recReloaded.WakeOwed || recReloaded.EntryID != 5 || recReloaded.ObligationEntryID != 3 || recReloaded.Kind != runstate.PhaseWakeResume || recReloaded.PreviousPhase != "plan" {
		t.Fatalf("reloaded resumed wake = (%+v, %v), want WakeOwed=false EntryID=5 ObligationEntryID=3 Kind=resume PreviousPhase=plan", recReloaded, ok)
	}
}
