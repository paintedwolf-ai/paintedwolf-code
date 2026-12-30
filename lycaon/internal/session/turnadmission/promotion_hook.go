package turnadmission

import (
	"context"
	"strings"
)

type promotionHook func(ctx context.Context, projectID string)

// SetPromotion wires what goes on with a waiting promotion once the project may
// be free.
func (m *Service) SetPromotion(fn promotionHook) {
	if m == nil {
		return
	}
	m.promotionHook = fn
}

// MaybePromote is ProjectWorkEnded for the project of a session.
func (m *Service) MaybePromote(ctx context.Context, sessionID string) {
	if m == nil || m.promotionHook == nil || (m.sessionStore == nil || m.submissionStore == nil) {
		return
	}
	sess, err := m.sessionStore.Get(ctx, sessionID)
	if err != nil || sess == nil {
		return
	}
	m.ProjectWorkEnded(ctx, sess.ProjectID)
}

// ProjectWorkEnded reports the end of something that kept the project in use.
func (m *Service) ProjectWorkEnded(ctx context.Context, projectID string) {
	projectID = strings.TrimSpace(projectID)
	if m == nil || m.promotionHook == nil || projectID == "" {
		return
	}
	m.promotionHook(context.WithoutCancel(ctx), projectID)
}
