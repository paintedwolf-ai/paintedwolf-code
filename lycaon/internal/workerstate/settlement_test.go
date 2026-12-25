package workerstate_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

type settlementRow struct {
	name  string
	facts workerstate.SettlementFacts
	want  workerstate.SettlementDecision
}

var (
	noNext    = workerstate.SettlementDecision{}
	admitCont = workerstate.SettlementDecision{AdmitNext: true, StartedBy: api.WorkerRoundStartedByContinuation}
	admitInst = workerstate.SettlementDecision{AdmitNext: true, StartedBy: api.WorkerRoundStartedByInstruction}
)

func checkSettlementRows(t *testing.T, rows []settlementRow) {
	t.Helper()
	for _, tc := range rows {
		t.Run(tc.name, func(t *testing.T) {
			got := workerstate.DecideSettlement(tc.facts)
			if got != tc.want {
				t.Fatalf("DecideSettlement(%+v) = %+v, want %+v", tc.facts, got, tc.want)
			}
		})
	}
}

// A delivered round is followed by what the worker's own verdict and its
// outstanding instructions call for.
func TestDecideSettlementFollowsTheWorkersReport(t *testing.T) {
	checkSettlementRows(t, []settlementRow{
		{
			name:  "partial_delivered_clean_admits_continuation",
			facts: workerstate.SettlementFacts{Provenance: api.WorkerResultProvenanceCompleteLeg, LegStatus: "partial"},
			want:  admitCont,
		},
		{
			name:  "partial_delivered_sealed_write_admits_continuation",
			facts: workerstate.SettlementFacts{Provenance: api.WorkerResultProvenanceCompleteLeg, LegStatus: "partial", ChangedFiles: true, ResultSealed: true},
			want:  admitCont,
		},
		{
			name:  "partial_delivered_with_instructions_still_continuation",
			facts: workerstate.SettlementFacts{Provenance: api.WorkerResultProvenanceCompleteLeg, LegStatus: "partial", OutstandingInstructions: 2},
			want:  admitCont,
		},
		{
			name:  "complete_delivered_without_instructions_stops",
			facts: workerstate.SettlementFacts{Provenance: api.WorkerResultProvenanceCompleteLeg, LegStatus: "complete"},
			want:  noNext,
		},
		{
			name:  "complete_delivered_with_instructions_admits_instruction",
			facts: workerstate.SettlementFacts{Provenance: api.WorkerResultProvenanceCompleteLeg, LegStatus: "complete", OutstandingInstructions: 1},
			want:  admitInst,
		},
		{
			name:  "blocked_delivered_without_instructions_stops",
			facts: workerstate.SettlementFacts{Provenance: api.WorkerResultProvenanceCompleteLeg, LegStatus: "blocked"},
			want:  noNext,
		},
		{
			name:  "blocked_delivered_with_instructions_admits_instruction",
			facts: workerstate.SettlementFacts{Provenance: api.WorkerResultProvenanceCompleteLeg, LegStatus: "blocked", OutstandingInstructions: 1},
			want:  admitInst,
		},
		{
			name:  "unknown_leg_status_stops",
			facts: workerstate.SettlementFacts{Provenance: api.WorkerResultProvenanceCompleteLeg, LegStatus: "", OutstandingInstructions: 1},
			want:  noNext,
		},
	})
}

// A round the host, a failure or a cancellation ended is followed by nothing,
// whatever report it holds.
func TestDecideSettlementHostEndingsAdmitNothing(t *testing.T) {
	checkSettlementRows(t, []settlementRow{
		{
			name:  "canceled_with_partial_report_never_admits",
			facts: workerstate.SettlementFacts{JobCanceled: true, Provenance: api.WorkerResultProvenanceCompleteLeg, LegStatus: "partial", OutstandingInstructions: 1},
			want:  noNext,
		},
		{
			name:  "failed_with_partial_report_never_admits",
			facts: workerstate.SettlementFacts{JobFailed: true, Provenance: api.WorkerResultProvenanceCompleteLeg, LegStatus: "partial", OutstandingInstructions: 1},
			want:  noNext,
		},
		{
			name:  "stop_requested_with_partial_report_never_admits",
			facts: workerstate.SettlementFacts{StopRequested: true, Provenance: api.WorkerResultProvenanceCompleteLeg, LegStatus: "partial", OutstandingInstructions: 1},
			want:  noNext,
		},
		{
			name:  "cancel_complete_leg_provenance_never_admits",
			facts: workerstate.SettlementFacts{Provenance: api.WorkerResultProvenanceCancelCompleteLeg, LegStatus: "partial", OutstandingInstructions: 1},
			want:  noNext,
		},
		{
			name:  "stopped_provenance_never_admits",
			facts: workerstate.SettlementFacts{Provenance: api.WorkerResultProvenanceStopped, LegStatus: "partial"},
			want:  noNext,
		},
		{
			name:  "report_missing_provenance_never_admits",
			facts: workerstate.SettlementFacts{Provenance: api.WorkerResultProvenanceReportMissing, LegStatus: "partial"},
			want:  noNext,
		},
		{
			name:  "spend_limit_provenance_never_admits",
			facts: workerstate.SettlementFacts{Provenance: api.WorkerResultProvenanceSpendLimit, LegStatus: "partial"},
			want:  noNext,
		},
		{
			name:  "decision_pending_provenance_never_admits",
			facts: workerstate.SettlementFacts{Provenance: api.WorkerResultProvenanceDecisionPending, LegStatus: "partial"},
			want:  noNext,
		},
		{
			name:  "empty_provenance_never_admits",
			facts: workerstate.SettlementFacts{Provenance: "", LegStatus: "partial"},
			want:  noNext,
		},
		{
			name:  "closed_worker_stops_without_refusal",
			facts: workerstate.SettlementFacts{Provenance: api.WorkerResultProvenanceCompleteLeg, LegStatus: "partial", WorkerClosed: true, Refusal: api.WorkerRoundNextRefusedSpendLimit},
			want:  noNext,
		},
	})
}

// A round the verdict calls for is refused for a recorded reason, in a fixed
// order, and only a round without a coordinator act is bound by results_ahead.
func TestDecideSettlementRecordsRefusals(t *testing.T) {
	checkSettlementRows(t, []settlementRow{
		{
			name:  "unsealed_changes_refused_result_unsealed_over_policy",
			facts: workerstate.SettlementFacts{Provenance: api.WorkerResultProvenanceCompleteLeg, LegStatus: "partial", ChangedFiles: true, ResultSealed: false, Refusal: api.WorkerRoundNextRefusedSpendLimit},
			want:  workerstate.SettlementDecision{Refused: api.WorkerRoundNextRefusedResultUnsealed},
		},
		{
			name:  "spend_limit_refusal_recorded",
			facts: workerstate.SettlementFacts{Provenance: api.WorkerResultProvenanceCompleteLeg, LegStatus: "partial", Refusal: api.WorkerRoundNextRefusedSpendLimit},
			want:  workerstate.SettlementDecision{Refused: api.WorkerRoundNextRefusedSpendLimit},
		},
		{
			name:  "workflow_stopped_refusal_recorded",
			facts: workerstate.SettlementFacts{Provenance: api.WorkerResultProvenanceCompleteLeg, LegStatus: "partial", Refusal: api.WorkerRoundNextRefusedWorkflowStopped},
			want:  workerstate.SettlementDecision{Refused: api.WorkerRoundNextRefusedWorkflowStopped},
		},
		{
			name:  "approval_withdrawn_refusal_recorded",
			facts: workerstate.SettlementFacts{Provenance: api.WorkerResultProvenanceCompleteLeg, LegStatus: "complete", OutstandingInstructions: 1, Refusal: api.WorkerRoundNextRefusedApprovalWithdrawn},
			want:  workerstate.SettlementDecision{Refused: api.WorkerRoundNextRefusedApprovalWithdrawn},
		},
		{
			name:  "write_overlap_refusal_recorded",
			facts: workerstate.SettlementFacts{Provenance: api.WorkerResultProvenanceCompleteLeg, LegStatus: "blocked", OutstandingInstructions: 1, Refusal: api.WorkerRoundNextRefusedWriteOverlap},
			want:  workerstate.SettlementDecision{Refused: api.WorkerRoundNextRefusedWriteOverlap},
		},
		{
			name:  "results_waiting_when_unhandled_exceeds_results_ahead",
			facts: workerstate.SettlementFacts{Provenance: api.WorkerResultProvenanceCompleteLeg, LegStatus: "partial", ResultsAhead: 2, UnhandledResults: 3},
			want:  workerstate.SettlementDecision{Refused: api.WorkerRoundNextRefusedResultsWaiting},
		},
		{
			name:  "results_ahead_equal_to_unhandled_still_admits",
			facts: workerstate.SettlementFacts{Provenance: api.WorkerResultProvenanceCompleteLeg, LegStatus: "partial", ResultsAhead: 2, UnhandledResults: 2},
			want:  admitCont,
		},
		{
			name:  "outstanding_instruction_bypasses_results_waiting",
			facts: workerstate.SettlementFacts{Provenance: api.WorkerResultProvenanceCompleteLeg, LegStatus: "partial", OutstandingInstructions: 1, ResultsAhead: 0, UnhandledResults: 5},
			want:  admitCont,
		},
		{
			name:  "policy_refusal_precedes_results_waiting",
			facts: workerstate.SettlementFacts{Provenance: api.WorkerResultProvenanceCompleteLeg, LegStatus: "partial", Refusal: api.WorkerRoundNextRefusedSpendLimit, ResultsAhead: 0, UnhandledResults: 5},
			want:  workerstate.SettlementDecision{Refused: api.WorkerRoundNextRefusedSpendLimit},
		},
	})
}

// A stopped round is followed only by instructions sent after the stop, however
// it ended.
func TestDecideSettlementStoppedRound(t *testing.T) {
	checkSettlementRows(t, []settlementRow{
		{
			name:  "delivered_after_stop_with_post_stop_instruction_admits_instruction",
			facts: workerstate.SettlementFacts{StopRequested: true, Provenance: api.WorkerResultProvenanceCompleteLeg, LegStatus: "partial", PostStopInstructions: 1},
			want:  admitInst,
		},
		{
			name:  "failed_after_stop_with_post_stop_instruction_admits_instruction",
			facts: workerstate.SettlementFacts{JobFailed: true, StopRequested: true, PostStopInstructions: 1},
			want:  admitInst,
		},
		{
			name:  "canceled_by_stop_with_post_stop_instruction_admits_instruction",
			facts: workerstate.SettlementFacts{JobCanceled: true, StopRequested: true, Provenance: api.WorkerResultProvenanceStopped, PostStopInstructions: 1},
			want:  admitInst,
		},
		{
			name:  "canceled_by_stop_with_closeout_and_post_stop_instruction_admits_instruction",
			facts: workerstate.SettlementFacts{JobCanceled: true, StopRequested: true, Provenance: api.WorkerResultProvenanceCancelCompleteLeg, LegStatus: "partial", PostStopInstructions: 1},
			want:  admitInst,
		},
		{
			name:  "canceled_by_stop_with_only_pre_stop_instructions_stops",
			facts: workerstate.SettlementFacts{JobCanceled: true, StopRequested: true, Provenance: api.WorkerResultProvenanceStopped, OutstandingInstructions: 2, PostStopInstructions: 0},
			want:  noNext,
		},
		{
			name:  "canceled_without_stop_requested_never_admits",
			facts: workerstate.SettlementFacts{JobCanceled: true, StopRequested: false, PostStopInstructions: 1},
			want:  noNext,
		},
		{
			name:  "canceled_by_stop_with_post_stop_instruction_closed_worker_stops",
			facts: workerstate.SettlementFacts{JobCanceled: true, StopRequested: true, PostStopInstructions: 1, WorkerClosed: true},
			want:  noNext,
		},
		{
			name:  "canceled_by_stop_with_post_stop_instruction_records_refusal",
			facts: workerstate.SettlementFacts{JobCanceled: true, StopRequested: true, PostStopInstructions: 1, Refusal: api.WorkerRoundNextRefusedSpendLimit},
			want:  workerstate.SettlementDecision{Refused: api.WorkerRoundNextRefusedSpendLimit},
		},
		{
			name:  "canceled_by_stop_with_post_stop_instruction_bypasses_results_waiting",
			facts: workerstate.SettlementFacts{JobCanceled: true, StopRequested: true, PostStopInstructions: 1, ResultsAhead: 0, UnhandledResults: 5},
			want:  admitInst,
		},
	})
}

func TestDecideSettlementAllWireRefusalsStop(t *testing.T) {
	for _, ref := range api.AllWorkerRoundNextRefusedValues() {
		got := workerstate.DecideSettlement(workerstate.SettlementFacts{
			Provenance: api.WorkerResultProvenanceCompleteLeg,
			LegStatus:  "partial",
			Refusal:    ref,
		})
		want := workerstate.SettlementDecision{Refused: ref}
		if got != want {
			t.Fatalf("DecideSettlement(refusal=%q) = %+v, want %+v", ref, got, want)
		}
	}
}
