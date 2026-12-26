package worker

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/pkg/api"
)

// ParentReadStore serves bounded, parent-scoped worker generation and
// unresolved outcome/overlay reads.
type ParentReadStore struct {
	store *SQLStore
}

// BoundedParentReads exposes the queue's parent-scoped bounded read store so
// ledger-only callers (workeroutcomes, workeradmission, observation) resolve
// bounded queries and parent generation fencing without silent global fallback.
func (q *SQLQueue) BoundedParentReads() any {
	if q == nil {
		return nil
	}
	return q.ParentReads
}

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
func (p *ParentReadStore) ParentGeneration(ctx context.Context, parentSessionID string) (int64, error) {
	if p == nil || p.store == nil {
		return 0, nil
	}
	return p.store.ParentGeneration(ctx, parentSessionID)
}

// ListPendingOutcomesForParent returns only this parent session's terminal or
// decision-held jobs whose outcome delivery is still pending.
func (p *ParentReadStore) ListPendingOutcomesForParent(ctx context.Context, projectID, parentSessionID string) ([]api.WorkerTask, error) {
	if p == nil || p.store == nil {
		return nil, nil
	}
	projectID = strings.TrimSpace(projectID)
	parentSessionID = strings.TrimSpace(parentSessionID)
	if projectID == "" || parentSessionID == "" {
		return nil, nil
	}
	ids, err := p.store.queries.ListPendingWorkerOutcomeIDsByParent(ctx, db.ListPendingWorkerOutcomeIDsByParentParams{
		ProjectID:       projectID,
		ParentSessionID: db.NullString(parentSessionID),
	})
	if err != nil {
		return nil, err
	}
	var out []api.WorkerTask
	var unread unreadOutcomesError
	for _, id := range ids {
		task, ok, err := p.store.pendingOutcome(ctx, id)
		if err != nil {
			unread = append(unread, unreadOutcome{jobID: id, cause: err})
		} else if ok {
			out = append(out, *task)
		}
	}
	if len(unread) > 0 {
		return out, unread
	}
	return out, nil
}

// ListPendingOverlaysForParent returns only this parent session's completed
// write jobs whose isolated overlay still awaits a merge decision.
func (p *ParentReadStore) ListPendingOverlaysForParent(ctx context.Context, projectID, parentSessionID string) ([]api.WorkerTask, error) {
	if p == nil || p.store == nil {
		return nil, nil
	}
	projectID = strings.TrimSpace(projectID)
	parentSessionID = strings.TrimSpace(parentSessionID)
	if projectID == "" || parentSessionID == "" {
		return nil, nil
	}
	ids, err := p.store.queries.ListPendingWorkerOverlayIDsByParent(ctx, db.ListPendingWorkerOverlayIDsByParentParams{
		ProjectID:       projectID,
		ParentSessionID: db.NullString(parentSessionID),
	})
	if err != nil {
		return nil, err
	}
	return p.hydrateJobIDs(ctx, ids)
}

func (p *ParentReadStore) hydrateJobIDs(ctx context.Context, ids []string) ([]api.WorkerTask, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	out := make([]api.WorkerTask, 0, len(ids))
	for _, id := range ids {
		task, found, err := p.store.readTask(ctx, id)
		if err != nil {
			return nil, err
		}
		if found && task != nil {
			out = append(out, *task)
		}
	}
	return out, nil
}
