package projecttest

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

// WorktreeLayout is a project whose attached roots sit at, below, beside and inside
// repositories, with one live linked worktree for each repository.
type WorktreeLayout struct {
	Name    string
	Project *project.Project
	Repos   []WorktreeRepo
	// Placement records where each root lives, keyed by root id.
	Placement map[string]RootPlacement
}

// RootPlacement locates a root by construction.
type RootPlacement struct {
	// Repo is the key of the repository that contains the root; empty outside every repository.
	Repo string
	// Rel is the root's path relative to that repository's toplevel.
	Rel string
}

// WorktreeRepo is one repository of a layout and the binding to its linked worktree.
type WorktreeRepo struct {
	Key     string
	Binding project.Binding
	// Blocked lists root ids whose path in this worktree holds a nested repository.
	Blocked map[string]bool
}

// Moves reports the path repo's binding gives a root of the layout, and whether it moves it.
// Repository keys are unique across layouts, so a binding from another layout moves nothing.
func (l WorktreeLayout) Moves(repo WorktreeRepo, rootID string) (string, bool) {
	place, ok := l.Placement[rootID]
	if !ok || place.Repo == "" || place.Repo != repo.Key || repo.Blocked[rootID] {
		return "", false
	}
	return filepath.Join(repo.Binding.WorktreePath, place.Rel), true
}

// RepoFor returns the layout repository a root belongs to.
func (l WorktreeLayout) RepoFor(rootID string) (WorktreeRepo, bool) {
	key := l.Placement[rootID].Repo
	for _, repo := range l.Repos {
		if key != "" && repo.Key == key {
			return repo, true
		}
	}
	return WorktreeRepo{}, false
}

// WorktreeLayouts builds every layout in fresh temporary folders with real repositories.
func WorktreeLayouts(t testing.TB) []WorktreeLayout {
	t.Helper()
	return []WorktreeLayout{
		repositoryRootLayout(t),
		subfolderLayout(t),
		nestedCloneLayout(t),
		submoduleLayout(t),
		unversionedRootLayout(t),
		projectionBoundaryLayout(t),
	}
}

type layoutBuilder struct {
	t      testing.TB
	base   string
	layout WorktreeLayout
}

func newLayout(t testing.TB, name string) *layoutBuilder {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve layout folder", err)
	return &layoutBuilder{t: t, base: base, layout: WorktreeLayout{
		Name:      name,
		Project:   &project.Project{ID: uuid.NewString()},
		Placement: map[string]RootPlacement{},
	}}
}

func (b *layoutBuilder) path(rel string) string { return filepath.Join(b.base, rel) }

// repo creates a committed repository at rel holding the given folders.
func (b *layoutBuilder) repo(rel string, dirs ...string) string {
	b.t.Helper()
	top := b.path(rel)
	b.writeFile(filepath.Join(rel, "README"))
	for _, dir := range dirs {
		b.writeFile(filepath.Join(rel, dir, "file"))
	}
	gittest.InitCommit(b.t, top, "fixture")
	return top
}

// worktree adds a linked worktree of the repository at top and records its binding.
func (b *layoutBuilder) worktree(key, top string) *WorktreeRepo {
	b.t.Helper()
	key = b.layout.Name + "/" + key
	branch := "worktree-" + uuid.NewString()
	wt := b.path("worktrees/" + uuid.NewString())
	gittest.Run(b.t, top, "worktree", "add", "-b", branch, wt)
	b.layout.Repos = append(b.layout.Repos, WorktreeRepo{
		Key:     key,
		Binding: project.Binding{ID: uuid.NewString(), Toplevel: top, WorktreePath: wt, Branch: branch},
		Blocked: map[string]bool{},
	})
	return &b.layout.Repos[len(b.layout.Repos)-1]
}

// root attaches path as a root contained by the repository key at rel; key "" means no repository.
func (b *layoutBuilder) root(id, path, key, rel string) {
	if key != "" {
		key = b.layout.Name + "/" + key
	}
	b.layout.Project.Roots = append(b.layout.Project.Roots, project.Root{
		ID: id, ProjectID: b.layout.Project.ID, Path: path, Label: id,
		IsPrimary: len(b.layout.Project.Roots) == 0,
	})
	b.layout.Placement[id] = RootPlacement{Repo: key, Rel: rel}
}

func repositoryRootLayout(t testing.TB) WorktreeLayout {
	b := newLayout(t, "repository root")
	top := b.repo("repo")
	b.worktree("repo", top)
	b.root("repo", top, "repo", ".")
	return b.layout
}

func subfolderLayout(t testing.TB) WorktreeLayout {
	b := newLayout(t, "subfolder")
	top := b.repo("repo", "packages/web")
	b.worktree("repo", top)
	b.root("web", filepath.Join(top, "packages", "web"), "repo", "packages/web")
	return b.layout
}

func nestedCloneLayout(t testing.TB) WorktreeLayout {
	b := newLayout(t, "nested clone")
	top := b.repo("repo")
	b.worktree("repo", top)
	nested := b.repo("repo/vendor/lib", "src")
	b.worktree("lib", nested)
	b.root("repo", top, "repo", ".")
	b.root("lib", nested, "lib", ".")
	b.root("lib-src", filepath.Join(nested, "src"), "lib", "src")
	return b.layout
}

func submoduleLayout(t testing.TB) WorktreeLayout {
	b := newLayout(t, "submodule")
	source := b.repo("module-source", "src")
	top := b.repo("repo")
	gittest.Run(t, top, "-c", "protocol.file.allow=always", "submodule", "add", source, "modules/lib")
	gittest.CommitAll(t, top, "add submodule")
	module := filepath.Join(top, "modules", "lib")
	b.worktree("repo", top)
	b.worktree("lib", module)
	b.root("repo", top, "repo", ".")
	b.root("lib", module, "lib", ".")
	b.root("lib-src", filepath.Join(module, "src"), "lib", "src")
	return b.layout
}

func unversionedRootLayout(t testing.TB) WorktreeLayout {
	b := newLayout(t, "outside root")
	top := b.repo("repo")
	b.worktree("repo", top)
	loose := b.path("loose")
	b.writeFile(filepath.Join("loose", "file"))
	b.root("repo", top, "repo", ".")
	b.root("loose", loose, "", "")
	return b.layout
}

func projectionBoundaryLayout(t testing.TB) WorktreeLayout {
	b := newLayout(t, "projection boundary")
	top := b.repo("repo", "svc")
	repo := b.worktree("repo", top)
	gittest.Init(t, filepath.Join(repo.Binding.WorktreePath, "svc"))
	repo.Blocked["svc"] = true
	b.root("repo", top, "repo", ".")
	b.root("svc", filepath.Join(top, "svc"), "repo", "svc")
	return b.layout
}

func (b *layoutBuilder) writeFile(rel string) {
	b.t.Helper()
	_, err := fseffect.Replace(fseffect.ReplaceRequest{
		Location: fseffect.Location{Root: b.base, Rel: rel},
		Source:   strings.NewReader("fixture\n"),
		Mode:     0o644,
	})
	testutil.FailErr(b.t, "write fixture file", err)
}
