package sourcecatalog

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/descriptors"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/testutil"
)

// newTestCatalogWithWatch returns a catalog and a start function for its watch.
// Only the test's own notifications reach the catalog, so no late delivery of a
// fixture write can invalidate a read the test expects to complete.
func newTestCatalogWithWatch(t *testing.T, rootID string) (*Catalog, Root, func()) {
	t.Helper()
	rootPath := t.TempDir()
	c := New()
	c.Trees.treeDir = t.TempDir()
	t.Cleanup(func() { testutil.FailErr(t, "drain catalog", c.Drain(context.Background())) })
	startWatch := func() {
		unbind := repochange.RegisterObserver(func(_ context.Context, event repochange.Event) {
			if event.ProjectDir == rootPath && event.Kind == repochange.WorktreeChanged && len(event.Paths) > 0 {
				c.InvalidateRoot(rootPath, event.Paths...)
			}
		})
		t.Cleanup(unbind)
		repochangetest.ControlStream(t, rootPath, repochange.SettleQuiet)
		repochangetest.Watch(t, rootPath)
		testutil.WaitFor(t, "watcher coverage complete", func() bool {
			cov := repochange.Coverage(rootPath)
			return cov.Watching && cov.Complete && !cov.Faulted
		})
	}
	return c, Root{ID: rootID, Path: rootPath}, startWatch
}

func TestScopeCoverageProofSurfacesWatcherGapInvalidationAndDetach(t *testing.T) {
	// 1. Unwatched root -> FrontierWatcherGap.
	cUnwatched, unwatchedRoot := indexFixture(t)
	writeIndexFile(t, unwatchedRoot.Path, "a.go", "package a\n")
	unwatchedReader := waitIndex(t, cUnwatched, unwatchedRoot)
	defer func() { _ = unwatchedReader.Close() }()
	proof, frontier, err := unwatchedReader.ValidateScopeCoverage(t.Context(), ".")
	testutil.FailErr(t, "validate unwatched", err)
	if proof.WatcherComplete || proof.Clean() {
		t.Fatalf("unwatched root claimed clean proof: %+v", proof)
	}
	if len(frontier) == 0 || frontier[0].Reason != FrontierWatcherGap {
		t.Fatalf("unwatched root frontier=%+v want FrontierWatcherGap", frontier)
	}

	// 2. Watched + settled root -> Clean proof, empty frontier, then stale negative + detach.
	c, root, startWatch := newTestCatalogWithWatch(t, "proof-root")
	rootPath := root.Path
	writeIndexFile(t, rootPath, "src/a.go", "package src\n")
	startWatch()
	reader := waitIndex(t, c, root)

	proof, frontier, err = reader.ValidateScopeCoverage(t.Context(), ".")
	testutil.FailErr(t, "validate clean", err)
	if !proof.Clean() || len(frontier) != 0 {
		t.Fatalf("settled watched root not clean: proof=%+v frontier=%+v", proof, frontier)
	}

	// Stale negative: mutate and invalidate "src" while keeping old pinned reader.
	writeIndexFile(t, rootPath, "src/b.go", "package src\n")
	c.InvalidateRoot(rootPath, "src")
	proofAfterInv, frontierAfterInv, err := reader.ValidateScopeCoverage(t.Context(), ".")
	testutil.FailErr(t, "validate after invalidation", err)
	if proofAfterInv.Clean() || len(frontierAfterInv) == 0 {
		t.Fatalf("expected invalidation frontier on pinned reader: proof=%+v frontier=%+v", proofAfterInv, frontierAfterInv)
	}

	// Root detach -> FrontierDetached on pinned reader.
	testutil.FailErr(t, "release root", c.Trees.ReleaseTreeRoot(t.Context(), rootPath))
	proofDetached, frontierDetached, err := reader.ValidateScopeCoverage(t.Context(), ".")
	testutil.FailErr(t, "validate after detach", err)
	if !proofDetached.Retired || proofDetached.Clean() {
		t.Fatalf("expected retired proof after detach: %+v", proofDetached)
	}
	hasDetached := false
	for _, f := range frontierDetached {
		if f.Reason == FrontierDetached {
			hasDetached = true
		}
	}
	if !hasDetached {
		t.Fatalf("expected FrontierDetached in %+v", frontierDetached)
	}
	testutil.FailErr(t, "close pinned reader", reader.Close())
}

// A tree with more folders than the watch may register leaves the root watched
// and the rest unseen, so nothing under it may be answered from the index.
func TestScopeCoverageEndsWithAnIncompleteWatch(t *testing.T) {
	c, root, startWatch := newTestCatalogWithWatch(t, "watch-limit-root")
	writeIndexFile(t, root.Path, "a.go", "package a\n")
	startWatch()
	if repochange.Coverage(root.Path).Recursive {
		t.Skip("one stream covers the whole tree, so no folder limit applies")
	}
	reader := waitIndex(t, c, root)
	defer func() { testutil.FailErr(t, "close reader", reader.Close()) }()
	proof, _, err := reader.ValidateScopeCoverage(t.Context(), ".")
	testutil.FailErr(t, "validate under a complete watch", err)
	if !proof.Clean() {
		t.Fatalf("proof under a complete watch = %+v, want clean", proof)
	}

	folders := make([]repochange.WatchDirectory, descriptors.MaxWatchDirectories+1)
	for i := range folders {
		folders[i].Path = filepath.Join(root.Path, fmt.Sprintf("folder-%d", i))
	}
	repochange.SeedExistingWatch(t.Context(), root.Path, folders)
	if !repochange.DirWatched(root.Path, ".") || repochange.Coverage(root.Path).Complete {
		t.Fatalf("coverage = %+v, want a watched root with incomplete coverage", repochange.Coverage(root.Path))
	}
	proof, frontier, err := reader.ValidateScopeCoverage(t.Context(), ".")
	testutil.FailErr(t, "validate under an incomplete watch", err)
	if proof.Clean() || len(frontier) != 1 || frontier[0].Reason != FrontierWatcherGap {
		t.Fatalf("proof=%+v frontier=%+v, want one watcher gap", proof, frontier)
	}
}

// A tree inside a watched root is covered by that root's watch at its own
// place: a folder of the same name elsewhere in the root says nothing about it.
func TestNestedScopeCoverageFollowsItsOwnFolders(t *testing.T) {
	for _, tc := range []struct {
		name string
		link bool // the tree is reached through a link that leads out of the watch
	}{{"folder", false}, {"link", true}} {
		t.Run(tc.name, func(t *testing.T) {
			c, root, startWatch := newTestCatalogWithWatch(t, "outer")
			place := filepath.Join(root.Path, "inner")
			if tc.link {
				elsewhere := t.TempDir()
				testutil.FailErr(t, "link the tree", os.Symlink(elsewhere, place))
				writeIndexFile(t, root.Path, "pkg/other.go", "package pkg\n")
			}
			writeIndexFile(t, place, "pkg/sub/a.go", "package sub\n")
			startWatch()
			reader := waitIndex(t, c, Root{ID: "inner", Path: place, Within: root.Path})
			defer func() { testutil.FailErr(t, "close reader", reader.Close()) }()
			proof, frontier, err := reader.ValidateScopeCoverage(t.Context(), "pkg/sub")
			testutil.FailErr(t, "validate", err)
			if proof.Clean() == tc.link {
				t.Errorf("clean = %t with %+v, want %t", proof.Clean(), frontier, !tc.link)
			}
		})
	}
}
