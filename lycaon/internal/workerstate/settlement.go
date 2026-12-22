package workerstate

import "github.com/lycaon/lycaon/pkg/api"

// AllNextRefusals lists the closed set of settlement refusal codes currently
// active in the decision table.
var AllNextRefusals = []api.WorkerRoundNextRefused{
	api.WorkerRoundNextRefusedSpendLimit,
	api.WorkerRoundNextRefusedWorkflowStopped,
	api.WorkerRoundNextRefusedApprovalWithdrawn,
	api.WorkerRoundNextRefusedResultsWaiting,
	api.WorkerRoundNextRefusedResultUnsealed,
	api.WorkerRoundNextRefusedWriteOverlap,
}

// SettlementFacts are the typed host facts inspected when a round settles.
// A suspended (asking) job parks in needs_decision without settling, and a job
// committing under a live claim token cannot be in recovering state, so neither
// appears as a settlement input.
type SettlementFacts struct {
	// JobCanceled is true when the job ended canceled or cancellation was requested.
	JobCanceled bool
	// JobFailed is true when the job ended failed.
	JobFailed bool
	// Provenance is the host-recorded origin of the result (WorkerSummaryOutcome.Provenance).
	Provenance api.WorkerResultProvenance
	// LegStatus is the accepted report's leg_status ("complete", "partial", or "blocked").
	LegStatus string
	// OutstandingInstructions is the count of unshown coordinator instructions.
	OutstandingInstructions int
	// WorkerClosed is true when the worker is closed.
	WorkerClosed bool
	// StopRequested is true when a stop was requested on the worker.
	StopRequested bool
	// ChangedFiles is true when the round produced workspace changes to seal.
	ChangedFiles bool
	// ResultSealed is true when ChangedFiles is false, or a checkpoint was
	// published or an overlay was captured.
	ResultSealed bool
	// Refusal is any pre-checked policy refusal (spend_limit, workflow_stopped,
	// approval_withdrawn, write_overlap).
	Refusal api.WorkerRoundNextRefused
	// ResultsAhead is the worker's configured bound on unhandled results.
	ResultsAhead int
	// UnhandledResults is the count of the worker's results neither accounted
	// for nor landed, rejected, or shelved (including the result settling now).
	UnhandledResults int
}

// SettlementDecision is the host's decision on what follows a settled round.
type SettlementDecision struct {
	AdmitNext bool
	StartedBy api.WorkerRoundStartedBy
	Refused   api.WorkerRoundNextRefused
}

// DecideSettlement is the single decision table for what follows a settled
// worker round. Only a non-canceled, non-failed job with an accepted
// complete_leg report counts as delivered; cancellation wins over any report.
func DecideSettlement(f SettlementFacts) SettlementDecision {
	if f.JobCanceled || f.JobFailed || f.StopRequested {
		return SettlementDecision{}
	}
	if f.Provenance != api.WorkerResultProvenanceCompleteLeg {
		return SettlementDecision{}
	}
	var startedBy api.WorkerRoundStartedBy
	switch f.LegStatus {
	case "partial":
		startedBy = api.WorkerRoundStartedByContinuation
	case "complete", "blocked":
		if f.OutstandingInstructions > 0 {
			startedBy = api.WorkerRoundStartedByInstruction
		}
	default:
		return SettlementDecision{}
	}
	if startedBy == "" {
		return SettlementDecision{}
	}
	if f.WorkerClosed {
		return SettlementDecision{}
	}
	if f.ChangedFiles && !f.ResultSealed {
		return SettlementDecision{Refused: api.WorkerRoundNextRefusedResultUnsealed}
	}
	if f.Refusal != "" {
		return SettlementDecision{Refused: f.Refusal}
	}
	if f.OutstandingInstructions == 0 && f.UnhandledResults > f.ResultsAhead {
		return SettlementDecision{Refused: api.WorkerRoundNextRefusedResultsWaiting}
	}
	return SettlementDecision{AdmitNext: true, StartedBy: startedBy}
}
