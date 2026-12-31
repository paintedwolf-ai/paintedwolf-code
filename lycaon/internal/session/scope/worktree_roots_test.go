package scope

import (
	"testing"

	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/project/projecttest"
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
			workspace := map[string]string{}
			for _, r := range project.WithWorktree(l.Project, b).SourceRoots() {
				workspace[r.ID] = r.Path
			}
			want := 0
			for _, r := range l.Project.Roots {
				if !repo.Blocked[r.ID] {
					want++
				}
			}
			if len(tools) != len(workspace) || len(tools) != want {
				t.Fatalf("%s, %s: %d tool roots and %d workspace roots, want %d", l.Name, repo.Key, len(tools), len(workspace), want)
			}
			for _, r := range tools {
				path, ok := workspace[r.ID]
				if !ok || r.Path != path {
					t.Errorf("%s, %s: tool root %s at %q, workspace root at %q", l.Name, repo.Key, r.ID, r.Path, path)
				}
				if want, moved := l.Moves(repo, r.ID); moved && r.Path != want {
					t.Errorf("%s, %s: tool root %s at %q, want %q", l.Name, repo.Key, r.ID, r.Path, want)
				}
			}
		}
	}
}
