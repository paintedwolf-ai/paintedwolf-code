package scope

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type fakeScopeStore struct {
	sessions map[string]*api.Session
	bindings map[string]*store.WorktreeBinding
	failGet  bool
}

func (s fakeScopeStore) Get(_ context.Context, id string) (*api.Session, error) {
	if s.failGet {
		return nil, errors.New("store unavailable")
	}
	return s.sessions[id], nil
}

func (s fakeScopeStore) GetWorktreeBinding(_ context.Context, id string) (*store.WorktreeBinding, bool, error) {
	b, ok := s.bindings[id]
	return b, ok, nil
}

type fakeProjects map[string]*project.Project

func (p fakeProjects) Get(_ context.Context, id string) (*project.Project, error) {
	return p[id], nil
}

// Recorded paths display against the roots the session works in: its
// project's roots, with a bound worktree in their place even after the
// worktree went stale, so old receipts keep rendering.
func TestDisplayRootsFollowTheSessionsWorkingRoots(t *testing.T) {
	top := t.TempDir()
	testutil.FailErr(t, "mark the repository", os.Mkdir(filepath.Join(top, ".git"), 0o755))
	stale := filepath.Join(t.TempDir(), "removed-worktree")
	projects := fakeProjects{"p1": {ID: "p1", Roots: []project.Root{
		{ID: "r1", ProjectID: "p1", Path: top, IsPrimary: true},
		{ID: "r2", ProjectID: "p1", Path: filepath.Join(top, "service")},
	}}}
	sessions := map[string]*api.Session{
		"plain": {ID: "plain", ProjectID: "p1"},
		"bound": {ID: "bound", ProjectID: "p1", WorkspaceRootID: "r2"},
	}
	bindings := map[string]*store.WorktreeBinding{
		"bound": {WorktreeID: "w1", SessionID: "bound", Toplevel: top, WorktreePath: stale, Branch: "work"},
	}
	svc := New(fakeScopeStore{sessions: sessions, bindings: bindings})
	svc.SetProjects(projects)
	projectRoots, err := svc.ProjectRoots(t.Context(), "p1")
	testutil.FailErr(t, "project roots", err)
	if len(projectRoots) != 2 {
		t.Fatalf("fixture roots not admitted: %+v", projectRoots)
	}
	if got, active := svc.DisplayRoots(t.Context(), "plain"); !slices.Equal(got, projectRoots) || active != "" {
		t.Errorf("unbound session displays against %+v active %q, want project roots %+v and the primary", got, active, projectRoots)
	}
	got, active := svc.DisplayRoots(t.Context(), "bound")
	if active != "r2" {
		t.Errorf("bound session's active folder is %q, want its own r2", active)
	}
	want := project.SubstituteWorktreeRoots(projectRoots, project.Binding{ID: "w1", Toplevel: top, WorktreePath: stale, Branch: "work"})
	if !slices.Equal(got, want) || slices.Equal(got, projectRoots) {
		t.Errorf("bound session displays against %+v, want its worktree roots %+v", got, want)
	}
	if _, err := svc.Roots(t.Context(), sessions["bound"]); !errors.Is(err, ErrWorktreeStale) {
		t.Fatalf("fixture worktree is not stale: %v", err)
	}
	for name, svc := range map[string]*Service{
		"unknown session": svc,
		"store failure":   {store: fakeScopeStore{failGet: true}, projects: projects},
		"no store":        {projects: projects},
		"no service":      nil,
	} {
		session := "plain"
		if name == "unknown session" {
			session = "missing"
		}
		if roots, active := svc.DisplayRoots(t.Context(), session); roots != nil || active != "" {
			t.Errorf("%s displays against %+v active %q, want none", name, roots, active)
		}
	}
}

type failingProjects struct{ err error }

func (f failingProjects) Get(context.Context, string) (*project.Project, error) {
	return nil, f.err
}

func TestProjectReadErrorPropagatesAcrossScopeCallers(t *testing.T) {
	readErr := errors.New("project store read failed")
	sess := &api.Session{
		ID:              "s1",
		ProjectID:       "p1",
		WorkspaceRootID: "r1",
		WorkspacePath:   "/recorded/workspace",
	}
	svc := New(fakeScopeStore{sessions: map[string]*api.Session{"s1": sess}})
	svc.SetProjects(failingProjects{err: readErr})
	trust, err := settings.NewTrustSurfacesStoreAt(filepath.Join(t.TempDir(), "trust.json"))
	testutil.FailErr(t, "trust store", err)
	svc.SetTrust(trust)

	if _, err := svc.ProjectRoots(t.Context(), "p1"); !errors.Is(err, readErr) {
		t.Fatalf("ProjectRoots err = %v, want %v", err, readErr)
	}
	if _, err := svc.Roots(t.Context(), sess); !errors.Is(err, readErr) {
		t.Fatalf("Roots err = %v, want %v", err, readErr)
	}
	if _, err := svc.RootCount(t.Context(), sess); !errors.Is(err, readErr) {
		t.Fatalf("RootCount err = %v, want %v", err, readErr)
	}
	if p, ok := svc.Project(t.Context(), sess); p != nil || ok {
		t.Fatalf("Project = (%v, %t), want (nil, false) when project unreadable", p, ok)
	}
	if svc.BelongsToProject(t.Context(), sess) {
		t.Fatal("BelongsToProject = true, want false when project unreadable")
	}
	if got := svc.OverlayRoots(t.Context(), sess); got != nil {
		t.Fatalf("OverlayRoots = %v, want nil when project unreadable", got)
	}
	if got := svc.PromptRoots(t.Context(), sess); got != nil {
		t.Fatalf("PromptRoots = %v, want nil when project unreadable", got)
	}
	if rows, count, activePath, omitted := svc.PromptRootRows(t.Context(), sess); rows != nil || count != 0 || activePath != "" || omitted != 0 {
		t.Fatalf("PromptRootRows = (%v, %d, %q, %d), want empty when project unreadable", rows, count, activePath, omitted)
	}
	roots, active := svc.DisplayRoots(t.Context(), "s1")
	if active != "r1" || len(roots) != 1 || roots[0].Path != "/recorded/workspace" || roots[0].ID != "r1" {
		t.Fatalf("DisplayRoots = (%+v, %q), want recorded fallback path", roots, active)
	}
}
