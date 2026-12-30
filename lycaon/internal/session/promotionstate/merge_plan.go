package promotionstate

import (
	"context"
	"errors"

	"github.com/lycaon/lycaon/internal/overlayplan"
	"github.com/lycaon/lycaon/pkg/api"
)

var errLatestResultsUnavailable = errors.New("session latest results source unavailable")

// LatestResults maps the job of each worker's latest result to its names.
type LatestResults func(ctx context.Context, sessionID string) (map[string]overlayplan.LatestResult, error)

// SetLatestResults names the results the merge plan covers.
func (m *Service) SetLatestResults(fn LatestResults) { m.latestResults = fn }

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
			return nil, nil
		}
		cp := plan
		return &cp, nil
	}
}
