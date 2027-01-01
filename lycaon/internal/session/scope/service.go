package scope

import (
	"context"
	"fmt"
	"slices"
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
	// folders narrows a project's folders to those that a chat's calls reach.
	folders func(context.Context, *api.Session, []projectroot.RootRef) ([]projectroot.RootRef, error)
}

func New(store Store) *Service                                 { return &Service{store: store} }
func (m *Service) SetProjects(projects Projects)               { m.projects = projects }
func (m *Service) SetTrust(trust *settings.TrustSurfacesStore) { m.trust = trust }

// SetFolders sets what narrows the folders that a prompt lists.
func (m *Service) SetFolders(folders func(context.Context, *api.Session, []projectroot.RootRef) ([]projectroot.RootRef, error)) {
	m.folders = folders
}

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
	chatID := sessiontree.Root(sess)
	if chatID == "" && sess.ID == "" {
		// A chat that has not begun has no worktree.
		return project.Binding{}, false, nil
	}
	if chatID == "" {
		return project.Binding{}, false, fmt.Errorf("session %s names no chat", sess.ID)
	}
	return m.bindingFor(ctx, chatID)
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
	return CheckWorktree(ctx, git.NewManager(), b)
}

func (m *Service) project(ctx context.Context, projectID string) (*project.Project, error) {
	if projectID == "" {
		p, _ := ctx.Value(prospectiveDraftKey{}).(*project.Project)
		return p, nil
	}
	if m == nil || m.projects == nil {
		return nil, nil
	}
	if saved, ok := ctx.Value(turnProjectKey{m}).(*turnProject); ok && saved.id == projectID {
		return saved.project, nil
	}
	p, err := m.projects.Get(ctx, projectID)
	if err != nil {
		return nil, err
	}
	if p == nil {
		return nil, fmt.Errorf("project %s is unavailable", projectID)
	}
	return p, nil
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

// HistoryRoots are the session's roots and the project's namespace for files
// outside them, which recorded changes may name.
func (m *Service) HistoryRoots(ctx context.Context, sess *api.Session) ([]projectroot.RootRef, error) {
	roots, err := m.Roots(ctx, sess)
	if err != nil || m == nil || sess == nil {
		return roots, err
	}
	p, err := m.project(ctx, sess.ProjectID)
	if err != nil {
		return nil, err
	}
	if outside, ok := p.OutsideRef(); ok {
		roots = append(slices.Clone(roots), outside)
	}
	return roots, nil
}

func (m *Service) checkedWorktreeRoots(ctx context.Context, sess *api.Session, refs []projectroot.RootRef) ([]projectroot.RootRef, error) {
	binding, bound, err := m.Binding(ctx, sess)
	if err != nil {
		return nil, err
	}
	if !bound {
		return refs, nil
	}
	if err := CheckWorktree(ctx, git.NewManager(), binding); err != nil {
		return nil, err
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
	binding, bound, err := m.Binding(ctx, sess)
	if err != nil {
		return nil, ""
	}
	if bound {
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

func (m *Service) BelongsToProject(ctx context.Context, sess *api.Session) (bool, error) {
	if sess == nil || sess.ProjectID == "" {
		return false, nil
	}
	p, err := m.project(ctx, sess.ProjectID)
	return p != nil && !p.IsDraft, err
}

func (m *Service) surfaceProject(ctx context.Context, surface string, sess *api.Session) (*project.Project, error) {
	if m == nil || m.trust == nil || sess == nil || sess.ProjectID == "" {
		return nil, nil
	}
	p, err := m.project(ctx, sess.ProjectID)
	if err != nil || p == nil || !m.trust.Applies(surface, *p) {
		return nil, err
	}
	return p, nil
}

func (m *Service) Applies(ctx context.Context, surface string, sess *api.Session) (bool, error) {
	p, err := m.surfaceProject(ctx, surface, sess)
	return p != nil, err
}

func (m *Service) SettingsOverlay(ctx context.Context, sess *api.Session) (project.OverlayResolution, error) {
	return m.overlay(ctx, projectcontrib.SurfaceProjectSettings, sess)
}

func (m *Service) SettingsPath(ctx context.Context, sess *api.Session) (string, error) {
	resolution, err := m.SettingsOverlay(ctx, sess)
	return resolution.Active.Path, err
}

func (m *Service) SettingsRoots(ctx context.Context, sess *api.Session) ([]string, error) {
	resolution, err := m.SettingsOverlay(ctx, sess)
	return append([]string(nil), resolution.Paths...), err
}

func (m *Service) PromptRoots(ctx context.Context, sess *api.Session) ([]string, error) {
	resolution, err := m.overlay(ctx, projectcontrib.SurfacePromptOverrides, sess)
	return append([]string(nil), resolution.Paths...), err
}

// Resolve trust and paths from the same project read.
func (m *Service) overlay(ctx context.Context, surface string, sess *api.Session) (project.OverlayResolution, error) {
	p, err := m.surfaceProject(ctx, surface, sess)
	if err != nil || p == nil {
		return project.OverlayResolution{}, err
	}
	if saved, ok := ctx.Value(turnProjectKey{m}).(*turnProject); ok && saved.matches(sess) {
		return saved.overlay, nil
	}
	refs, err := m.checkedWorktreeRoots(ctx, sess, project.RootRefsFrom(p))
	if err != nil {
		return project.OverlayResolution{}, err
	}
	return project.ResolveOverlay(refs, sess.WorkspaceRootID)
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
