package project_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/project/projecttest"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sourcebranch"
)

// A binding moves exactly the roots its repository contains and can project,
// keeps roots outside its repository where they are, and omits roots of its
// repository that cannot be projected into the linked checkout.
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
			bound := project.WithWorktree(l.Project, repo.Binding)
			var expected []projectroot.RootRef
			for _, root := range input {
				if repo.Blocked[root.ID] {
					if got := pathOf(bound, root.ID); got != "" {
						t.Errorf("%s, %s: blocked root %s kept at %q, want omitted", l.Name, repo.Key, root.ID, got)
					}
					continue
				}
				expected = append(expected, root)
			}
			assertSameRoots(t, l.Name, repo.Key, expected, refs)
			assertSameRoots(t, l.Name, repo.Key, expected, bound.SourceRoots())
			for i, root := range expected {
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
// moves each root by its own repository's binding alone and omits blocked repository roots.
func TestComposedWorktreeBindingsMoveEachRootByItsRepository(t *testing.T) {
	for _, l := range projecttest.WorktreeLayouts(t) {
		input := l.Project.SourceRoots()
		refs := input
		bound := l.Project
		blocked := map[string]bool{}
		for _, repo := range l.Repos {
			for id := range repo.Blocked {
				blocked[id] = true
			}
			refs = project.SubstituteWorktreeRoots(refs, repo.Binding)
			bound = project.WithWorktree(bound, repo.Binding)
		}
		var expected []projectroot.RootRef
		for _, root := range input {
			if blocked[root.ID] {
				if got := pathOf(bound, root.ID); got != "" {
					t.Errorf("%s: blocked root %s kept at %q, want omitted", l.Name, root.ID, got)
				}
				continue
			}
			expected = append(expected, root)
		}
		assertSameRoots(t, l.Name, "every binding", expected, refs)
		for i, root := range expected {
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

func TestWorktreeBindingOmitsNestedRepoSubtreeAndKeepsSharedRoots(t *testing.T) {
	base := t.TempDir()
	mainRepo := filepath.Join(base, "repo")
	mainSub := filepath.Join(mainRepo, "sub")
	mainNormal := filepath.Join(mainRepo, "normal")
	wtRepo := filepath.Join(base, "wt")
	wtSub := filepath.Join(wtRepo, "sub")
	wtNormal := filepath.Join(wtRepo, "normal")
	otherRepo := filepath.Join(base, "other")
	outsideDir := filepath.Join(base, "outside")

	for _, dir := range []string{
		filepath.Join(mainRepo, ".git"),
		mainSub,
		mainNormal,
		filepath.Join(wtRepo, ".git"),
		filepath.Join(wtSub, ".git"),
		wtNormal,
		filepath.Join(otherRepo, ".git"),
		outsideDir,
	} {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}

	p := &project.Project{
		ID: "proj-1",
		Roots: []project.Root{
			{ID: "r-sub", Label: "sub", Path: mainSub},
			{ID: "r-normal", Label: "normal", Path: mainNormal},
			{ID: "r-other", Label: "other", Path: otherRepo},
		},
		Outside: project.Root{ID: "r-outside", Label: "outside", Path: outsideDir},
	}
	binding := project.Binding{
		ID:           "wt-1",
		Toplevel:     mainRepo,
		WorktreePath: wtRepo,
		Branch:       "feature",
	}

	bound := project.WithWorktree(p, binding)
	if got := pathOf(bound, "r-sub"); got != "" {
		t.Fatalf("WithWorktree kept unavailable nested-repo root r-sub at %q, want omitted", got)
	}
	if _, _, err := project.ResolveWorkspaceRoot(bound, "r-sub"); !errors.Is(err, project.ErrNotFound) {
		t.Fatalf("ResolveWorkspaceRoot(bound, r-sub) err = %v, want ErrNotFound", err)
	}
	if got := pathOf(bound, "r-normal"); got != wtNormal {
		t.Fatalf("WithWorktree r-normal = %q, want %q", got, wtNormal)
	}
	if got := pathOf(bound, "r-other"); got != otherRepo {
		t.Fatalf("WithWorktree r-other = %q, want %q", got, otherRepo)
	}

	inputRefs := append(p.SourceRoots(), projectroot.RootRef{ID: "r-outside", Label: "outside", Path: outsideDir, Outside: true})
	refs := project.SubstituteWorktreeRoots(inputRefs, binding)
	byID := map[string]projectroot.RootRef{}
	for _, ref := range refs {
		byID[ref.ID] = ref
	}
	if ref, exists := byID["r-sub"]; exists {
		t.Fatalf("SubstituteWorktreeRoots kept unavailable root r-sub at %q, want omitted", ref.Path)
	}
	if byID["r-normal"].Path != wtNormal {
		t.Fatalf("SubstituteWorktreeRoots r-normal = %q, want %q", byID["r-normal"].Path, wtNormal)
	}
	if byID["r-other"].Path != otherRepo {
		t.Fatalf("SubstituteWorktreeRoots r-other = %q, want %q", byID["r-other"].Path, otherRepo)
	}
	if byID["r-outside"].Path != outsideDir || !byID["r-outside"].Outside {
		t.Fatalf("SubstituteWorktreeRoots r-outside = %+v, want shared outside at %q", byID["r-outside"], outsideDir)
	}
}
