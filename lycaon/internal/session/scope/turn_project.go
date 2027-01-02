package scope

import (
	"context"

	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectcontrib"
	"github.com/lycaon/lycaon/pkg/api"
)

type turnProjectKey struct{ service *Service }

type turnProject struct {
	id, sessionID, active string
	project               *project.Project
	overlay               project.OverlayResolution
}

func (p *turnProject) matches(sess *api.Session) bool {
	return p.id == sess.ProjectID && p.sessionID == sess.ID && p.active == sess.WorkspaceRootID
}

// WithOverlays resolves the turn's project and checkout after project admission.
// Prompt, model and limits must use the same paths, including after a move.
func (m *Service) WithOverlays(ctx context.Context, sess *api.Session) (context.Context, error) {
	if m == nil || sess == nil || sess.ProjectID == "" || m.projects == nil {
		return ctx, nil
	}
	if saved, ok := ctx.Value(turnProjectKey{m}).(*turnProject); ok && saved.matches(sess) {
		return ctx, nil
	}
	p, err := m.project(ctx, sess.ProjectID)
	if err != nil {
		return ctx, err
	}
	saved := &turnProject{id: sess.ProjectID, sessionID: sess.ID, active: sess.WorkspaceRootID, project: p}
	if m.trust != nil && (m.trust.Applies(projectcontrib.SurfaceProjectSettings, *p) || m.trust.Applies(projectcontrib.SurfacePromptOverrides, *p)) {
		refs, err := m.checkedWorktreeRoots(ctx, sess, project.RootRefsFrom(p))
		if err != nil {
			return ctx, err
		}
		saved.overlay, err = project.ResolveOverlay(refs, sess.WorkspaceRootID)
		if err != nil {
			return ctx, err
		}
	}
	return context.WithValue(ctx, turnProjectKey{m}, saved), nil
}
