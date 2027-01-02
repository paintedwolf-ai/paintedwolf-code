package sourcecatalog

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/litprefilter"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/sourcecatalog/declindex"
	"github.com/lycaon/lycaon/internal/testutil"
)

func liveTestCatalog(t *testing.T, root string) *Catalog {
	t.Helper()
	catalog := New()
	unbind := repochange.RegisterObserver(func(_ context.Context, event repochange.Event) {
		if event.ProjectDir == root && event.Kind == repochange.WorktreeChanged {
			catalog.InvalidateRoot(root, event.Paths...)
		}
	})
	t.Cleanup(unbind)
	repochangetest.Watch(t, root)
	if !repochange.Coverage(root).Watching {
		t.Fatal("live source watcher did not start")
	}
	return catalog
}

func TestLiveWatcherRefreshesCatalogForExternalFileLifecycle(t *testing.T) {
	root := t.TempDir()
	writeLiteralFixture(t, root, ".gitignore", "*.log\n")
	writeLiteralFixture(t, root, "ignored.log", "ignored source")
	writeLiteralFixture(t, root, ".hidden", "hidden source")
	catalog := liveTestCatalog(t, root)
	assertPaths := func(want []string) {
		t.Helper()
		var got []string
		testutil.WaitFor(t, "the catalog shows the expected files", func() bool {
			snapshot, err := readList(t.Context(), catalog, "project", []Root{{ID: "root", Path: root}})
			testutil.FailErr(t, "read live catalog", err)
			got = got[:0]
			for _, entry := range snapshot.Entries {
				got = append(got, entry.Path)
			}
			slices.Sort(got)
			return slices.Equal(got, want)
		})
	}
	assertPaths([]string{".gitignore", ".hidden", "ignored.log"})
	writeLiteralFixture(t, root, "added.txt", "new source")
	assertPaths([]string{".gitignore", ".hidden", "added.txt", "ignored.log"})
	testutil.FailErr(t, "rename external file", os.Rename(filepath.Join(root, "added.txt"), filepath.Join(root, "renamed.txt")))
	assertPaths([]string{".gitignore", ".hidden", "ignored.log", "renamed.txt"})
	testutil.FailErr(t, "delete external file", os.Remove(filepath.Join(root, "renamed.txt")))
	assertPaths([]string{".gitignore", ".hidden", "ignored.log"})
}

func TestLiveWatcherRefreshesWarmDeclarationsForExternalEdit(t *testing.T) {
	root := t.TempDir()
	writeDeclFile(t, root, "a.go", "DECL function Before\n")
	catalog := liveTestCatalog(t, root)
	catalog.Trees.treeDir = t.TempDir()
	t.Cleanup(func() { testutil.FailErr(t, "drain live catalog", catalog.Drain(context.Background())) })
	enumerate := func() declindex.DeclarationResult {
		t.Helper()
		result, err := catalog.Trees.EnumerateDeclarations(t.Context(), DeclarationQuery{
			ProjectID: "project",
			Root:      Root{ID: "root", Path: root},
			Scope:     FileScope{IncludeHidden: true},
			Extractor: &stubDeclExtractor{version: "live-v1"},
		})
		testutil.FailErr(t, "enumerate live declarations", err)
		return result
	}
	testutil.WaitFor(t, "a lookup answers without walking the tree", func() bool { return enumerate().TreeWalks == 0 })
	writeDeclFile(t, root, "a.go", "DECL function After\n")
	testutil.WaitFor(t, "a lookup shows the edited declaration", func() bool {
		rows := enumerate().Rows
		return len(rows) == 1 && rows[0].Name == "After"
	})
}

func TestLiveCatalogKeepsChangedContentAsCandidateWithUnchangedMetadata(t *testing.T) {
	root := t.TempDir()
	writeLiteralFixture(t, root, "source.txt", "AlphaNeedle")
	info, err := os.Stat(filepath.Join(root, "source.txt"))
	testutil.FailErr(t, "stat initial file", err)
	catalog := liveTestCatalog(t, root)
	snapshot, err := readList(t.Context(), catalog, "project", []Root{{ID: "root", Path: root}})
	testutil.FailErr(t, "initial catalog", err)
	if len(snapshot.Entries) != 1 {
		t.Fatalf("initial entries=%v", snapshot.Entries)
	}
	entry := snapshot.Entries[0]
	version := fspath.ObserveFile(info)
	observation := catalog.Literals.BeginRead(root, entry, version)
	file, err := os.Open(filepath.Join(root, entry.Path))
	testutil.FailErr(t, "open initial stream", err)
	_, err = io.Copy(io.Discard, observation.Wrap(t.Context(), file))
	testutil.FailErr(t, "observe initial stream", err)
	testutil.FailErr(t, "close initial stream", file.Close())
	observation.Commit()
	observation.Close()
	require := litprefilter.AnyOf("OmegaNeedle")
	if pruned := catalog.Literals.CanPruneBytes(root, require, entry, version); pruned != (version.Known && version.Links == 1) {
		t.Fatalf("initial pruning=%t for version=%+v", pruned, version)
	}
	writeLiteralFixture(t, root, "source.txt", "OmegaNeedle")
	testutil.FailErr(t, "preserve external timestamp", os.Chtimes(filepath.Join(root, "source.txt"), info.ModTime(), info.ModTime()))
	testutil.WaitFor(t, "the catalog holds the changed content as a candidate", func() bool {
		current, err := readList(t.Context(), catalog, "project", []Root{{ID: "root", Path: root}})
		testutil.FailErr(t, "refresh catalog", err)
		return len(current.Entries) == 1 && !catalog.Literals.CanPruneBytes(root, require, current.Entries[0], catalog.Literals.cache.versionOf(root, current.Entries[0]))
	})
}

func TestWatcherRestartInvalidatesChangesFromTheUnwatchedInterval(t *testing.T) {
	root := Root{ID: "root", Path: t.TempDir()}
	writeCatalogFile(t, root.Path, "first.txt")
	start := func() func(context.Context) error {
		release := repochange.AcquireWatcherLifetime()
		t.Cleanup(func() {
			if err := release(context.Background()); err != nil {
				t.Errorf("release watcher lifetime: %v", err)
			}
		})
		repochange.EnsureRoot(t.Context(), root.Path)
		testutil.WaitFor(t, "root watch is complete", func() bool { return repochange.Coverage(root.Path).Complete })
		return release
	}
	release := start()
	catalog := Process()
	first := settledSnapshot(t, catalog, root)
	if _, settled := catalog.CurrentSettled(t.Context(), "p", []Root{root}); !settled {
		t.Fatal("initial catalog was not settled")
	}
	testutil.FailErr(t, "retire watcher lifetime", release(t.Context()))
	writeCatalogFile(t, root.Path, "second.txt")
	start()
	if _, settled := catalog.CurrentSettled(t.Context(), "p", []Root{root}); settled {
		t.Fatal("reopened stream certified the catalog from before the unwatched interval")
	}
	next := settledSnapshot(t, catalog, root)
	if next.Revision == first.Revision {
		t.Fatal("watcher restart did not publish the changed tree")
	}
}
