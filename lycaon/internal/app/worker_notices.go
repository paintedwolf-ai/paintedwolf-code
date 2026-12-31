package app

import (
	"context"
	"time"

	"github.com/lycaon/lycaon/internal/app/sessions"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerrecords"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// newBlockedPrerequisites lists waiting jobs whose prerequisite can no longer be
// met, for their coordinators' attention.
func newBlockedPrerequisites(database *db.Store, tasks worker.WorkerTasks, runtime *sessions.Runtime) *worker.BlockedPrerequisites {
	queries := db.New(database)
	return &worker.BlockedPrerequisites{
		List: func(ctx context.Context) ([]worker.BlockedPrerequisite, error) {
			rows, err := queries.ListBlockedWorkerPrerequisites(ctx)
			out := make([]worker.BlockedPrerequisite, 0, len(rows))
			for _, r := range rows {
				out = append(out, worker.BlockedPrerequisite{ConsumerJobID: r.ConsumerID, ProducerJobID: r.ProducerJobID, BlockingJobID: r.BlockingJobID, Reason: r.Reason})
			}
			return out, err
		},
		Jobs:   tasks,
		Notify: runtime.Manager.Coordinator.Workers.PrerequisiteBlocked,
	}
}

// newQuietRounds measures working rounds against their turns' durable progress.
func newQuietRounds(database *db.Store, tasks worker.WorkerTasks, runtime *sessions.Runtime, cfg worker.WorkersConfig) *worker.QuietRounds {
	queries := db.New(database)
	quiet := &worker.QuietRounds{
		Jobs: func(ctx context.Context) ([]wire.WorkerTask, error) {
			return tasks.List(ctx, "", wire.WorkerStatusPending, wire.WorkerStatusRunning)
		},
		Progress: func(ctx context.Context, childSessionID string) (time.Time, error) {
			raw, err := queries.GetLatestTurnProgressForSession(ctx, childSessionID)
			if err != nil || raw == "" {
				return time.Time{}, err
			}
			return db.ParseTime(raw)
		},
		PauseEnded: func(ctx context.Context, runID string) time.Time {
			raw, err := queries.GetLatestWorkflowResumeAt(ctx, runID)
			if err != nil || raw == "" {
				return time.Time{}
			}
			at, err := db.ParseTime(raw)
			if err != nil {
				return time.Time{}
			}
			return at
		},
		Notify: runtime.Manager.Coordinator.Workers.RoundNotice,
		After:  cfg.RoundPolicy().QuietNoticeAfter,
		Waiting: func(ctx context.Context, task *wire.WorkerTask) bool {
			pending, err := workerops.PrerequisitePending(ctx, func(ctx context.Context, id string) (workerrecords.ProducerState, error) {
				return workerrecords.ProducerStateFromQueries(ctx, queries, id)
			}, tasks.ReadTask, *task)
			// A quiet notice for a worker that may be waiting would mislead, so an unread prerequisite counts as waiting.
			return err != nil || pending
		},
	}
	if checkpoints, ok := runtime.Checkpoints.(*hitl.Checkpoints); ok {
		quiet.AwaitingApproval = func(ctx context.Context, childSessionID string) bool {
			pending, err := checkpoints.ListPending(ctx, childSessionID, nil)
			return err == nil && len(pending) > 0
		}
	}
	return quiet
}
