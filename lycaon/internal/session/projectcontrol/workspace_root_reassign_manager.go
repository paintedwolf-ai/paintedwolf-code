package projectcontrol

import (
	"context"
	"log/slog"
	"strings"

	"github.com/lycaon/lycaon/internal/bgprocess"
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
	if m.processes != nil {
		sessionIDs := m.projectSessionIDs(ctx, projectID)
		if len(after) == 0 {
			m.stopUnderDetachedRoot(ctx, projectID, sessionIDs, "")
		} else if m.projects != nil {
			if p, err := m.projects.Get(ctx, projectID); err == nil && p != nil {
				if detached, ok := projectroot.RootRefByID(p.SourceRoots(), detachedRootID); ok && strings.TrimSpace(detached.Path) != "" {
					m.stopUnderDetachedRoot(ctx, projectID, sessionIDs, detached.Path)
				}
			}
		}
	}
	replacement := ""
	if r, err := projectroot.PrimaryRoot(after); err == nil {
		replacement = r.ID
	}
	_ = m.sessionStore.ReassignSessionsWorkspaceRoot(ctx, projectID, detachedRootID, replacement)
}

// stopUnderDetachedRoot stops what still runs under a folder that has already left
// the project. The folder stays on disk, so an incomplete stop is only logged.
func (m *Service) stopUnderDetachedRoot(ctx context.Context, projectID string, sessionIDs map[string]struct{}, path string) {
	if err := m.processes.Lifecycle.StopUnderRoot(ctx, projectID, sessionIDs, path, nil, bgprocess.TerminationRootDetached); err != nil {
		slog.WarnContext(ctx, "a program may still run in a detached project folder", "project_id", projectID, "err", err)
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
		_ = m.sessionStore.UpdateSession(ctx, sess.ID, func(s *api.Session) {
			s.WorkspacePath = ""
		})
	}
}
