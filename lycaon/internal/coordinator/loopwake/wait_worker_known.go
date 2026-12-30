package loopwake

import (
	"context"
	"errors"

	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

type waitWorkerRecords interface {
	ResolveIdentity(ctx context.Context, actor workerrecords.Actor, name string) (workerrecords.Worker, error)
	RoundByJob(ctx context.Context, jobID string) (workerrecords.Round, bool, error)
}

type waitJobs interface {
	ReadTask(ctx context.Context, id string) (*api.WorkerTask, bool, error)
}

// WaitWorkerKnown reports whether a wait handle names a worker of the session, or a job of it that runs
// no worker round. A worker's settlement is matched by its name, so its raw job id is not a handle.
func WaitWorkerKnown(records waitWorkerRecords, jobs waitJobs) func(ctx context.Context, sessionID, handle string) (bool, error) {
	return func(ctx context.Context, sessionID, handle string) (bool, error) {
		actor := workerrecords.Actor{SessionID: sessionID, Role: workerrecords.RoleCoordinator, PrincipalID: sessionID}
		if _, err := records.ResolveIdentity(ctx, actor, handle); err == nil {
			return true, nil
		} else if !errors.Is(err, workerrecords.ErrWorkerNotFound) {
			return false, err
		}
		if _, hasRound, err := records.RoundByJob(ctx, handle); err != nil || hasRound {
			return false, err
		}
		task, ok, err := jobs.ReadTask(ctx, handle)
		if err != nil || !ok {
			return false, err
		}
		return task.ParentSessionID == sessionID, nil
	}
}
