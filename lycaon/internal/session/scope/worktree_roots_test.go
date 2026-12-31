package scope

import (
	"context"
	"errors"
	"maps"
	"testing"

	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/project/projecttest"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/pkg/api"
)

// A bound chat's tool roots are the Files workspace roots for the same binding.
func TestBoundChatToolRootsMatchTheWorkspaceRoots(t *testing.T) {
	layouts := projecttest.WorktreeLayouts(t)
	var repos []projecttest.WorktreeRepo
	for _, l := range layouts {
		repos = append(repos, l.Repos...)
	}
	for _, l := range layouts {
		for _, repo := range repos {
			b := repo.Binding
			sess := &api.Session{ID: "bound", ProjectID: l.Project.ID}
			svc := New(fakeScopeStore{
				sessions: map[string]*api.Session{sess.ID: sess},
				bindings: map[string]*store.WorktreeBinding{sess.ID: {
					WorktreeID: b.ID, SessionID: sess.ID, ProjectID: l.Project.ID,
					Toplevel: b.Toplevel, WorktreePath: b.WorktreePath, Branch: b.Branch,
				}},
			})
			svc.SetProjects(fakeProjects{l.Project.ID: l.Project})
			tools, err := svc.Roots(t.Context(), sess)
			if err != nil {
				t.Fatalf("%s, %s: tool roots: %v", l.Name, repo.Key, err)
			}
			// Both consumers use the same projection rule. Derive the expected
			// membership from the layout so an omission in both is observable.
			want := make(map[string]string)
			for _, root := range l.Project.Roots {
				if l.Placement[root.ID].Repo == repo.Key && repo.Blocked[root.ID] {
					continue
				}
				want[root.ID] = root.Path
				if path, moved := l.Moves(repo, root.ID); moved {
					want[root.ID] = path
				}
			}
			for name, roots := range map[string][]projectroot.RootRef{
				"tools":     tools,
				"workspace": project.WithWorktree(l.Project, b).SourceRoots(),
			} {
				got := make(map[string]string)
				for _, root := range roots {
					got[root.ID] = root.Path
				}
				if len(roots) != len(want) || !maps.Equal(got, want) {
					t.Errorf("%s, %s: %s roots = %+v, want %v", l.Name, repo.Key, name, roots, want)
				}
			}
		}
	}
}

type unreadSessions struct{ fakeScopeStore }

func (unreadSessions) Get(context.Context, string) (*api.Session, error) {
	return nil, errors.New("store unavailable")
}

// A worker at any depth works in its chat's worktree, never in the project's own
// folder because the sessions above it could not be read.
func TestAWorkerIsBoundToItsChatsWorktreeWithoutReadingTheTree(t *testing.T) {
	bound := map[string]*store.WorktreeBinding{"chat": {WorktreeID: "w1", SessionID: "chat", WorktreePath: "/worktree"}}
	svc := New(unreadSessions{fakeScopeStore{bindings: bound}})
	for _, sess := range []*api.Session{
		{ID: "chat"},
		{ID: "worker", ParentSessionID: "chat", RootSessionID: "chat"},
		{ID: "nested", ParentSessionID: "worker", RootSessionID: "chat"},
	} {
		binding, ok, err := svc.Binding(t.Context(), sess)
		if err != nil || !ok || binding.WorktreePath != "/worktree" {
			t.Errorf("%s: binding %+v, bound %v, %v", sess.ID, binding, ok, err)
		}
	}
	if _, _, err := svc.Binding(t.Context(), &api.Session{ID: "lost", ParentSessionID: "worker"}); err == nil {
		t.Error("a worker that names no chat counts as unbound")
	}
}

type failingProjects struct{ err error }

func (f failingProjects) Get(context.Context, string) (*project.Project, error) {
	return nil, f.err
}

func TestPromptRootRowsReturnsErrorWhenProjectCannotBeRead(t *testing.T) {
	boom := errors.New("project store offline")
	svc := New(fakeScopeStore{})
	svc.SetProjects(failingProjects{err: boom})
	_, _, _, _, err := svc.PromptRootRows(t.Context(), &api.Session{ID: "s1", ProjectID: "p1"})
	if !errors.Is(err, boom) {
		t.Fatalf("PromptRootRows err = %v, want %v", err, boom)
	}
}
