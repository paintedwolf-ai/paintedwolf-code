package workeroutcomes_test

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/pkg/api"
)

// I22 (Fourth-review fault 1 & 2): A worker delivering partial(s) and then a
// final complete result with changes to land (summary status "open") clears
// once its changes are landed, rejected, or shelved — with no new user message.
func TestFourthReview_FinalResultWithChangesLandedRejectedOrShelved(t *testing.T) {
	for _, changeState := range []string{"landed", "rejected", "shelved"} {
		t.Run(changeState, func(t *testing.T) {
			rounds := []workeroutcomes.WorkerRoundFact{
				{
					WorkerRecordID: "w-1",
					JobID:          "job-1",
					Round:          1,
					Settled:        true,
					JobStatus:      api.WorkerStatusComplete,
					CheckpointID:   "cp-1",
					NextRound:      2,
					ChangeState:    changeState,
					Result: &api.WorkerResult{
						Status:           string(api.WorkerSummaryStatusOpen),
						NextRound:        2,
						CompletionReport: &api.WorkerCompletionReport{LegStatus: "partial"},
					},
				},
				{
					WorkerRecordID: "w-1",
					JobID:          "job-2",
					Round:          2,
					Settled:        true,
					JobStatus:      api.WorkerStatusComplete,
					CheckpointID:   "cp-2",
					ChangeState:    changeState,
					Result: &api.WorkerResult{
						Status:           string(api.WorkerSummaryStatusOpen),
						CompletionReport: &api.WorkerCompletionReport{LegStatus: "complete"},
					},
				},
			}
			if workeroutcomes.OpenRepair(rounds, false) {
				t.Fatalf("changeState=%s: OpenRepair = true, want false", changeState)
			}
			if workeroutcomes.HasOpenChangesOnSettledWorkers(rounds) {
				t.Fatalf("changeState=%s: HasOpenChangesOnSettledWorkers = true, want false", changeState)
			}
			if !workeroutcomes.BatchReadyForSynthesis(idleBatchReadyState(), rounds, allTerminalProgress(), false, false) {
				t.Fatalf("changeState=%s: BatchReadyForSynthesis = false, want true", changeState)
			}
		})
	}
}

// I38 (Fourth-review fault 3 & 4): Need is read from worker records with no
// transcript or user-message boundary. Every "yes" becomes "no" when the
// coordinator instructs the worker, closes it, or deals with the result.
func TestFourthReview_NeedFromRecordsClearedByInstructCloseOrDeal(t *testing.T) {
	needingCases := []struct {
		name string
		base workeroutcomes.WorkerRoundFact
	}{
		{
			name: "partial_refused",
			base: workeroutcomes.WorkerRoundFact{
				WorkerRecordID: "w-1",
				JobID:          "job-1",
				Round:          1,
				Settled:        true,
				JobStatus:      api.WorkerStatusComplete,
				NextRefused:    api.WorkerRoundNextRefusedResultsWaiting,
				Result: &api.WorkerResult{
					Status:           string(api.WorkerSummaryStatusPartial),
					NextRefused:      api.WorkerRoundNextRefusedResultsWaiting,
					CompletionReport: &api.WorkerCompletionReport{LegStatus: "partial"},
				},
			},
		},
		{
			name: "blocked_no_next",
			base: workeroutcomes.WorkerRoundFact{
				WorkerRecordID: "w-1",
				JobID:          "job-1",
				Round:          1,
				Settled:        true,
				JobStatus:      api.WorkerStatusComplete,
				Result: &api.WorkerResult{
					Status:           string(api.WorkerSummaryStatusPartial),
					CompletionReport: &api.WorkerCompletionReport{LegStatus: "blocked"},
				},
			},
		},
		{
			name: "failed",
			base: workeroutcomes.WorkerRoundFact{
				WorkerRecordID: "w-1",
				JobID:          "job-1",
				Round:          1,
				Settled:        true,
				JobStatus:      api.WorkerStatusFailed,
				ResultID:       "impl#1",
			},
		},
		{
			name: "host_ended",
			base: workeroutcomes.WorkerRoundFact{
				WorkerRecordID: "w-1",
				JobID:          "job-1",
				Round:          1,
				Settled:        true,
				JobStatus:      api.WorkerStatusComplete,
				ResultID:       "impl#1",
				Result: &api.WorkerResult{
					Status:     string(api.WorkerSummaryStatusComplete),
					Provenance: api.WorkerResultProvenanceSpendLimit,
				},
			},
		},
	}
	for _, tc := range needingCases {
		t.Run(tc.name, func(t *testing.T) {
			if len(workeroutcomes.WorkersNeedingCoordinator([]workeroutcomes.WorkerRoundFact{tc.base})) != 1 {
				t.Fatalf("%s: expected worker to need coordinator initially", tc.name)
			}
			// 1. Accounted clears need.
			accounted := tc.base
			accounted.Accounted = true
			if len(workeroutcomes.WorkersNeedingCoordinator([]workeroutcomes.WorkerRoundFact{accounted})) != 0 {
				t.Fatalf("%s: accounting must clear coordinator need", tc.name)
			}
			// 2. Closed clears need.
			closed := tc.base
			closed.WorkerClosed = true
			if len(workeroutcomes.WorkersNeedingCoordinator([]workeroutcomes.WorkerRoundFact{closed})) != 0 {
				t.Fatalf("%s: closing worker must clear coordinator need", tc.name)
			}
			// 3. Instructing (new unsettled round) clears need.
			instructed := []workeroutcomes.WorkerRoundFact{
				tc.base,
				{
					WorkerRecordID: "w-1",
					JobID:          "job-2",
					Round:          2,
					Settled:        false,
					JobStatus:      api.WorkerStatusRunning,
				},
			}
			if len(workeroutcomes.WorkersNeedingCoordinator(instructed)) != 0 {
				t.Fatalf("%s: instructing worker must clear coordinator need", tc.name)
			}
			// P32: StoppedWithWorkLeft stays true even after accounting!
			if !workeroutcomes.WorkerRoundStoppedWithWorkLeft(accounted) {
				t.Fatalf("%s: WorkerRoundStoppedWithWorkLeft = false after accounting, want true", tc.name)
			}
		})
	}
}

// Fourth-review fault 4b: Canceled worker does not need the coordinator.
func TestFourthReview_CanceledWorkerDoesNotNeedCoordinator(t *testing.T) {
	if workeroutcomes.WorkerNeedsCoordinator(api.WorkerSummaryStatusCanceled, "", 0, "") {
		t.Fatal("canceled worker must not need coordinator")
	}
	rounds := []workeroutcomes.WorkerRoundFact{{
		WorkerRecordID: "w-cancel",
		JobID:          "job-cancel",
		Round:          1,
		Settled:        true,
		JobStatus:      api.WorkerStatusCanceled,
		Result:         &api.WorkerResult{Status: string(api.WorkerSummaryStatusCanceled)},
	}}
	if len(workeroutcomes.WorkersNeedingCoordinator(rounds)) != 0 {
		t.Fatal("canceled worker must not appear in WorkersNeedingCoordinator")
	}
	if !workeroutcomes.WorkerRoundStoppedWithWorkLeft(rounds[0]) {
		t.Fatal("canceled worker with no next round is stopped with work left (P32)")
	}
}

// D57 (Fourth-review fault 5): complete with next_round is not assignment complete.
func TestFourthReview_CompleteWithNextRoundIsNotAssignmentComplete(t *testing.T) {
	task := &api.WorkerTask{
		ID:             "job-1",
		WorkerRecordID: "w-1",
		Round:          1,
		Status:         api.WorkerStatusComplete,
		Result: &api.WorkerResult{
			Status:           string(api.WorkerSummaryStatusComplete),
			NextRound:        2,
			CompletionReport: &api.WorkerCompletionReport{LegStatus: "complete"},
		},
	}
	in := workeroutcomes.SummaryInput{
		JobID:          "job-1",
		WorkerRecordID: "w-1",
		Round:          1,
		NextRound:      2,
		Status:         string(api.WorkerSummaryStatusComplete),
		Report:         workercompletion.WorkerCompletionReport{LegStatus: "complete"},
	}
	if workeroutcomes.AssignmentComplete(api.WorkerStatusComplete, api.WorkerSummaryStatusComplete, "complete", false, 2, "") {
		t.Fatal("AssignmentComplete must be false when next_round > 0")
	}
	if workeroutcomes.TaskResultWakesCoordinator(task) {
		t.Fatal("complete with next_round must not wake coordinator (TaskResultWakesCoordinator)")
	}
	if workeroutcomes.SummaryInputWakesCoordinator(in, string(api.WorkerSummaryStatusComplete)) {
		t.Fatal("complete with next_round must not wake coordinator (SummaryInputWakesCoordinator)")
	}
	if workeroutcomes.SummaryInputAssignmentComplete(in, string(api.WorkerSummaryStatusComplete)) {
		t.Fatal("complete with next_round must not report assignment complete")
	}
}

// D57 / I29 (Fourth-review fault 6): A stopped (canceled) worker is done for
// next_worker_done watches.
func TestFourthReview_StoppedWorkerIsDoneForWatch(t *testing.T) {
	rounds := []workeroutcomes.WorkerRoundFact{
		{
			WorkerRecordID: "w-stopped",
			WorkerHandle:   "impl-stopped",
			JobID:          "job-stop-1",
			Round:          1,
			Settled:        true,
			JobStatus:      api.WorkerStatusCanceled,
			Result:         &api.WorkerResult{Status: string(api.WorkerSummaryStatusCanceled)},
		},
	}
	got := workeroutcomes.LatestSettledWorkerRounds(rounds)
	if len(got) != 1 || got[0].JobID != "job-stop-1" || got[0].Status != api.WorkerSummaryStatusCanceled {
		t.Fatalf("LatestSettledWorkerRounds(stopped) = %+v, want job-stop-1 canceled", got)
	}
}

// I29 (Fourth-review fault 7): Earlier unlanded part counts in
// HasWakeablePendingOverlay once the worker has finished (no round running or queued).
func TestFourthReview_EarlierPartOverlayCountsAfterWorkerFinishes(t *testing.T) {
	ctx := context.Background()
	writeScope := &api.TaskScope{Mode: api.TaskScopeModeWrite}
	ledger := &fakeCycleLedger{
		tasks: map[string]*api.WorkerTask{
			"part-1": {
				ID:              "part-1",
				ProjectID:       "p1",
				ParentSessionID: "parent-1",
				WorkerRecordID:  "w-write",
				Round:           1,
				Status:          api.WorkerStatusComplete,
				Scope:           writeScope,
				WorkspaceRoot:   "/tmp/ws",
				MergeStatus:     api.WorkerMergeStatusPending,
				Result: &api.WorkerResult{
					Status:           string(api.WorkerSummaryStatusPartial),
					NextRound:        2,
					CompletionReport: &api.WorkerCompletionReport{LegStatus: "partial"},
				},
			},
			"final-2": {
				ID:              "final-2",
				ProjectID:       "p1",
				ParentSessionID: "parent-1",
				WorkerRecordID:  "w-write",
				Round:           2,
				Status:          api.WorkerStatusComplete,
				Scope:           writeScope,
				Result: &api.WorkerResult{
					Status:           string(api.WorkerSummaryStatusComplete),
					CompletionReport: &api.WorkerCompletionReport{LegStatus: "complete"},
				},
			},
		},
	}
	state := workeroutcomes.NewState(workeroutcomes.StatePorts{Workers: ledger})
	if !state.HasWakeablePendingOverlay(ctx, &api.Session{ID: "parent-1", ProjectID: "p1"}) {
		t.Fatal("HasWakeablePendingOverlay = false, want true for earlier unlanded part after worker finished")
	}
}

// I23 / D20 (Fourth-review fault 8): A finished write worker wakes the
// coordinator even while a sibling worker is still running.
func TestFourthReview_FinishedWriteWorkerWakesWithSiblingRunning(t *testing.T) {
	ctx := context.Background()
	writeScope := &api.TaskScope{Mode: api.TaskScopeModeWrite}
	ledger := &fakeCycleLedger{
		tasks: map[string]*api.WorkerTask{
			"write-done": {
				ID:              "write-done",
				ProjectID:       "p1",
				ParentSessionID: "parent-1",
				WorkerRecordID:  "w-1",
				Round:           1,
				Status:          api.WorkerStatusComplete,
				Scope:           writeScope,
				Result: &api.WorkerResult{
					Status:           string(api.WorkerSummaryStatusComplete),
					CompletionReport: &api.WorkerCompletionReport{LegStatus: "complete"},
				},
			},
			"sibling-running": {
				ID:              "sibling-running",
				ProjectID:       "p1",
				ParentSessionID: "parent-1",
				WorkerRecordID:  "w-2",
				Round:           1,
				Status:          api.WorkerStatusRunning,
				Scope:           writeScope,
			},
		},
	}
	state := workeroutcomes.NewState(workeroutcomes.StatePorts{Workers: ledger})
	if !state.ShouldNudge(ctx, "parent-1", "p1", "write-done") {
		t.Fatal("ShouldNudge = false, want true when write worker finishes while sibling is running")
	}
}

// Decision 064: WorkersNeedingCoordinatorNames exposes worker names (not just
// a count) so host advice such as send_on names workers from WC07's derivation.
func TestDecision064_WorkersNeedingCoordinatorNames(t *testing.T) {
	rounds := []workeroutcomes.WorkerRoundFact{
		{
			WorkerRecordID: "w-1",
			WorkerHandle:   "scout-a",
			JobID:          "job-1",
			Round:          1,
			Settled:        true,
			JobStatus:      api.WorkerStatusComplete,
			Result: &api.WorkerResult{
				Status:           string(api.WorkerSummaryStatusComplete),
				CompletionReport: &api.WorkerCompletionReport{LegStatus: "complete"},
			},
		},
		{
			WorkerRecordID: "w-2",
			WorkerHandle:   "impl-b",
			JobID:          "job-2",
			Round:          1,
			Settled:        true,
			JobStatus:      api.WorkerStatusComplete,
			NextRefused:    api.WorkerRoundNextRefusedResultsWaiting,
			Result: &api.WorkerResult{
				Status:           string(api.WorkerSummaryStatusPartial),
				NextRefused:      api.WorkerRoundNextRefusedResultsWaiting,
				CompletionReport: &api.WorkerCompletionReport{LegStatus: "partial"},
			},
		},
		{
			WorkerRecordID: "w-3",
			WorkerHandle:   "impl-c",
			JobID:          "job-3",
			Round:          1,
			Settled:        true,
			JobStatus:      api.WorkerStatusFailed,
		},
	}
	names := workeroutcomes.WorkersNeedingCoordinatorNames(rounds)
	if len(names) != 2 || names[0] != "impl-b" || names[1] != "impl-c" {
		t.Fatalf("WorkersNeedingCoordinatorNames = %v, want [impl-b impl-c]", names)
	}
}
