package projectcontrol

import (
	"context"

	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/pkg/api"
)

// PromotionWaitsFor names a use of the project that a promotion has to wait for:
// a chat before the end of its coordinator round or with a message still to run,
// or root-bound work.
func (m *Service) PromotionWaitsFor(ctx context.Context, projectID string) (project.PromotionWait, error) {
	deps, err := m.ProjectDependents(ctx, projectID)
	if err != nil {
		return project.PromotionWaitNone, err
	}
	if wait := deps.waitsFor(); wait != project.PromotionWaitNone {
		return wait, nil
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
		if m.prompts == nil {
			continue
		}
		pending, err := m.prompts.ReadPromptPending(ctx, sess.ID)
		if err != nil {
			return project.PromotionWaitNone, err
		}
		if pending {
			return project.PromotionWaitChat, nil
		}
	}
	return project.PromotionWaitNone, nil
}
