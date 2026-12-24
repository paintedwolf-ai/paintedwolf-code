package projectcontrol

import (
	"context"

	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/pkg/api"
)

// PromotionWaitsFor names a use of the project that a promotion has to wait for:
// a chat before the end of its coordinator round, or root-bound work.
func (m *Service) PromotionWaitsFor(ctx context.Context, projectID string) (project.PromotionWait, error) {
	deps, err := m.ProjectDependents(ctx, projectID)
	if err != nil {
		return project.PromotionWaitNone, err
	}
	switch {
	case len(deps.Sessions) > 0:
		return project.PromotionWaitChat, nil
	case len(deps.Workers) > 0:
		return project.PromotionWaitWorker, nil
	case len(deps.Overlays) > 0:
		return project.PromotionWaitChanges, nil
	case len(deps.BackgroundProcesses) > 0:
		return project.PromotionWaitCommand, nil
	}
	sessions, err := m.sessionStore.List(ctx)
	if err != nil {
		return project.PromotionWaitNone, err
	}
	for _, sess := range sessions {
		if sess == nil || sess.ProjectID != projectID {
			continue
		}
		if sess.Status == api.SessionStatusBusy || !m.admission.RoundComplete(ctx, sess.ID) {
			return project.PromotionWaitChat, nil
		}
	}
	return project.PromotionWaitNone, nil
}
