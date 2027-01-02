package naming

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/curationctx"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func (m *Service) SessionFromPrompt(ctx context.Context, sess *wire.Session, promptText string) {
	if m == nil || m.sessionStore == nil || sess == nil {
		return
	}
	text := strings.TrimSpace(promptText)
	if text == "" || sess.IsWorkerChild() {
		return
	}
	current, err := m.sessionStore.Get(ctx, sess.ID)
	if err != nil || current == nil || strings.TrimSpace(current.Title) != "" {
		return
	}
	projectDir, err := m.roots.SettingsPath(ctx, sess)
	if err != nil {
		return
	}
	titleCtx := curationctx.WithSession(ctx, curationctx.Session{
		SessionID:       sess.ID,
		OwnerPersonID:   sess.OwnerPersonID,
		ParentSessionID: sess.ParentSessionID,
		ProjectID:       sess.ProjectID,
		ProjectDir:      projectDir,
	})
	title := NameSession(titleCtx, m.namer(sess, "session_title", projectDir), text)
	if title == "" {
		return
	}
	updated, err := m.sessionStore.UpdateTitleIfUnset(ctx, sess.ID, title)
	if err != nil || !updated {
		return
	}
	m.observeTitle(ctx, sess, title)
}

// observeTitle tells presence of a stored title; the title's session event
// commits with it through the outbox.
func (m *Service) observeTitle(ctx context.Context, sess *wire.Session, title string) {
	if m == nil || m.presence == nil || sess == nil {
		return
	}
	m.presence.ObserveSession(ctx, wire.SessionEvent{ID: sess.ID, ProjectID: sess.ProjectID, Title: title})
}
