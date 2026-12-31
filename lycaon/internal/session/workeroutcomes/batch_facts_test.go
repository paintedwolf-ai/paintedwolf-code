package workeroutcomes_test

import (
	"github.com/lycaon/lycaon/internal/workerstate"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
)

func idleBatchReadyState() surface.ImplementSessionState {
	return surface.ImplementSessionState{
		WorkersInFlight:   0,
		PendingOverlayIDs: []string{},
	}
}

func allTerminalProgress() progress.Snapshot {
	return progress.Snapshot{Rows: []progress.Row{
		{ID: "p1", State: progress.ProgressStateDone, Label: "implement"},
		{ID: "p2", State: progress.ProgressStateDone, Label: "verify"},
	}}
}

func TestBatchReady_verifyNotRequiredAllowsWrapup(t *testing.T) {
	state := idleBatchReadyState()
	if !workeroutcomes.BatchReadyForSynthesis(state, workeroutcomes.ParentReading{Known: true}, allTerminalProgress(), false, false) {
		t.Fatal("BatchReady must allow wrap-up when verify is not required")
	}
	if workeroutcomes.OpenRepair(workeroutcomes.ParentReading{Known: true}, false) {
		t.Fatal("OpenRepair must be false before verify runs")
	}
}

func TestBatchReady_explicitVerifyRequirementWithPass(t *testing.T) {
	state := idleBatchReadyState()
	if !workeroutcomes.BatchReadyForSynthesis(state, workeroutcomes.ParentReading{Known: true}, allTerminalProgress(), true, true) {
		t.Fatal("BatchReady must be true when host verify passed")
	}
}

func TestOpenRepair_verifyFailed(t *testing.T) {
	state := idleBatchReadyState()
	if workeroutcomes.BatchReadyForSynthesis(state, workeroutcomes.ParentReading{Known: true}, allTerminalProgress(), true, false) {
		t.Fatal("BatchReady must be false when verify failed")
	}
	if !workeroutcomes.OpenRepair(workeroutcomes.ParentReading{Known: true}, true) {
		t.Fatal("OpenRepair must be true for failed host verify")
	}
}

func TestBatchReady_allTerminalPreVerifyInlineEdit(t *testing.T) {
	state := idleBatchReadyState()
	snap := progress.Snapshot{Rows: []progress.Row{
		{ID: "p1", State: progress.ProgressStateDone, Label: "implement"},
		{ID: "p2", State: progress.ProgressStatePending, Label: "verify"},
	}}
	if workeroutcomes.BatchReadyForSynthesis(state, workeroutcomes.ParentReading{Known: true}, snap, true, false) {
		t.Fatal("AllTerminal pre-verify with inline edit must block synthesis")
	}
}

func TestBatchReady_planMissingReadOnlyQA(t *testing.T) {
	state := idleBatchReadyState()
	if workeroutcomes.BatchReadyForSynthesis(state, workeroutcomes.ParentReading{Known: true}, progress.Snapshot{}, false, false) {
		t.Fatal("BatchReady must be false without a terminal plan")
	}
}

// Changes waiting to land hold synthesis until the worker is closed.
func TestPendingChangesOfAnOpenWorkerHoldSynthesis(t *testing.T) {
	for _, closed := range []bool{false, true} {
		reading := readingOf(workeroutcomes.CoordinatorNeed{Standing: workerstate.StandingComplete})
		reading.Workers[0].Overlay = workeroutcomes.OverlayPending
		reading.Workers[0].Closed = closed
		if got := workeroutcomes.BatchReadyForSynthesis(idleBatchReadyState(), reading, allTerminalProgress(), false, false); got != closed {
			t.Fatalf("closed %v: ready for synthesis = %v", closed, got)
		}
	}
}
