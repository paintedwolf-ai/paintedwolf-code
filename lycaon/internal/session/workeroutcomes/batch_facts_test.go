package workeroutcomes_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/pkg/api"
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
	if !workeroutcomes.BatchReadyForSynthesis(state, nil, allTerminalProgress(), false, false) {
		t.Fatal("BatchReady must allow wrap-up when verify is not required")
	}
	if workeroutcomes.OpenRepair(nil, false) {
		t.Fatal("OpenRepair must be false before verify runs")
	}
}

func TestBatchReady_explicitVerifyRequirementWithPass(t *testing.T) {
	state := idleBatchReadyState()
	if !workeroutcomes.BatchReadyForSynthesis(state, nil, allTerminalProgress(), true, true) {
		t.Fatal("BatchReady must be true when host verify passed")
	}
}

func TestOpenRepair_verifyFailed(t *testing.T) {
	state := idleBatchReadyState()
	if workeroutcomes.BatchReadyForSynthesis(state, nil, allTerminalProgress(), true, false) {
		t.Fatal("BatchReady must be false when verify failed")
	}
	if !workeroutcomes.OpenRepair(nil, true) {
		t.Fatal("OpenRepair must be true for failed host verify")
	}
}

func TestBatchReady_allTerminalPreVerifyInlineEdit(t *testing.T) {
	state := idleBatchReadyState()
	snap := progress.Snapshot{Rows: []progress.Row{
		{ID: "p1", State: progress.ProgressStateDone, Label: "implement"},
		{ID: "p2", State: progress.ProgressStatePending, Label: "verify"},
	}}
	if workeroutcomes.BatchReadyForSynthesis(state, nil, snap, true, false) {
		t.Fatal("AllTerminal pre-verify with inline edit must block synthesis")
	}
}

func TestBatchReady_planMissingReadOnlyQA(t *testing.T) {
	state := idleBatchReadyState()
	if workeroutcomes.BatchReadyForSynthesis(state, nil, progress.Snapshot{}, false, false) {
		t.Fatal("BatchReady must be false without a terminal plan")
	}
}

func TestBatchReady_implementerTerminalWithExplicitVerifyRequirement(t *testing.T) {
	rounds := []workeroutcomes.WorkerRoundFact{{
		WorkerRecordID: "w-impl",
		JobID:          "j-impl",
		Round:          1,
		Settled:        true,
		JobStatus:      api.WorkerStatusComplete,
		Result: &api.WorkerResult{
			Status:           string(api.WorkerSummaryStatusComplete),
			CompletionReport: &api.WorkerCompletionReport{LegStatus: "complete", FilesModified: []string{"src/a.go"}},
		},
	}}
	state := idleBatchReadyState()
	if workeroutcomes.BatchReadyForSynthesis(state, rounds, allTerminalProgress(), true, false) {
		t.Fatal("writer worker without host verify pass must block synthesis")
	}
}

func TestBatchReady_canceledWorkerDoesNotNeedCoordinator(t *testing.T) {
	rounds := []workeroutcomes.WorkerRoundFact{{
		WorkerRecordID: "w-cancel",
		JobID:          "j-cancel",
		Round:          1,
		Settled:        true,
		JobStatus:      api.WorkerStatusCanceled,
		Result:         &api.WorkerResult{Status: string(api.WorkerSummaryStatusCanceled)},
	}}
	state := idleBatchReadyState()
	if workeroutcomes.OpenRepair(rounds, false) {
		t.Fatal("canceled worker must not need coordinator")
	}
	if !workeroutcomes.BatchReadyForSynthesis(state, rounds, allTerminalProgress(), false, false) {
		t.Fatal("canceled worker must not wedge BatchReadyForSynthesis")
	}
}

func TestBatchReady_failedWorkerClearedWhenAccounted(t *testing.T) {
	unaccounted := []workeroutcomes.WorkerRoundFact{{
		WorkerRecordID: "w-fail",
		JobID:          "j-fail",
		Round:          1,
		Settled:        true,
		JobStatus:      api.WorkerStatusFailed,
		ResultID:       "fixer#1",
	}}
	state := idleBatchReadyState()
	if !workeroutcomes.OpenRepair(unaccounted, false) {
		t.Fatal("unaccounted failed worker must be flagged as open repair")
	}
	if workeroutcomes.BatchReadyForSynthesis(state, unaccounted, allTerminalProgress(), false, false) {
		t.Fatal("unaccounted failed worker must block BatchReadyForSynthesis")
	}
	accounted := []workeroutcomes.WorkerRoundFact{{
		WorkerRecordID: "w-fail",
		JobID:          "j-fail",
		Round:          1,
		Settled:        true,
		JobStatus:      api.WorkerStatusFailed,
		ResultID:       "fixer#1",
		Accounted:      true,
	}}
	if workeroutcomes.OpenRepair(accounted, false) {
		t.Fatal("accounted failed worker must clear OpenRepair")
	}
	if !workeroutcomes.BatchReadyForSynthesis(state, accounted, allTerminalProgress(), false, false) {
		t.Fatal("accounted failed worker must allow BatchReadyForSynthesis")
	}
}

func TestBatchReady_openDispositionsAndUnsettledRoundsBlockSynthesis(t *testing.T) {
	openChanges := []workeroutcomes.WorkerRoundFact{{
		WorkerRecordID: "w-open",
		JobID:          "j-open",
		Round:          1,
		Settled:        true,
		JobStatus:      api.WorkerStatusComplete,
		CheckpointID:   "cp-1",
		Result: &api.WorkerResult{
			Status:           string(api.WorkerSummaryStatusOpen),
			CompletionReport: &api.WorkerCompletionReport{LegStatus: "complete"},
		},
	}}
	if workeroutcomes.BatchReadyForSynthesis(idleBatchReadyState(), openChanges, allTerminalProgress(), false, false) {
		t.Fatal("open changes must block BatchReadyForSynthesis")
	}

	unsettled := []workeroutcomes.WorkerRoundFact{{
		WorkerRecordID: "w-ask",
		JobID:          "j-ask",
		Round:          1,
		Settled:        false,
		JobStatus:      api.WorkerStatusHeld,
	}}
	if workeroutcomes.BatchReadyForSynthesis(idleBatchReadyState(), unsettled, allTerminalProgress(), false, false) {
		t.Fatal("unsettled held round must block BatchReadyForSynthesis")
	}
}

func TestOpenRepair_partialWithNoNextRound(t *testing.T) {
	rounds := []workeroutcomes.WorkerRoundFact{{
		WorkerRecordID: "w-partial",
		JobID:          "j-partial",
		Round:          1,
		Settled:        true,
		JobStatus:      api.WorkerStatusComplete,
		NextRefused:    api.WorkerRoundNextRefusedResultsWaiting,
		Result: &api.WorkerResult{
			Status:           string(api.WorkerSummaryStatusPartial),
			NextRefused:      api.WorkerRoundNextRefusedResultsWaiting,
			CompletionReport: &api.WorkerCompletionReport{LegStatus: "partial"},
		},
	}}
	if !workeroutcomes.OpenRepair(rounds, false) {
		t.Fatal("partial with next_refused must trigger open repair")
	}
}

func TestFinishedWorkerLegGatesRepairAndSynthesisUntilNextIntent(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		leg           string
		repair, ready bool
	}{
		{"complete", false, true},
		{"partial", true, false},
		{"blocked", true, false},
		{"", false, true},
	} {
		history := []api.Message{
			{Role: api.MessageRoleUser, Content: "add feature"},
			{Role: api.MessageRoleAssistant, WorkerSummary: batchWorkerSummary("j-impl", api.WorkerSummaryStatusComplete, workercompletion.WorkerCompletionReport{LegStatus: tc.leg, Brief: "worker finished"})},
		}
		repair := workeroutcomes.OpenRepairSinceUserIntent(history, false)
		ready := workeroutcomes.BatchReadyForSynthesis(idleBatchReadyState(), history, allTerminalProgress(), false, false)
		if repair != tc.repair || ready != tc.ready {
			t.Fatalf("finished worker leg %q: repair=%t ready=%t; want repair=%t ready=%t", tc.leg, repair, ready, tc.repair, tc.ready)
		}
		history = append(history, api.Message{Role: api.MessageRoleUser, Content: "start another feature"})
		if workeroutcomes.OpenRepairSinceUserIntent(history, false) {
			t.Fatalf("prior leg %q carried repair across user intent", tc.leg)
		}
	}
}
