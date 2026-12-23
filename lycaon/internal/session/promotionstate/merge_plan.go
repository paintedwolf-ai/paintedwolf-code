package promotionstate

import (
	"context"
	"log/slog"

	"github.com/lycaon/lycaon/internal/overlayplan"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/pkg/api"
)

// PlanSources are the host facts a merge plan reads beyond the previews kept here.
type PlanSources struct {
	// Latest maps the job of each worker's latest result to its names.
	Latest func(ctx context.Context, sessionID string) (map[string]overlayplan.LatestResult, error)
	// Roots are the roots a job's paths are spelled against.
	Roots func(ctx context.Context, task *api.WorkerTask) []projectroot.RootRef
	// Lookup loads a job a stacked result builds on.
	Lookup func(jobID string) (*api.WorkerTask, bool)
	// Accepts reports whether the promoter can read a stacked result.
	Accepts func(task *api.WorkerTask) bool
}

// SetPlanSources names the facts merge plans read.
func (m *Service) SetPlanSources(s PlanSources) { m.planSources = s }

// PlanSources returns the facts merge plans read.
func (m *Service) PlanSources() PlanSources { return m.planSources }

// Plan plans the landing of each worker's latest pending result among tasks.
func (m *Service) Plan(ctx context.Context, sessionID string, tasks []api.WorkerTask, from PlanSources) (overlayplan.Plan, error) {
	if from.Latest == nil {
		return overlayplan.Plan{}, nil
	}
	latest, err := from.Latest(ctx, sessionID)
	if err != nil {
		return overlayplan.Plan{}, err
	}
	src := overlayplan.Sources{
		Latest: latest,
		Preview: func(jobID string) (overlayplan.PreviewSnapshot, bool) {
			order, after, blocked, clean, conflict, ok := m.OverlayPreviewSnapshot(sessionID, jobID)
			return overlayplan.PreviewSnapshot{
				PromoteOrder: order, PromoteAfter: after, BlockedBy: blocked, CleanPaths: clean, ConflictPaths: conflict,
			}, ok
		},
	}
	if roots := from.Roots; roots != nil {
		src.Roots = func(task api.WorkerTask) []projectroot.RootRef { return roots(ctx, &task) }
	}
	if lookup := from.Lookup; lookup != nil {
		src.Lookup = func(jobID string) (api.WorkerTask, bool) {
			task, ok := lookup(jobID)
			if !ok || task == nil {
				return api.WorkerTask{}, false
			}
			return *task, true
		}
	}
	if accepts := from.Accepts; accepts != nil {
		src.Accepts = func(task api.WorkerTask) bool { return accepts(&task) }
	}
	return overlayplan.Build(sessionID, tasks, src), nil
}

// MergePlan plans the landing of each worker's latest pending result.
func (m *Service) MergePlan() func(ctx context.Context, sessionID string, tasks []api.WorkerTask) *api.OverlayMergePlan {
	return func(ctx context.Context, sessionID string, tasks []api.WorkerTask) *api.OverlayMergePlan {
		plan, err := m.Plan(ctx, sessionID, tasks, m.planSources)
		if err != nil {
			slog.WarnContext(ctx, "name results for the merge plan", "session_id", sessionID, "error", err)
			return nil
		}
		if len(plan.Entries) == 0 {
			return nil
		}
		wire := plan.Wire()
		return &wire
	}
}
