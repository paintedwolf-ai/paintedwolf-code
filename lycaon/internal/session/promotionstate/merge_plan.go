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

// ResultFiles returns the composed changed paths that landing task would apply.
type ResultFiles func(ctx context.Context, task *api.WorkerTask) (overlayplan.ResultFiles, error)

// PrerequisiteResolver classifies a preview prerequisite job ID from stored
// dispositions before display handles are assembled.
type PrerequisiteResolver func(ctx context.Context, sessionID, jobID string, latest map[string]overlayplan.LatestResult) (overlayplan.PrerequisiteResolution, error)

// SetLatestResults names the results the merge plan covers.
func (m *Service) SetLatestResults(fn LatestResults) { m.latestResults = fn }

// SetResultFiles supplies the single composed result-files builder shared with landing.
func (m *Service) SetResultFiles(fn ResultFiles) { m.resultFiles = fn }

// SetPrerequisiteResolver supplies disposition-backed prerequisite resolution for previews.
func (m *Service) SetPrerequisiteResolver(fn PrerequisiteResolver) { m.prerequisite = fn }

// MergePlan plans the landing of each worker's latest pending result.
// It returns (nil, nil) when there is no pending plan and (nil, err) when the
// underlying worker state or result files could not be read.
func (m *Service) MergePlan() func(ctx context.Context, sessionID string, tasks []api.WorkerTask) (*api.OverlayMergePlan, error) {
	return func(ctx context.Context, sessionID string, tasks []api.WorkerTask) (*api.OverlayMergePlan, error) {
		if m.latestResults == nil {
			return nil, errLatestResultsUnavailable
		}
		latest, err := m.latestResults(ctx, sessionID)
		if err != nil {
			return nil, err
		}
		var filesFn func(task api.WorkerTask) (overlayplan.ResultFiles, error)
		if m.resultFiles != nil {
			filesFn = func(task api.WorkerTask) (overlayplan.ResultFiles, error) {
				t := task
				return m.resultFiles(ctx, &t)
			}
		}
		var prereqFn func(jobID string) (overlayplan.PrerequisiteResolution, error)
		if m.prerequisite != nil {
			prereqFn = func(jobID string) (overlayplan.PrerequisiteResolution, error) {
				return m.prerequisite(ctx, sessionID, jobID, latest)
			}
		}
		plan, err := overlayplan.Build(sessionID, tasks, overlayplan.Inputs{
			Preview: func(sid, jobID string) (overlayplan.PreviewSnapshot, bool) {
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
			},
			Latest:       latest,
			ResultFiles:  filesFn,
			Prerequisite: prereqFn,
		})
		if err != nil {
			return nil, err
		}
		if plan.PendingCount == 0 {
			return nil, nil
		}
		cp := plan
		return &cp, nil
	}
}
