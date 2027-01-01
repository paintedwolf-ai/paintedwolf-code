package scope

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session/store"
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
	testutil.FailErr(t, "read project roots", err)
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

func TestBoundWorktreeReadFailurePreservesTheBinding(t *testing.T) {
	sess := &api.Session{ID: "chat", ProjectID: "project"}
	row := &store.WorktreeBinding{SessionID: sess.ID, WorktreeID: "checkout", WorktreePath: t.TempDir(), Toplevel: t.TempDir()}
	svc := New(fakeScopeStore{
		sessions: map[string]*api.Session{sess.ID: sess},
		bindings: map[string]*store.WorktreeBinding{sess.ID: row},
	})
	svc.SetProjects(fakeProjects{sess.ProjectID: {ID: sess.ProjectID}})
	for _, check := range []func() error{
		func() error { return svc.CheckReady(t.Context(), sess.ID) },
		func() error { _, err := svc.Roots(t.Context(), sess); return err },
	} {
		if err := check(); err == nil || errors.Is(err, ErrWorktreeStale) {
			t.Fatalf("unreadable repository classified as a stale checkout: %v", err)
		}
	}
	row.WorktreePath = filepath.Join(row.WorktreePath, "removed")
	if err := svc.CheckReady(t.Context(), sess.ID); !errors.Is(err, ErrWorktreeStale) || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing checkout: %v", err)
	}
}

// A recorded change outside every folder keeps its host path only when the
// roots it is shown against hold the namespace it was recorded in.
func TestHistoryRootsHoldTheOutsideNamespace(t *testing.T) {
	folder := t.TempDir()
	projects := fakeProjects{
		"with":    {ID: "with", Roots: []project.Root{{ID: "r1", ProjectID: "with", Path: folder, IsPrimary: true}}, Outside: project.Root{ID: "beyond", ProjectID: "with"}},
		"without": {ID: "without", Roots: []project.Root{{ID: "r1", ProjectID: "without", Path: folder, IsPrimary: true}}},
	}
	svc := New(fakeScopeStore{})
	svc.SetProjects(projects)
	for name, want := range map[string]string{"with": "/srv/a.conf", "without": "srv/a.conf"} {
		roots, err := svc.HistoryRoots(t.Context(), &api.Session{ID: "s1", ProjectID: name})
		testutil.FailErr(t, "read history roots", err)
		if got := projectroot.DisplayPath(roots, "", "beyond", "srv/a.conf"); got != want {
			t.Errorf("%s the namespace: shown as %q, want %q", name, got, want)
		}
		if got := projectroot.DisplayPath(roots, "", "r1", "a.go"); got != "a.go" {
			t.Errorf("%s the namespace: folder file shown as %q", name, got)
		}
	}
}
