package scope

import (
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
