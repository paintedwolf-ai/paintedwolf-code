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

// WorkerMessageReadState describes whether a message's complete body reached its recipient's model.
type WorkerMessageReadState string

const (
	WorkerMessageReadStateRead    WorkerMessageReadState = "read"
	WorkerMessageReadStateUnread  WorkerMessageReadState = "unread"
	WorkerMessageReadStateBlocked WorkerMessageReadState = "blocked"
)

// WorkerMessageBlockReason describes why a message could not be shown whole to its recipient.
type WorkerMessageBlockReason string

const (
	WorkerMessageBlockReasonScreened WorkerMessageBlockReason = "screened"
)

// WorkerReplyState describes the lifecycle state of a message's reply request.
type WorkerReplyState string

const (
	WorkerReplyStateWaiting  WorkerReplyState = "waiting"
	WorkerReplyStateAnswered WorkerReplyState = "answered"
	WorkerReplyStateEnded    WorkerReplyState = "ended"
)

// WorkerMessageKind tells an instruction, which directs its worker, from a note,
// which only informs.
type WorkerMessageKind string

const (
	WorkerMessageKindInstruction WorkerMessageKind = "instruction"
	WorkerMessageKindNote        WorkerMessageKind = "note"
)

// WorkerRoundStartedBy names what caused a worker round to start.
type WorkerRoundStartedBy string

const (
	WorkerRoundStartedByDispatch     WorkerRoundStartedBy = "dispatch"
	WorkerRoundStartedByInstruction  WorkerRoundStartedBy = "instruction"
	WorkerRoundStartedByContinuation WorkerRoundStartedBy = "continuation"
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
