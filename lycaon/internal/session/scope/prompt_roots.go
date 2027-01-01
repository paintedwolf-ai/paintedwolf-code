package scope

import (
	"context"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/pkg/api"
)

// PromptRootRows builds the workspace root rows used by prompt assembly: rows
// carry label, path, is_primary, and is_active (matched by the session's
// active root ID, so a worker branch path in WorkspacePath still marks the
// active root), capped at the prompt collection limit. The returns are the
// rows, the root count, the active root path, and the omitted row count.
func (m *Service) PromptRootRows(ctx context.Context, sess *api.Session) ([]map[string]any, int, string, int, error) {
	if m == nil || sess == nil {
		return nil, 0, "", 0, nil
	}
	p, err := m.project(ctx, sess.ProjectID)
	if err != nil {
		return nil, 0, "", 0, err
	}
	refs, err := m.checkedWorktreeRoots(ctx, sess, p.SourceRoots())
	if err != nil {
		return nil, 0, "", 0, err
	}
	if m.folders != nil {
		if refs, err = m.folders(ctx, sess, refs); err != nil {
			return nil, 0, "", 0, err
		}
	}
	rows, omitted := prompts.WorkspaceRootRows(refs, sess.WorkspaceRootID)
	activePath := ""
	if r, err := projectroot.ActiveRoot(refs, sess.WorkspaceRootID); err == nil {
		activePath = r.Path
	} else if r, err := projectroot.PrimaryRoot(refs); err == nil {
		activePath = r.Path
	}
	if confine.PathObservationRestricted(activePath) {
		activePath = ""
	}
	return rows, len(refs), activePath, omitted, nil
}

// HasFolder reports whether a session's turns have a folder to work in. It
// counts as PromptRootRows does, without looking at a worktree.
func (m *Service) HasFolder(ctx context.Context, sess *api.Session) (bool, error) {
	if m == nil || sess == nil {
		return false, nil
	}
	p, err := m.project(ctx, sess.ProjectID)
	if err != nil {
		return false, err
	}
	refs := p.SourceRoots()
	if m.folders != nil && len(refs) > 0 {
		if refs, err = m.folders(ctx, sess, refs); err != nil {
			return false, err
		}
	}
	return len(refs) > 0, nil
}
