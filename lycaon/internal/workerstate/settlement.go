package workerstate

// NextRefusal is why a round called for at settlement was not admitted.
type NextRefusal string

const (
	RefusalNone              NextRefusal = ""
	RefusalSpendLimit        NextRefusal = "spend_limit"
	RefusalWorkflowStopped   NextRefusal = "workflow_stopped"
	RefusalApprovalWithdrawn NextRefusal = "approval_withdrawn"
	RefusalResultsWaiting    NextRefusal = "results_waiting"
	RefusalResultUnsealed    NextRefusal = "result_unsealed"
	RefusalWriteOverlap      NextRefusal = "write_overlap"
)

// AllNextRefusals lists the closed set of settlement refusal codes currently
// active in the decision table.
var AllNextRefusals = []NextRefusal{
	RefusalSpendLimit,
	RefusalWorkflowStopped,
	RefusalApprovalWithdrawn,
	RefusalResultsWaiting,
	RefusalResultUnsealed,
	RefusalWriteOverlap,
}

// RoundStartedBy values produced by settlement decisions.
const (
	SettlementStartedByContinuation = "continuation"
	SettlementStartedByInstruction  = "instruction"
)

// ResultProvenanceCompleteLeg is the only provenance that represents the
// worker's own accepted report.
const ResultProvenanceCompleteLeg = "complete_leg"

// SettlementFacts are the typed host facts inspected when a round settles.
type SettlementFacts struct {
	// JobCanceled is true when the job ended canceled or cancellation was requested.
	JobCanceled bool
	// JobFailed is true when the job ended failed.
	JobFailed bool
	// Asking is true when the job suspended on a pending decision.
	Asking bool
	// Provenance is the host-recorded origin of the result (WorkerSummaryOutcome.Provenance).
	Provenance string
	// LegStatus is the accepted report's leg_status ("complete", "partial", or "blocked").
	LegStatus string
	// OutstandingInstructions is the count of unshown coordinator instructions.
	OutstandingInstructions int
	// WorkerClosed is true when the worker is closed.
	WorkerClosed bool
	// WorkerRecovering is true when the worker is in recovery.
	WorkerRecovering bool
	// StopRequested is true when a stop was requested on the worker.
	StopRequested bool
	// ChangedFiles is true when the round produced workspace changes to seal.
	ChangedFiles bool
	// ResultSealed is true when ChangedFiles is false, or a checkpoint was
	// published or an overlay was captured.
	ResultSealed bool
	// Refusal is any pre-checked policy refusal (spend_limit, workflow_stopped,
	// approval_withdrawn, write_overlap).
	Refusal NextRefusal
	// ResultsAhead is the worker's configured bound on unhandled results.
	ResultsAhead int
	// UnhandledResults is the count of the worker's results neither accounted
	// for nor landed, rejected, or shelved (including the result settling now).
	UnhandledResults int
}

// SettlementDecision is the host's decision on what follows a settled round.
type SettlementDecision struct {
	AdmitNext bool
	StartedBy string
	Refused   NextRefusal
}

// DecideSettlement is the single decision table for what follows a settled
// worker round. Only a non-canceled, non-failed job with an accepted
// complete_leg report counts as delivered; cancellation wins over any report.
func DecideSettlement(f SettlementFacts) SettlementDecision {
	if f.Asking || f.JobCanceled || f.JobFailed || f.StopRequested {
		return SettlementDecision{}
	}
	if f.Provenance != ResultProvenanceCompleteLeg {
		return SettlementDecision{}
	}
	var startedBy string
	switch f.LegStatus {
	case "partial":
		startedBy = SettlementStartedByContinuation
	case "complete", "blocked":
		if f.OutstandingInstructions > 0 {
			startedBy = SettlementStartedByInstruction
		}
	default:
		return SettlementDecision{}
	}
	if startedBy == "" {
		return SettlementDecision{}
	}
	if f.WorkerClosed || f.WorkerRecovering {
		return SettlementDecision{}
	}
	if f.ChangedFiles && !f.ResultSealed {
		return SettlementDecision{Refused: RefusalResultUnsealed}
	}
	if f.Refusal != RefusalNone {
		return SettlementDecision{Refused: f.Refusal}
	}
	if f.OutstandingInstructions == 0 && f.UnhandledResults > f.ResultsAhead {
		return SettlementDecision{Refused: RefusalResultsWaiting}
	}
	return SettlementDecision{AdmitNext: true, StartedBy: startedBy}
}
