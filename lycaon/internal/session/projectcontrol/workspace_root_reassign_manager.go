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
		if len(after) == 0 {
			m.stopLeftoverCommands(ctx, projectID, "")
		} else if m.projects != nil {
			if p, err := m.projects.Get(ctx, projectID); err == nil && p != nil {
				if detached, ok := projectroot.RootRefByID(p.SourceRoots(), detachedRootID); ok && strings.TrimSpace(detached.Path) != "" {
					m.stopLeftoverCommands(ctx, projectID, detached.Path)
				}
			}
		}
	}
	replacement := ""
	if r, err := projectroot.PrimaryRoot(after); err == nil {
		replacement = r.ID
	}
	if err := m.sessionStore.ReassignSessionsWorkspaceRoot(ctx, projectID, detachedRootID, replacement); err != nil {
		slog.WarnContext(ctx, "retarget chats of a removed folder", "project_id", projectID, "error", err)
	}
}

// stopLeftoverCommands stops commands under a folder that is already removed.
func (m *Service) stopLeftoverCommands(ctx context.Context, projectID, path string) {
	sessions, err := m.projectSessionIDs(ctx, projectID)
	if err == nil {
		err = m.processes.Lifecycle.StopUnderRoot(ctx, projectID, sessions, path, nil, bgprocess.TerminationRootDetached)
	}
	if err != nil {
		slog.WarnContext(ctx, "stop commands under a removed folder", "project_id", projectID, "error", err)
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
