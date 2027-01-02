package chats

import (
	"context"
	"time"

	"github.com/lycaon/lycaon/pkg/api"
)

// Get returns a session by ID.
func (m *Service) Get(ctx context.Context, id string) (*api.Session, error) {
	return m.sessionStore.Get(ctx, id)
}

// HasActiveProjectSessions reports whether a project has unarchived active sessions.
func (m *Service) HasActiveProjectSessions(ctx context.Context, projectID string, activeSince time.Time) (bool, error) {
	if m == nil || (m.sessionStore == nil) {
		return false, nil
	}
	return m.sessionStore.HasActiveProjectSessions(ctx, projectID, activeSince)
}
