package observation

import (
	"context"

	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
)

type Sessions interface {
	ReadExecutionState(ctx context.Context, root string) (store.ExecutionState, error)
}

type Submissions interface {
	GetPromptSubmission(ctx context.Context, id string) (*store.PromptSubmission, error)
}
type Admission interface{ PromptExecutionActive(string) bool }
type Nudges interface {
	ContinuationPending(context.Context, string) bool
}

type Service struct {
	sessionStore    Sessions
	submissionStore Submissions
	admission       Admission
	nudges          Nudges
	workers         workeroutcomes.CycleLedger
	checkpoints     ExecutionCheckpointSource
}

func New(sessionStore Sessions, submissionStore Submissions, admission Admission, nudges Nudges) *Service {
	return &Service{sessionStore: sessionStore, submissionStore: submissionStore, admission: admission, nudges: nudges}
}
func (m *Service) SetWorkers(workers workeroutcomes.CycleLedger) { m.workers = workers }
