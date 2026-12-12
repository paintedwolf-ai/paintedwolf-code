package worker

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/pkg/api"
)

// ParentGeneration returns the durable monotonic worker-state generation for
// parentSessionID. Existing parents with no recorded mutations return 0.
func (s *SQLStore) ParentGeneration(ctx context.Context, parentSessionID string) (int64, error) {
	if s == nil || s.queries == nil {
		return 0, nil
	}
	parentSessionID = strings.TrimSpace(parentSessionID)
	if parentSessionID == "" {
		return 0, nil
	}
	return s.queries.GetWorkerParentGeneration(ctx, parentSessionID)
}

// ParentGeneration returns the durable monotonic worker-state generation for
// parentSessionID.
func (q *SQLQueue) ParentGeneration(ctx context.Context, parentSessionID string) (int64, error) {
	if q == nil || q.store == nil {
		return 0, nil
	}
	return q.store.ParentGeneration(ctx, parentSessionID)
}

// ListPendingOutcomesForParent returns only this parent session's terminal or
// decision-held jobs whose outcome delivery is still pending.
func (q *SQLQueue) ListPendingOutcomesForParent(ctx context.Context, projectID, parentSessionID string) ([]api.WorkerTask, error) {
	if q == nil || q.store == nil {
		return nil, nil
	}
	projectID = strings.TrimSpace(projectID)
	parentSessionID = strings.TrimSpace(parentSessionID)
	if projectID == "" || parentSessionID == "" {
		return nil, nil
	}
	ids, err := q.store.queries.ListPendingWorkerOutcomeIDsByParent(ctx, db.ListPendingWorkerOutcomeIDsByParentParams{
		ProjectID:       projectID,
		ParentSessionID: db.NullString(parentSessionID),
	})
	if err != nil {
		return nil, err
	}
	return q.hydrateJobIDs(ctx, ids)
}

// ListPendingOverlaysForParent returns only this parent session's completed
// write jobs whose isolated overlay still awaits a merge decision.
func (q *SQLQueue) ListPendingOverlaysForParent(ctx context.Context, projectID, parentSessionID string) ([]api.WorkerTask, error) {
	if q == nil || q.store == nil {
		return nil, nil
	}
	projectID = strings.TrimSpace(projectID)
	parentSessionID = strings.TrimSpace(parentSessionID)
	if projectID == "" || parentSessionID == "" {
		return nil, nil
	}
	ids, err := q.store.queries.ListPendingWorkerOverlayIDsByParent(ctx, db.ListPendingWorkerOverlayIDsByParentParams{
		ProjectID:       projectID,
		ParentSessionID: db.NullString(parentSessionID),
	})
	if err != nil {
		return nil, err
	}
	return q.hydrateJobIDs(ctx, ids)
}

func (q *SQLQueue) hydrateJobIDs(ctx context.Context, ids []string) ([]api.WorkerTask, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	out := make([]api.WorkerTask, 0, len(ids))
	for _, id := range ids {
		task, found, err := q.store.readTask(ctx, id)
		if err != nil {
			return nil, err
		}
		if found && task != nil {
			out = append(out, *task)
		}
	}
	return out, nil
}
