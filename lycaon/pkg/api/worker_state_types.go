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

// WorkerInstructionStatus describes the queue state of an unread coordinator instruction.
type WorkerInstructionStatus string

const (
	WorkerInstructionStatusQueued WorkerInstructionStatus = "queued"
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
