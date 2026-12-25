package scope

import (
	"context"
	"log/slog"
	"strings"

	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/noticeerr"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectcontrib"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/session/store"
	sessiontree "github.com/lycaon/lycaon/internal/session/tree"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/pkg/api"
)

type Store interface {
	sessiontree.Reader
	GetWorktreeBinding(context.Context, string) (*store.WorktreeBinding, bool, error)
}

type Projects interface {
	Get(context.Context, string) (*project.Project, error)
}

type Service struct {
	DataDir       string
	databases     *scratch.Folders
	databaseViews databaseViews
	store         Store
	projects      Projects
	trust         *settings.TrustSurfacesStore
	// history records attachment changes; tool contexts capture its view.
	history projectroot.History
}

func New(store Store) *Service                                 { return &Service{store: store} }
func (m *Service) SetProjects(projects Projects)               { m.projects = projects }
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
	return m.bindingFor(ctx, bindingSessionID)
}

func (m *Service) bindingFor(ctx context.Context, bindingSessionID string) (project.Binding, bool, error) {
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
	return checkWorktree(ctx, git.NewManager(), b)
}

func (m *Service) project(ctx context.Context, projectID string) (*project.Project, error) {
	projectID = strings.TrimSpace(projectID)
	if projectID == "" {
		p, _ := ctx.Value(prospectiveDraftKey{}).(*project.Project)
		return p, nil
	}
	if m == nil || m.projects == nil {
		return nil, nil
	}
	return m.projects.Get(ctx, projectID)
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
	if err := checkWorktree(ctx, git.NewManager(), binding); err != nil {
		return nil, err
	}
	return project.SubstituteWorktreeRoots(refs, binding), nil
}

// DisplayRoots are the roots a session's recorded paths display against, and
// its active folder: its project roots, with a bound worktree in their place.
// It reads without validating the worktree, so receipts render even when it
// went stale. When the project record cannot be read, display falls back to
// the session's recorded workspace path rather than failing the render.
func (m *Service) DisplayRoots(ctx context.Context, sessionID string) ([]projectroot.RootRef, string) {
	if m == nil || m.store == nil {
		return nil, ""
	}
	sess, err := m.store.Get(ctx, sessionID)
	if err != nil || sess == nil {
		return nil, ""
	}
	p, err := m.project(ctx, sess.ProjectID)
	var refs []projectroot.RootRef
	if err != nil {
		slog.WarnContext(ctx, "scope: project unreadable for display roots; falling back to recorded session path", "session_id", sessionID, "project_id", sess.ProjectID, "error", err)
		if recorded := strings.TrimSpace(sess.WorkspacePath); recorded != "" {
			refs = []projectroot.RootRef{{ID: sess.WorkspaceRootID, Path: recorded, IsPrimary: true}}
		}
	} else {
		refs = p.SourceRoots()
	}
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

// Project returns the session's project record. When the project store returns
// an error, it logs the failure and fails closed (nil, false) so trust and
// membership checks never assume a project was verified.
func (m *Service) Project(ctx context.Context, sess *api.Session) (*project.Project, bool) {
	if m == nil || m.projects == nil || sess == nil {
		return nil, false
	}
	projectID := strings.TrimSpace(sess.ProjectID)
	if projectID == "" {
		return nil, false
	}
	p, err := m.project(ctx, projectID)
	if err != nil {
		slog.WarnContext(ctx, "scope: project unreadable; failing closed on project lookup", "session_id", sess.ID, "project_id", projectID, "error", err)
		return nil, false
	}
	if p == nil {
		return nil, false
	}
	return p, true
}

func (m *Service) BelongsToProject(ctx context.Context, sess *api.Session) bool {
	p, ok := m.Project(ctx, sess)
	return ok && p != nil && !p.IsDraft
}

func (m *Service) Applies(ctx context.Context, surface string, sess *api.Session) bool {
	if m == nil || m.trust == nil {
		return false
	}
	p, ok := m.Project(ctx, sess)
	if !ok {
		return false
	}
	return m.trust.Applies(string(surface), *p)
}

func (m *Service) SettingsPath(ctx context.Context, sess *api.Session) string {
	if m == nil || sess == nil {
		return ""
	}
	if !m.Applies(ctx, projectcontrib.SurfaceProjectSettings, sess) {
		return ""
	}
	projectDir, err := m.ActivePath(ctx, sess)
	if err != nil {
		return ""
	}
	return projectDir
}

func (m *Service) SettingsRoots(ctx context.Context, sess *api.Session) []string {
	return m.SurfaceRoots(ctx, projectcontrib.SurfaceProjectSettings, sess)
}

func (m *Service) PromptRoots(ctx context.Context, sess *api.Session) []string {
	return m.SurfaceRoots(ctx, projectcontrib.SurfacePromptOverrides, sess)
}

func (m *Service) SurfaceRoots(ctx context.Context, surface string, sess *api.Session) []string {
	if m == nil || sess == nil {
		return nil
	}
	if !m.Applies(ctx, surface, sess) {
		return nil
	}
	return m.OverlayRoots(ctx, sess)
}

// OverlayRoots returns the ordered overlay paths for a session. When the
// project or its roots cannot be read, it fails closed with nil so no
// unverified project overlay is applied.
func (m *Service) OverlayRoots(ctx context.Context, sess *api.Session) []string {
	if m == nil || sess == nil {
		return nil
	}
	refs, err := m.Roots(ctx, sess)
	if err != nil {
		slog.WarnContext(ctx, "scope: roots unreadable for overlay; skipping project overlays", "session_id", sess.ID, "project_id", sess.ProjectID, "error", err)
		return nil
	}
	resolution, err := project.ResolveOverlay(refs, sess.WorkspaceRootID)
	if err != nil {
		return nil
	}
	return resolution.Paths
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
