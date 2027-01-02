package app

import (
	"context"
	"time"

	"github.com/lycaon/lycaon/internal/app/sessions"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/worker"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// newBlockedPrerequisites lists waiting jobs whose prerequisite can no longer be
// met, for their coordinators' attention.
func newBlockedPrerequisites(database *db.Store, runtime *sessions.Runtime) *worker.BlockedPrerequisites {
	return &worker.BlockedPrerequisites{
		List:   db.New(database).WorkerPrerequisiteStates,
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
	}
	if checkpoints, ok := runtime.Checkpoints.(*hitl.Checkpoints); ok {
		quiet.AwaitingApproval = func(ctx context.Context, childSessionID string) bool {
			pending, err := checkpoints.ListPending(ctx, childSessionID, nil)
			return err == nil && len(pending) > 0
		}
	}
	return quiet
}
