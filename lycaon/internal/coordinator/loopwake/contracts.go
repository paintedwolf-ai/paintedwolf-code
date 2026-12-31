package loopwake

import (
	"context"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/pkg/api"
)

type WorkflowDomains struct {
	Runs        WorkflowRuns
	Approvals   WorkflowApprovals
	Obligations WorkflowObligations
}
type WorkflowRuns interface {
	ActiveBySession(context.Context, string) (*api.WorkflowRun, error)
	GetScaffoldVars(context.Context, string) (map[string]any, error)
}
type WorkflowApprovals interface {
	HumanApprovalAwaiting(context.Context, string) (bool, error)
}
type WorkflowObligations interface {
	HostObligationHeld(context.Context, string) (bool, error)
	HostObligationHoldKinds(context.Context, string) []string
}
type LoopDeps struct {
	DetachDispatch         func(context.Context) context.Context
	RunPrompt              func(ctx context.Context, in HostWakeActionableInput) (*promptresult.Result, error)
	RunWaitResume          func(ctx context.Context, sessionID string, delivery WaitDelivery) (*promptresult.Result, error)
	OnRecoveredWaitFailure func(ctx context.Context, failure RecoveredWaitFailure) error
	GetSession             func(ctx context.Context, sessionID string) (*api.Session, error)
	Limits                 func(context.Context, *api.Session) (settings.SessionLimits, error)
	WorkflowSource         *WorkflowDomains
	// HasMessage reports whether a chat holds a message. An error means it could
	// not be read.
	HasMessage           func(ctx context.Context, sessionID, messageID string) (bool, error)
	QueueInform          func(ctx context.Context, sessionID string, inform anchor.ID, env anchor.Envelope)
	IsCoordinatorSession func(ctx context.Context, sess *api.Session) bool
	// ParentWorkerReading is the only worker-state source; without it every
	// worker read is unknown.
	ParentWorkerReading ParentWorkerReading
	HostWakeActionable  func(ctx context.Context, in HostWakeActionableInput) (api.WakeReason, error)
	// PublishWaitLease brackets an armed host-mover sleep as a session activity lease.
	PublishWaitLease func(ctx context.Context, sessionID string, lease WaitLease)
	LoopWakeSignalDeps
	LoopProcessDeps
}

type LoopWakeSignalDeps struct {
	HostTurnBlocked           func(context.Context, string) bool
	HostTurnBlockedStatus     func(context.Context, string) (bool, error)
	IsEscalated               func(sessionID string) bool
	CoordinatorFrame          inject.CoordinatorTurnFrameSource
	BoardWillForceInject      func(ctx context.Context, sess *api.Session, run api.CoordinatorRunContext) bool
	HasQueuedKick             func(sessionID, kickID string) bool
	WorkflowObligationsOpen   func(ctx context.Context, sessionID string) (bool, error)
	HostWakeOverlayPromoteDue func(ctx context.Context, sessionID string) (bool, error)
	// WorkerName names the worker whose round a job runs, which is how
	// waits address workers.
	WorkerName func(ctx context.Context, jobID string) (string, error)
	// ObserveCompletion is the one reader of whether a job still owes the
	// coordinator a wake, and of the attempt that owes it, for both live
	// admission and restart recovery. An error means live state could not be
	// read; the wake is kept for retry. Nil defaults to owed.
	ObserveCompletion func(ctx context.Context, sessionID, jobID string) (workeroutcomes.CompletionObservation, error)
	ScanCycleOpen     func(ctx context.Context, sessionID string) bool
	// OnStateNeedsRepair is called once when a session's state was read and
	// cannot be used until it is repaired. A store that does not answer is
	// asked again instead.
	OnStateNeedsRepair func(ctx context.Context, sessionID string, err error)
}

type LoopProcessDeps struct {
	ProcessRunning func(sessionID string, handles []string) bool
	ProcessState   func(sessionID, handle string) (known, running bool)
	ProcessSubject func(sessionID, handle string) string
	ObserveProcess func(sessionID, handle string)
	// ProcessReport returns the published account of an ended process job;
	// false until its completion is published.
	ProcessReport func(sessionID, handle string) (report string, published bool)
	// ProcessEndedSince returns the first process job that ended since a time and
	// what was published of it.
	ProcessEndedSince              func(ctx context.Context, sessionID string, since time.Time) (handle, report string, ended bool, err error)
	DropPendingKicksForBatchSeq    func(sessionID string, batchSeq int)
	DropPendingKicksBeforeBatchSeq func(sessionID string, liveSeq int)
	OnLoopQuiescent                func(ctx context.Context, sessionID string)
}
