package api

// WorkerState is a worker's derived state.
type WorkerState string

const (
	WorkerStatePlanned    WorkerState = "planned"
	WorkerStateWaiting    WorkerState = "waiting"
	WorkerStateWorking    WorkerState = "working"
	WorkerStateAsking     WorkerState = "asking"
	WorkerStateDelivered  WorkerState = "delivered"
	WorkerStateIdle       WorkerState = "idle"
	WorkerStateFailed     WorkerState = "failed"
	WorkerStateRecovering WorkerState = "recovering"
	WorkerStateClosed     WorkerState = "closed"
)

// WorkerStateReason qualifies a worker's state.
type WorkerStateReason string

const (
	WorkerStateReasonQueued            WorkerStateReason = "queued"
	WorkerStateReasonParked            WorkerStateReason = "parked"
	WorkerStateReasonApprovalWait      WorkerStateReason = "approval_wait"
	WorkerStateReasonPrerequisite      WorkerStateReason = "prerequisite"
	WorkerStateReasonResultUnaccounted WorkerStateReason = "result_unaccounted"
	WorkerStateReasonChangesUnresolved WorkerStateReason = "changes_unresolved"
	WorkerStateReasonNoReport          WorkerStateReason = "no_report"
	WorkerStateReasonRecoveryRequired  WorkerStateReason = "recovery_required"
	WorkerStateReasonWithdrawn         WorkerStateReason = "withdrawn"
	WorkerStateReasonSessionUnusable   WorkerStateReason = "session_unusable"
)

// WorkerResultDisposition is what became of a worker's latest result.
type WorkerResultDisposition string

const (
	WorkerResultUnaccounted WorkerResultDisposition = "unaccounted"
	WorkerResultAccounted   WorkerResultDisposition = "accounted"
	WorkerResultOpen        WorkerResultDisposition = "open"
	WorkerResultLanded      WorkerResultDisposition = "landed"
	WorkerResultRejected    WorkerResultDisposition = "rejected"
	WorkerResultShelved     WorkerResultDisposition = "shelved"
)

// WorkerMessageSenderRole names the authenticated role of a worker message sender.
type WorkerMessageSenderRole string

const (
	WorkerMessageSenderCoordinator WorkerMessageSenderRole = "coordinator"
	WorkerMessageSenderWorker      WorkerMessageSenderRole = "worker"
	WorkerMessageSenderPerson      WorkerMessageSenderRole = "person"
	WorkerMessageSenderHost        WorkerMessageSenderRole = "host"
)

// WorkerInstructionStatus describes whether a coordinator instruction reached a round.
type WorkerInstructionStatus string

const (
	WorkerInstructionStatusApplied    WorkerInstructionStatus = "applied"
	WorkerInstructionStatusQueued     WorkerInstructionStatus = "queued"
	WorkerInstructionStatusNotApplied WorkerInstructionStatus = "not_applied"
)

// WorkerRoundStartedBy names what caused a worker round to start.
type WorkerRoundStartedBy string

const (
	WorkerRoundStartedByDispatch     WorkerRoundStartedBy = "dispatch"
	WorkerRoundStartedByInstruction  WorkerRoundStartedBy = "instruction"
	WorkerRoundStartedByContinuation WorkerRoundStartedBy = "continuation"
)

// WorkerRoundNextRefused names why a next round called for at settlement was not admitted.
type WorkerRoundNextRefused string

const (
	WorkerRoundNextRefusedSpendLimit         WorkerRoundNextRefused = "spend_limit"
	WorkerRoundNextRefusedWorkflowStopped    WorkerRoundNextRefused = "workflow_stopped"
	WorkerRoundNextRefusedApprovalWithdrawn  WorkerRoundNextRefused = "approval_withdrawn"
	WorkerRoundNextRefusedResultsWaiting     WorkerRoundNextRefused = "results_waiting"
	WorkerRoundNextRefusedResultUnsealed     WorkerRoundNextRefused = "result_unsealed"
	WorkerRoundNextRefusedWriteOverlap       WorkerRoundNextRefused = "write_overlap"
	WorkerRoundNextRefusedCoordinationDenied WorkerRoundNextRefused = "coordination_denied"
)

// WorkerResultOperation names an operation the host admits on a settled round's result.
type WorkerResultOperation string

const (
	WorkerResultOpPreview WorkerResultOperation = "preview"
	WorkerResultOpPromote WorkerResultOperation = "promote"
	WorkerResultOpReject  WorkerResultOperation = "reject"
	WorkerResultOpShelve  WorkerResultOperation = "shelve"
	WorkerResultOpReview  WorkerResultOperation = "review"
	WorkerResultOpAccount WorkerResultOperation = "account"
)

// WorkerResultProvenance names the host-recorded origin of a worker result.
type WorkerResultProvenance string

const (
	WorkerResultProvenanceCompleteLeg       WorkerResultProvenance = "complete_leg"
	WorkerResultProvenanceCancelCompleteLeg WorkerResultProvenance = "cancel_complete_leg"
	WorkerResultProvenanceDecisionPending   WorkerResultProvenance = "decision_pending"
	WorkerResultProvenanceStopped           WorkerResultProvenance = "stopped"
	WorkerResultProvenanceReportMissing     WorkerResultProvenance = "report_missing"
	WorkerResultProvenanceSpendLimit        WorkerResultProvenance = "spend_limit"
)
