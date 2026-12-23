package repochange

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// Registering a watcher under any spelling of a root (physical, symlinked,
// relative, or with a trailing separator) must agree with Coverage, DirWatched,
// and CloseRoot under every other spelling.
func TestRootKeyNormalizesAllSpellings(t *testing.T) {
	base := t.TempDir()
	realRoot := filepath.Join(base, "real")
	subDir := filepath.Join(realRoot, "sub")
	testutil.FailErr(t, "mkdir real/sub", os.MkdirAll(subDir, 0o755))

	symlinkRoot := filepath.Join(base, "alias")
	testutil.FailErr(t, "symlink alias", os.Symlink(realRoot, symlinkRoot))

	physicalRoot, err := filepath.EvalSymlinks(realRoot)
	testutil.FailErr(t, "eval symlinks", err)

	t.Chdir(base)

	type spelling struct {
		name string
		path string
	}
	spellings := []spelling{
		{name: "physical", path: physicalRoot},
		{name: "symlink", path: symlinkRoot},
		{name: "relative", path: filepath.Join(".", "real")},
		{name: "relative_symlink", path: filepath.Join(".", "alias")},
		{name: "trailing_sep", path: realRoot + string(os.PathSeparator)},
		{name: "symlink_trailing_sep", path: symlinkRoot + string(os.PathSeparator)},
	}

	for _, regSpec := range spellings {
		t.Run("register_"+regSpec.name, func(t *testing.T) {
			reg := newWatcherRegistry()
			t.Cleanup(reg.CloseAll)

			reg.Ensure(t.Context(), regSpec.path)
			reg.SeedExisting(t.Context(), regSpec.path, []WatchDirectory{
				{Path: realRoot, EntryCount: 1},
				{Path: subDir, EntryCount: 0},
			})

			for _, querySpec := range spellings {
				cov := reg.Coverage(querySpec.path)
				if !cov.Watching {
					t.Errorf("registered %s (%q), Coverage(%s=%q).Watching = false, want true",
						regSpec.name, regSpec.path, querySpec.name, querySpec.path)
				}
				if !reg.DirWatched(querySpec.path, ".") {
					t.Errorf("registered %s (%q), DirWatched(%s=%q, \".\") = false, want true",
						regSpec.name, regSpec.path, querySpec.name, querySpec.path)
				}
				if !reg.DirWatched(querySpec.path, "sub") {
					t.Errorf("registered %s (%q), DirWatched(%s=%q, \"sub\") = false, want true",
						regSpec.name, regSpec.path, querySpec.name, querySpec.path)
				}
			}

			closeSpec := spellings[len(spellings)-1]
			if closeSpec.name == regSpec.name {
				closeSpec = spellings[0]
			}
			reg.CloseRoot(closeSpec.path)
			for _, querySpec := range spellings {
				if cov := reg.Coverage(querySpec.path); cov.Watching {
					t.Errorf("after CloseRoot(%s=%q), Coverage(%s=%q).Watching = true, want false",
						closeSpec.name, closeSpec.path, querySpec.name, querySpec.path)
				}
			}
		})
	}
}

// Distinct directories whose names differ only by trailing whitespace ("repo"
// vs "repo ") must remain independent in coverage, event routing, and teardown,
// while a symlink alias to "repo" deduplicates with "repo".
func TestRootKeyPreservesSignificantWhitespaceAndDeduplicatesSymlinks(t *testing.T) {
	base := t.TempDir()
	repo := filepath.Join(base, "repo")
	repoSpace := filepath.Join(base, "repo ")
	repoLink := filepath.Join(base, "repo-link")
	testutil.FailErr(t, "mkdir repo", os.MkdirAll(repo, 0o755))
	testutil.FailErr(t, "mkdir repo with trailing space", os.MkdirAll(repoSpace, 0o755))
	testutil.FailErr(t, "symlink repo", os.Symlink(repo, repoLink))

	wantRepo, err := filepath.Abs(repo)
	testutil.FailErr(t, "abs repo", err)
	wantRepoSpace, err := filepath.Abs(repoSpace)
	testutil.FailErr(t, "abs repo space", err)

	reg := newWatcherRegistry()
	t.Cleanup(reg.CloseAll)

	reg.Ensure(t.Context(), repo)
	if !reg.Coverage(repo).Watching || !reg.Coverage(repoLink).Watching {
		t.Fatalf("expected repo and its symlink alias to share coverage: repo=%+v link=%+v",
			reg.Coverage(repo), reg.Coverage(repoLink))
	}
	if reg.Coverage(repoSpace).Watching {
		t.Fatalf("watching %q must not report coverage for %q", repo, repoSpace)
	}

	reg.Ensure(t.Context(), repoSpace)
	if !reg.Coverage(repoSpace).Watching {
		t.Fatalf("expected %q to be watched independently", repoSpace)
	}

	var mu sync.Mutex
	seen := map[string]int{}
	t.Cleanup(RegisterObserver(func(_ context.Context, ev Event) {
		if ev.Kind != WorktreeChanged || !slices.Contains(ev.Sources(), SourceMutation) {
			return
		}
		if ev.ProjectDir == wantRepo || ev.ProjectDir == wantRepoSpace {
			mu.Lock()
			seen[ev.ProjectDir]++
			mu.Unlock()
		}
	}))
	Notify(t.Context(), Event{ProjectDir: repo, Kind: WorktreeChanged, Paths: []string{"a.txt"}, Source: SourceMutation})
	Notify(t.Context(), Event{ProjectDir: repoSpace, Kind: WorktreeChanged, Paths: []string{"b.txt"}, Source: SourceMutation})
	mu.Lock()
	gotRepo, gotSpace := seen[wantRepo], seen[wantRepoSpace]
	mu.Unlock()
	if gotRepo != 1 || gotSpace != 1 {
		t.Fatalf("event counts: repo=%d, repoSpace=%d; want 1, 1", gotRepo, gotSpace)
	}

	reg.CloseRoot(repoLink)
	if reg.Coverage(repo).Watching || reg.Coverage(repoLink).Watching {
		t.Fatal("closing symlink alias did not tear down repo watcher")
	}
	if !reg.Coverage(repoSpace).Watching {
		t.Fatal("closing repo watcher unexpectedly tore down sibling with trailing space")
	}
	reg.CloseRoot(repoSpace)
	if reg.Coverage(repoSpace).Watching {
		t.Fatal("closing sibling with trailing space did not tear down its watcher")
	}
}
