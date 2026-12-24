package scope

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/noticeerr"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectcontrib"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session/store"
	sessiontree "github.com/lycaon/lycaon/internal/session/tree"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/pkg/api"
)

type Store interface {
	sessiontree.Reader
	GetWorktreeBinding(context.Context, string) (*store.WorktreeBinding, bool, error)
}

type Service struct {
	DataDir  string
	store    Store
	projects project.Getter
	trust    *settings.TrustSurfacesStore
	// history records attachment changes; tool contexts capture its view.
	history projectroot.History
}

func New(store Store) *Service                                 { return &Service{store: store} }
func (m *Service) SetProjects(projects project.Getter)               { m.projects = projects }
func (m *Service) SetTrust(trust *settings.TrustSurfacesStore) { m.trust = trust }

// RootHistory is the engine's attachment change record shared by the
// handlers that change roots and the tool contexts that resolve them.
func (m *Service) RootHistory() *projectroot.History {
	if m == nil {
		return nil
	}
	return &m.history
}

var ErrWorktreeStale error = noticeerr.NewSentinel("this chat's worktree is missing or invalid", api.NoticeCodeWorktreeStale)

func (m *Service) Binding(ctx context.Context, sess *api.Session) (project.Binding, bool, error) {
	if m == nil || m.store == nil || sess == nil {
		return project.Binding{}, false, nil
	}
	bindingSessionID := strings.TrimSpace(sess.ID)
	if sess.IsWorkerChild() {
		bindingSessionID = sessiontree.RootID(ctx, m.store, bindingSessionID)
	}
	row, ok, err := m.store.GetWorktreeBinding(ctx, bindingSessionID)
	if err != nil {
		return project.Binding{}, false, err
	}
	if !ok || row == nil {
		return project.Binding{}, false, nil
	}
	return project.Binding{
		ID:           row.WorktreeID,
		Toplevel:     row.Toplevel,
		WorktreePath: row.WorktreePath,
		Branch:       row.Branch,
		BaseBranch:   row.BaseBranch,
	}, true, nil
}

func (m *Service) CheckReady(ctx context.Context, sessionID string) error {
	if m == nil || m.store == nil {
		return nil
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return nil
	}
	sess, err := m.store.Get(ctx, sessionID)
	if err != nil {
		return err
	}
	b, bound, err := m.Binding(ctx, sess)
	if err != nil {
		return err
	}
	if !bound {
		return nil
	}
	if err := git.NewManager().ValidateWorktree(ctx, b.Toplevel, b.WorktreePath, b.Branch); err != nil {
		return ErrWorktreeStale
	}
	return nil
}

// project returns nil when no project is recorded.
func (m *Service) project(ctx context.Context, projectID string) (*project.Project, error) {
	if projectID == "" {
		p, _ := ctx.Value(prospectiveDraftKey{}).(*project.Project)
		return p, nil
	}
	if m == nil || m.projects == nil {
		return nil, nil
	}
	p, _, err := project.Read(ctx, m.projects, projectID)
	return p, err
}

func (m *Service) ProjectRoots(ctx context.Context, projectID string) ([]projectroot.RootRef, error) {
	p, err := m.project(ctx, projectID)
	if err != nil {
		return nil, err
	}
	return project.RootRefsFrom(p), nil
}

func (m *Service) Roots(ctx context.Context, sess *api.Session) ([]projectroot.RootRef, error) {
	if m == nil || sess == nil {
		return nil, nil
	}
	refs, err := m.ProjectRoots(ctx, sess.ProjectID)
	if err != nil {
		return nil, err
	}
	return m.checkedWorktreeRoots(ctx, sess, refs)
}

func (m *Service) checkedWorktreeRoots(ctx context.Context, sess *api.Session, refs []projectroot.RootRef) ([]projectroot.RootRef, error) {
	binding, bound, err := m.Binding(ctx, sess)
	if err != nil {
		return nil, err
	}
	if !bound {
		return refs, nil
	}
	if err := git.NewManager().ValidateWorktree(ctx, binding.Toplevel, binding.WorktreePath, binding.Branch); err != nil {
		return nil, ErrWorktreeStale
	}
	return project.SubstituteWorktreeRoots(refs, binding), nil
}

// DisplayRoots are the roots a session's recorded paths display against, and
// its active folder: its project roots, with a bound worktree in their place.
// It reads without validating the worktree, so receipts render even when it
// went stale.
func (m *Service) DisplayRoots(ctx context.Context, sessionID string) ([]projectroot.RootRef, string) {
	if m == nil || m.store == nil {
		return nil, ""
	}
	sess, err := m.store.Get(ctx, sessionID)
	if err != nil || sess == nil {
		return nil, ""
	}
	p, err := m.project(ctx, sess.ProjectID)
	if err != nil {
		return nil, ""
	}
	refs := p.SourceRoots()
	if binding, bound, err := m.Binding(ctx, sess); err == nil && bound {
		refs = project.SubstituteWorktreeRoots(refs, binding)
	}
	return refs, sess.WorkspaceRootID
}

func (m *Service) Paths(ctx context.Context, sess *api.Session) ([]string, error) {
	refs, err := m.Roots(ctx, sess)
	if err != nil {
		return nil, err
	}
	return rootPathsFromRefs(refs), nil
}

func (m *Service) ActivePath(ctx context.Context, sess *api.Session) (string, error) {
	if sess == nil {
		return "", nil
	}
	refs, err := m.Roots(ctx, sess)
	if err != nil {
		return "", err
	}
	if root, err := projectroot.ActiveRoot(refs, sess.WorkspaceRootID); err == nil {
		return strings.TrimSpace(root.Path), nil
	}
	if root, err := projectroot.PrimaryRoot(refs); err == nil {
		return strings.TrimSpace(root.Path), nil
	}
	return "", nil
}

func rootPathsFromRefs(refs []projectroot.RootRef) []string {
	if len(refs) == 0 {
		return nil
	}
	out := make([]string, 0, len(refs))
	for _, r := range refs {
		if path := strings.TrimSpace(r.Path); path != "" {
			out = append(out, path)
		}
	}
	return out
}

func (m *Service) RootCount(ctx context.Context, sess *api.Session) (int, error) {
	if sess == nil {
		return 0, nil
	}
	p, err := m.project(ctx, sess.ProjectID)
	if err != nil {
		return 0, err
	}
	return len(p.SourceRoots()), nil
}

func (m *Service) Project(ctx context.Context, sess *api.Session) (*project.Project, bool, error) {
	if m == nil || m.projects == nil || sess == nil {
		return nil, false, nil
	}
	return project.Read(ctx, m.projects, sess.ProjectID)
}

func (m *Service) BelongsToProject(ctx context.Context, sess *api.Session) (bool, error) {
	p, found, err := m.Project(ctx, sess)
	return found && !p.IsDraft, err
}

// Applies reports whether the project's tree may contribute surface. An error
// means that is unknown; every settings lookup below passes it on.
func (m *Service) Applies(ctx context.Context, surface string, sess *api.Session) (bool, error) {
	if m == nil || m.trust == nil {
		return false, nil
	}
	p, found, err := m.Project(ctx, sess)
	if err != nil || !found {
		return false, err
	}
	return m.trust.Applies(surface, *p), nil
}

func (m *Service) SettingsPath(ctx context.Context, sess *api.Session) (string, error) {
	if m == nil || sess == nil {
		return "", nil
	}
	applies, err := m.Applies(ctx, projectcontrib.SurfaceProjectSettings, sess)
	if err != nil || !applies {
		return "", err
	}
	return m.ActivePath(ctx, sess)
}

func (m *Service) SettingsRoots(ctx context.Context, sess *api.Session) ([]string, error) {
	return m.SurfaceRoots(ctx, projectcontrib.SurfaceProjectSettings, sess)
}

func (m *Service) PromptRoots(ctx context.Context, sess *api.Session) ([]string, error) {
	return m.SurfaceRoots(ctx, projectcontrib.SurfacePromptOverrides, sess)
}

func (m *Service) SurfaceRoots(ctx context.Context, surface string, sess *api.Session) ([]string, error) {
	if m == nil || sess == nil {
		return nil, nil
	}
	applies, err := m.Applies(ctx, surface, sess)
	if err != nil || !applies {
		return nil, err
	}
	return m.OverlayRoots(ctx, sess)
}

func (m *Service) OverlayRoots(ctx context.Context, sess *api.Session) ([]string, error) {
	if m == nil || sess == nil {
		return nil, nil
	}
	refs, err := m.Roots(ctx, sess)
	if err != nil {
		return nil, err
	}
	resolution, err := project.ResolveOverlay(refs, sess.WorkspaceRootID)
	return resolution.Paths, err
}

func (m *Service) CheckpointRoot(ctx context.Context, sess *api.Session) string {
	if sess == nil {
		return ""
	}
	if m != nil {
		if root, err := m.ActivePath(ctx, sess); err == nil && root != "" {
			return root
		}
	}
	return strings.TrimSpace(sess.WorkspacePath)
}

func (m *Service) HostDataDir(projectID string) string {
	return project.HostDataDir(m.DataDir, projectID)
}
