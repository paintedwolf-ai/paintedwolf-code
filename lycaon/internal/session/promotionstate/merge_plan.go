package promotionstate

import (
	"context"
	"errors"

	"github.com/lycaon/lycaon/internal/overlayplan"
	"github.com/lycaon/lycaon/pkg/api"
)

var (
	errLatestResultsUnavailable         = errors.New("session latest results source unavailable")
	errLatestResultForWorkerUnavailable = errors.New("worker latest result source unavailable")
)

// LatestResults maps the job of each worker's latest result to its names.
type LatestResults func(ctx context.Context, sessionID string) (map[string]overlayplan.LatestResult, error)

// LatestResultForWorker maps the job of one worker's latest result to its names
// without reading sibling workers.
type LatestResultForWorker func(ctx context.Context, sessionID, workerID string) (map[string]overlayplan.LatestResult, error)

// SetLatestResults names the results the merge plan covers.
func (m *Service) SetLatestResults(fn LatestResults) { m.latestResults = fn }

// SetLatestResultForWorker names the single-worker result lookup used for scoped worker reads.
func (m *Service) SetLatestResultForWorker(fn LatestResultForWorker) { m.latestResultForWorker = fn }

// MergePlan plans the landing of each worker's latest pending result.
func (m *Service) MergePlan() func(ctx context.Context, sessionID string, tasks []api.WorkerTask) (*api.OverlayMergePlan, error) {
	return func(ctx context.Context, sessionID string, tasks []api.WorkerTask) (*api.OverlayMergePlan, error) {
		if m.latestResults == nil {
			return nil, errLatestResultsUnavailable
		}
		latest, err := m.latestResults(ctx, sessionID)
		if err != nil {
			return nil, err
		}
		return m.buildMergePlan(sessionID, tasks, latest), nil
	}
}

// MergePlanForWorker plans the landing of one worker's latest pending result
// without reading sibling workers.
func (m *Service) MergePlanForWorker() func(ctx context.Context, sessionID, workerID string, tasks []api.WorkerTask) (*api.OverlayMergePlan, error) {
	return func(ctx context.Context, sessionID, workerID string, tasks []api.WorkerTask) (*api.OverlayMergePlan, error) {
		if m.latestResultForWorker == nil {
			return nil, errLatestResultForWorkerUnavailable
		}
		latest, err := m.latestResultForWorker(ctx, sessionID, workerID)
		if err != nil {
			return nil, err
		}
		return m.buildMergePlan(sessionID, tasks, latest), nil
	}
}

func (m *Service) buildMergePlan(sessionID string, tasks []api.WorkerTask, latest map[string]overlayplan.LatestResult) *api.OverlayMergePlan {
	plan := overlayplan.Build(sessionID, tasks, func(sid, jobID string) (overlayplan.PreviewSnapshot, bool) {
		order, after, blocked, clean, conflict, ok := m.OverlayPreviewSnapshot(sid, jobID)
		if !ok {
			return overlayplan.PreviewSnapshot{}, false
		}
		return overlayplan.PreviewSnapshot{
			PromoteOrder:  order,
			PromoteAfter:  after,
			BlockedBy:     blocked,
			CleanPaths:    clean,
			ConflictPaths: conflict,
		}, true
	}, latest)
	if plan.PendingCount == 0 {
		return nil
	}
	cp := plan
	return &cp
}
