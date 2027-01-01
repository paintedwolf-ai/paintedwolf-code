package stopping

import (
	"context"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/queue"
	"github.com/lycaon/lycaon/internal/session/chats"
	"github.com/lycaon/lycaon/internal/session/draftqueue"
	"github.com/lycaon/lycaon/internal/session/execution"
	"github.com/lycaon/lycaon/internal/session/lifecycle"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/pkg/api"
)

type Sessions interface {
	Get(ctx context.Context, id string) (*api.Session, error)
	SessionTreeMembers(ctx context.Context, rootID string) ([]store.SessionTreeMember, error)
	SetSessionIdle(ctx context.Context, id string, disposition api.SessionIdleDisposition) error
}

type Submissions interface {
	CancelQueuedPromptSubmissions(ctx context.Context, ids []string) error
	InterruptPromptSubmissionsBySession(ctx context.Context, sessionID string) error
	InterruptRunningPromptSubmissionsBySession(ctx context.Context, sessionID string) error
	ListQueuedUserPromptSubmissions(ctx context.Context, sessionID string) ([]store.PromptSubmission, error)
	OpenedReceipts(ctx context.Context, sessionID, submissionID string) ([]string, error)
	ReturnStoppedPromptSubmissions(ctx context.Context, sessionID string, holds func(inputJSON string) bool) ([]string, error)
}

// Service drains stopped runtimes before recording workflow and idle boundaries.
type Service struct {
	sessionStore         Sessions
	submissionStore      Submissions
	transcript           Transcript
	gate                 *lifecycle.State
	execution            *execution.Lifetime
	chats                *chats.Service
	queue                *queue.Store
	drafts               *draftqueue.Service
	Recovery             *execution.Recovery
	status               *execution.Status
	runtime              *coordinator.Runtime
	Workers              WorkerAbort
	workflowStop         WorkflowStop
	checkpointStop       CheckpointStop
	watchStop            WatchStop
	stopEnded            func(context.Context)
	recordStop           RecordStop
	progress             progress.Store
	promptNotRestored    string
	turnReleaseTimeout   time.Duration
	workerReleaseTimeout time.Duration
	stopped              func(ctx context.Context, rootSessionID string)
}

func New(sessionStore Sessions, submissionStore Submissions, transcript Transcript, gate *lifecycle.State, execution *execution.Lifetime, chats *chats.Service, queue *queue.Store, drafts *draftqueue.Service, interruptions *execution.Recovery, status *execution.Status) *Service {
	return &Service{
		sessionStore: sessionStore, submissionStore: submissionStore, transcript: transcript,
		gate:                 gate,
		execution:            execution,
		chats:                chats,
		queue:                queue,
		drafts:               drafts,
		Recovery:             interruptions,
		status:               status,
		turnReleaseTimeout:   DefaultTurnReleaseTimeout,
		workerReleaseTimeout: DefaultWorkerReleaseTimeout,
	}
}
func (m *Service) SetWorkers(workers WorkerAbort)              { m.Workers = workers }
func (m *Service) SetCoordinator(runtime *coordinator.Runtime) { m.runtime = runtime }

// SetStopped sets what hears a chat whose stop has ended.
func (m *Service) SetStopped(fn func(ctx context.Context, rootSessionID string)) { m.stopped = fn }
func (m *Service) SetProgress(progress progress.Store)                           { m.progress = progress }
func (m *Service) SetTurnReleaseTimeout(timeout time.Duration)                   { m.turnReleaseTimeout = timeout }
func (m *Service) SetWorkerReleaseTimeout(timeout time.Duration)                 { m.workerReleaseTimeout = timeout }
func (m *Service) QueueChecklistReconcileNudge(ctx context.Context, id string) {
	if m == nil || m.progress == nil || m.runtime == nil {
		return
	}
	snapshot, err := m.progress.Snapshot(ctx, id)
	if err != nil || !snapshot.HasOpenSteps() {
		return
	}
	m.runtime.Anchors().Emit(ctx, id, anchor.ProgressStale, anchor.Envelope{Vars: map[string]any{"pending": snapshot.OpenStepCount()}})
}
