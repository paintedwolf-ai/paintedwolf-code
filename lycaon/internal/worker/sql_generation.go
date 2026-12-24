package worker

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/pkg/api"
)

// ParentGeneration returns the durable monotonic worker-state generation of a
// parent session. A parent with no recorded change has generation 0.
func (r *TaskReads) ParentGeneration(ctx context.Context, parentSessionID string) (int64, error) {
	parentSessionID = strings.TrimSpace(parentSessionID)
	if parentSessionID == "" {
		return 0, nil
	}
	return r.store.queries.GetWorkerParentGeneration(ctx, parentSessionID)
}

// ListPendingOutcomesForParent returns only this parent session's terminal or
// decision-held jobs whose outcome delivery is still pending.
func (r *TaskReads) ListPendingOutcomesForParent(ctx context.Context, projectID, parentSessionID string) ([]api.WorkerTask, error) {
	projectID = strings.TrimSpace(projectID)
	parentSessionID = strings.TrimSpace(parentSessionID)
	if projectID == "" || parentSessionID == "" {
		return nil, nil
	}
	ids, err := r.store.queries.ListPendingWorkerOutcomeIDsByParent(ctx, db.ListPendingWorkerOutcomeIDsByParentParams{
		ProjectID:       projectID,
		ParentSessionID: db.NullString(parentSessionID),
	})
	if err != nil {
		return nil, err
	}
	return r.hydrateJobIDs(ctx, ids)
}

// ListPendingOverlaysForParent returns only this parent session's completed
// write jobs whose isolated overlay still awaits a merge decision.
func (r *TaskReads) ListPendingOverlaysForParent(ctx context.Context, projectID, parentSessionID string) ([]api.WorkerTask, error) {
	projectID = strings.TrimSpace(projectID)
	parentSessionID = strings.TrimSpace(parentSessionID)
	if projectID == "" || parentSessionID == "" {
		return nil, nil
	}
	ids, err := r.store.queries.ListPendingWorkerOverlayIDsByParent(ctx, db.ListPendingWorkerOverlayIDsByParentParams{
		ProjectID:       projectID,
		ParentSessionID: db.NullString(parentSessionID),
	})
	if err != nil {
		return nil, err
	}
	return r.hydrateJobIDs(ctx, ids)
}

func (r *TaskReads) hydrateJobIDs(ctx context.Context, ids []string) ([]api.WorkerTask, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	out := make([]api.WorkerTask, 0, len(ids))
	for _, id := range ids {
		task, found, err := r.store.readTask(ctx, id)
		if err != nil {
			return nil, err
		}
		if found && task != nil {
			out = append(out, *task)
		}
	}
	return out, nil
}
