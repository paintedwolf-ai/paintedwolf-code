package project_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/project/projecttest"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sourcebranch"
)

// A binding moves exactly the roots its repository contains and can project, keeps every
// other root where it is, and never changes the root set.
func TestWorktreeBindingsMoveOnlyTheirRepositoryRoots(t *testing.T) {
	layouts := projecttest.WorktreeLayouts(t)
	var repos []projecttest.WorktreeRepo
	for _, l := range layouts {
		repos = append(repos, l.Repos...)
	}
	for _, l := range layouts {
		input := l.Project.SourceRoots()
		before := append([]projectroot.RootRef(nil), input...)
		for _, repo := range repos {
			refs := project.SubstituteWorktreeRoots(input, repo.Binding)
			assertSameRoots(t, l.Name, repo.Key, input, refs)
			bound := project.WithWorktree(l.Project, repo.Binding)
			assertSameRoots(t, l.Name, repo.Key, input, bound.SourceRoots())
			for i, root := range input {
				want, moved := l.Moves(repo, root.ID)
				if !moved {
					want = root.Path
				}
				if refs[i].Path != want {
					t.Errorf("%s, %s: root %s substituted to %q, want %q", l.Name, repo.Key, root.ID, refs[i].Path, want)
				}
				if got := pathOf(bound, root.ID); got != want {
					t.Errorf("%s, %s: workspace root %s at %q, want %q", l.Name, repo.Key, root.ID, got, want)
				}
				wantBranch := l.Project.BranchForRoot(root.ID)
				if moved {
					wantBranch = sourcebranch.ForWorktree(repo.Binding.ID)
				}
				if got := bound.BranchForRoot(root.ID); got != wantBranch {
					t.Errorf("%s, %s: root %s on branch %q, want %q", l.Name, repo.Key, root.ID, got, wantBranch)
				}
			}
		}
		for i := range before {
			if input[i] != before[i] {
				t.Errorf("%s: substitution changed its input root %+v", l.Name, input[i])
			}
		}
	}
}

// Applying every repository's binding in turn, as a chat with picks across repositories does,
// moves each root by its own repository's binding alone.
func TestComposedWorktreeBindingsMoveEachRootByItsRepository(t *testing.T) {
	for _, l := range projecttest.WorktreeLayouts(t) {
		input := l.Project.SourceRoots()
		refs := input
		bound := l.Project
		for _, repo := range l.Repos {
			refs = project.SubstituteWorktreeRoots(refs, repo.Binding)
			bound = project.WithWorktree(bound, repo.Binding)
		}
		assertSameRoots(t, l.Name, "every binding", input, refs)
		for i, root := range input {
			want := root.Path
			wantBranch := l.Project.BranchForRoot(root.ID)
			if repo, ok := l.RepoFor(root.ID); ok {
				if path, moved := l.Moves(repo, root.ID); moved {
					want = path
					wantBranch = sourcebranch.ForWorktree(repo.Binding.ID)
				}
			}
			if refs[i].Path != want || pathOf(bound, root.ID) != want {
				t.Errorf("%s: root %s at %q and %q, want %q", l.Name, root.ID, refs[i].Path, pathOf(bound, root.ID), want)
			}
			if got := bound.BranchForRoot(root.ID); got != wantBranch {
				t.Errorf("%s: root %s on branch %q, want %q", l.Name, root.ID, got, wantBranch)
			}
		}
	}
}

func assertSameRoots(t *testing.T, layout, binding string, want, got []projectroot.RootRef) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s, %s: %d roots, want %d", layout, binding, len(got), len(want))
	}
	for i := range want {
		w, g := want[i], got[i]
		g.Path = w.Path
		if g != w {
			t.Errorf("%s, %s: root %d is %+v, want identity %+v", layout, binding, i, got[i], want[i])
		}
	}
}

func pathOf(p *project.Project, rootID string) string {
	for _, r := range p.Roots {
		if r.ID == rootID {
			return r.Path
		}
	}
	return ""
}
