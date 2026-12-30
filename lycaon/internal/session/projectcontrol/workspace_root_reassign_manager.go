package projectcontrol

import (
	"context"
	"log/slog"
	"strings"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/pkg/api"
)

// ReassignSessionsAfterRootDetach retargets open sessions when a folder root is removed.
func (m *Service) ReassignSessionsAfterRootDetach(ctx context.Context, projectID, detachedRootID string, after []projectroot.RootRef) {
	if m == nil || (m.sessionStore == nil) {
		return
	}
	projectID = strings.TrimSpace(projectID)
	detachedRootID = strings.TrimSpace(detachedRootID)
	if projectID == "" || detachedRootID == "" {
		return
	}
	replacement := ""
	if r, err := projectroot.PrimaryRoot(after); err == nil {
		replacement = r.ID
	}
	if sessions, err := m.sessionStore.List(ctx); err == nil {
		for _, sess := range sessions {
			if sess != nil && sess.ProjectID == projectID && sess.WorkspaceRootID == detachedRootID {
				m.reassignedFromRoot.Store(sess.ID, detachedRootID)
			}
		}
	}
	if err := m.sessionStore.ReassignSessionsWorkspaceRoot(ctx, projectID, detachedRootID, replacement); err != nil {
		slog.WarnContext(ctx, "reassign sessions after root detach", "project_id", projectID, "from_root_id", detachedRootID, "to_root_id", replacement, "err", err)
	}
}

// InvalidateSessionWorkspacePaths clears hydrated workspace paths.
func (m *Service) InvalidateSessionWorkspacePaths(ctx context.Context, projectID string) {
	if m == nil || (m.sessionStore == nil) {
		return
	}
	projectID = strings.TrimSpace(projectID)
	if projectID == "" {
		return
	}
	sessions, err := m.sessionStore.List(ctx)
	if err != nil {
		return
	}
	for _, sess := range sessions {
		if sess == nil || sess.ProjectID != projectID {
			continue
		}
		if err := m.sessionStore.UpdateSession(ctx, sess.ID, func(s *api.Session) {
			s.WorkspacePath = ""
		}); err != nil {
			slog.WarnContext(ctx, "invalidate session workspace path", "project_id", projectID, "session_id", sess.ID, "err", err)
		}
	}
}
