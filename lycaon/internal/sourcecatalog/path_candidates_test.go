package sourcecatalog

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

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
		t.Cleanup(repochange.RegisterDelivered(c.adoptEpoch))
		repochangetest.ControlStream(t, rootPath, repochange.SettleQuiet)
		repochangetest.Watch(t, rootPath)
		testutil.WaitFor(t, "watcher coverage complete", func() bool {
			cov := repochange.Coverage(rootPath)
			return cov.Watching && cov.Complete && !cov.Faulted
		})
	}
	return c, Root{ID: rootID, Path: rootPath}, startWatch
}

func hasFrontier(frontier []LiveFrontierScope, path string, reason FrontierReason) bool {
	return slices.ContainsFunc(frontier, func(f LiveFrontierScope) bool { return f.Path == path && f.Reason == reason })
}

func TestScopeCoverageIsCleanOnlyWhileWatchedCurrentAndAttached(t *testing.T) {
	validate := func(stage string, r *IndexReader, subtree string) (ScopeCoverageProof, []LiveFrontierScope) {
		t.Helper()
		proof, frontier, err := r.ValidateScopeCoverage(t.Context(), subtree)
		testutil.FailErr(t, stage, err)
		return proof, frontier
	}

	unwatched, unwatchedRoot := indexFixture(t)
	writeIndexFile(t, unwatchedRoot.Path, "a.go", "package a\n")
	proof, frontier := validate("validate unwatched", waitIndex(t, unwatched, unwatchedRoot), ".")
	if proof.WatcherComplete || proof.Clean() || !hasFrontier(frontier, ".", FrontierWatcherGap) {
		t.Fatalf("unwatched root: proof=%+v frontier=%+v", proof, frontier)
	}

	c, root, startWatch := newTestCatalogWithWatch(t, "proof-root")
	writeIndexFile(t, root.Path, "src/a.go", "package src\n")
	startWatch()
	reader := waitIndex(t, c, root)
	if proof, frontier = validate("validate settled", reader, "."); !proof.Clean() || len(frontier) != 0 {
		t.Fatalf("settled watched root: proof=%+v frontier=%+v", proof, frontier)
	}

	// A later change that left the tree alone must not cover up one still under way.
	deliver := repochange.UseDebounce(t.Context(), time.Hour)
	t.Cleanup(deliver)
	repochange.NotifyWorktreeDebounced(t.Context(), root.Path, []string{"src"}, repochange.SourceWatcher)
	c.adoptEpoch(root.Path)
	if proof, frontier = validate("validate while a change is under way", reader, "."); proof.Clean() || !hasFrontier(frontier, ".", FrontierInvalidated) {
		t.Fatalf("root with a change under way: proof=%+v frontier=%+v", proof, frontier)
	}
	deliver()

	writeIndexFile(t, root.Path, "src/b.go", "package src\n")
	c.InvalidateRoot(root.Path, "src")
	if proof, frontier = validate("validate after invalidation", reader, "."); proof.Clean() || len(frontier) == 0 {
		t.Fatalf("invalidated root: proof=%+v frontier=%+v", proof, frontier)
	}

	// Root ignores directory permissions.
	if os.Geteuid() != 0 {
		locked := filepath.Join(root.Path, "locked")
		writeIndexFile(t, root.Path, "locked/inner.txt", "secret")
		testutil.FailErr(t, "lock directory", os.Chmod(locked, 0o000))
		t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
		c.InvalidateRoot(root.Path, ".", "locked")
		reader = waitIndex(t, c, root)
		if proof, frontier = validate("validate locked", reader, "locked"); proof.Clean() || !hasFrontier(frontier, "locked", FrontierFault) {
			t.Fatalf("unreadable directory: proof=%+v frontier=%+v", proof, frontier)
		}
	}

	testutil.FailErr(t, "release root", c.Trees.ReleaseTreeRoot(t.Context(), root.Path))
	if proof, frontier = validate("validate after detach", reader, "."); !proof.Retired || proof.Clean() || !hasFrontier(frontier, ".", FrontierDetached) {
		t.Fatalf("detached root: proof=%+v frontier=%+v", proof, frontier)
	}
}
