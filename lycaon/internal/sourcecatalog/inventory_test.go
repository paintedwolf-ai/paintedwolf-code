package sourcecatalog

import (
	"context"
	"fmt"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/testutil"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestInventoryInvalidationsKeepHumanScope(t *testing.T) {
	catalog, root := indexFixture(t)
	store, err := catalog.Trees.indexStore(t.Context(), "p", root)
	testutil.FailErr(t, "get catalog", err)
	store.inventory.wake = make(chan struct{}, 1)
	initialMark := store.invalidation.next
	writeIndexFile(t, root.Path, "staging/data", "in flight")
	t.Cleanup(repochange.HoldPrivateTree(filepath.Join(root.Path, "staging")))
	catalog.Trees.invalidateTrees(root.Path, []string{"staging/data"}, repochange.Epoch{})
	if len(store.inventory.dirty) != 0 || store.invalidation.next != initialMark || len(store.inventory.wake) != 0 {
		t.Fatal("private staging scheduled structural work")
	}
	paths := []string{".git/objects/new", "nested/.git/config", ".paintedwolf/settings.json", ".task/output.log", "ignored/file.txt"}
	for _, rel := range paths {
		writeIndexFile(t, root.Path, rel, "source")
	}
	catalog.Trees.invalidateTrees(root.Path, paths, repochange.Epoch{})
	if len(store.inventory.dirty) != 3 {
		t.Fatalf("pending human-visible directories: %v", store.inventory.dirty)
	}
	store.inventory.invalidate(nil)
	testutil.FailErr(t, "publish mixed invalidations", store.inventoryPass(t.Context()))
	waitInventoryExtent(t, catalog, root, 8)
	writeIndexFile(t, root.Path, ".git/objects/later", "updated")
	catalog.Trees.invalidateTrees(root.Path, []string{".git/objects/later"}, repochange.Epoch{})
	testutil.FailErr(t, "refresh Git metadata", store.inventoryPass(t.Context()))
	waitInventoryExtent(t, catalog, root, 8)
	observed, err := catalog.Directories.ObserveDirectory(t.Context(), "p", root, ".git/objects", DirectoryRead{})
	testutil.FailErr(t, "read Git metadata on demand", err)
	if !observed.Complete || observed.Entries != 2 {
		t.Fatalf("on-demand Git listing: %+v", observed)
	}
	reader := waitIndex(t, catalog, root)
	indexed, err := reader.FilePathsPage(t.Context(), FileScope{Audience: HumanAudience, IncludeHidden: true}, "", TreeFilePageLimit)
	testutil.FailErr(t, "read search projection", err)
	for _, rel := range indexed {
		if skippedIndexPath(rel) {
			t.Fatalf("search admitted VCS metadata: %q", rel)
		}
	}
}

func TestIndexPublishesBeforeYieldingToInitialInventory(t *testing.T) {
	catalog, root := indexFixture(t)
	store, walk := indexWalkFixture(t, catalog, root)
	initial := make(chan struct{})
	store.mu.Lock()
	store.inventory.initial = initial
	store.mu.Unlock()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	finished := make(chan error, 1)
	go func() { finished <- walk.publish(ctx) }()
	testutil.WaitFor(t, "the index is ready with inventory incomplete", func() bool {
		store.mu.Lock()
		defer store.mu.Unlock()
		return store.status.State == StateReady && !store.status.Complete
	})
	select {
	case err := <-finished:
		t.Fatalf("index continued before structural coverage: %v", err)
	default:
	}
	unwrite, err := store.writer.Write(ctx, store.writable)
	testutil.FailErr(t, "acquire writer during inventory wait", err)
	unwrite()
	var revision int64
	testutil.FailErr(t, "read published index", walk.db.QueryRowContext(ctx, "SELECT revision FROM meta WHERE id=1").Scan(&revision))
	if revision == 0 {
		t.Fatal("index waited before publishing its first response")
	}
	close(initial)
	testutil.FailErr(t, "resume enrichment", <-finished)
}

func TestInventoryCompletesWhileSearchWriterIsOccupied(t *testing.T) {
	catalog, root := indexFixture(t)
	for i := range 400 {
		writeIndexFile(t, root.Path, fmt.Sprintf("dir-%03d/file.txt", i), "source")
	}
	store, err := catalog.Trees.indexStore(t.Context(), "p", root)
	testutil.FailErr(t, "get shared catalog", err)
	unwrite, err := store.writer.Write(t.Context(), store.writable)
	testutil.FailErr(t, "occupy search writer", err)
	defer unwrite()
	testutil.FailErr(t, "start inventory", catalog.Directories.WarmNavigation(t.Context(), "p", root))
	testutil.FailErr(t, "await initial structure", catalog.Directories.AwaitNavigation(t.Context(), "p", root))
	waitInventoryExtent(t, catalog, root, 800)
	if _, err := os.Stat(store.file); !os.IsNotExist(err) {
		t.Fatalf("inventory created search storage: %v", err)
	}
	before, err := catalog.Directories.OpenNavigation(t.Context(), "p", root)
	testutil.FailErr(t, "retain original structure", err)
	defer func() { _ = before.Close() }()
	writeIndexFile(t, root.Path, "new/nested/file.txt", "new")
	catalog.Trees.invalidateTrees(root.Path, []string{"new"}, repochange.Epoch{})
	waitInventoryExtent(t, catalog, root, 803)
	if total := navigationExtent(t, before); total != 800 {
		t.Fatalf("retained extent moved to %d", total)
	}
}

func waitInventoryExtent(t *testing.T, catalog *Catalog, root Root, want int64) {
	t.Helper()
	testutil.WaitFor(t, "the inventory reaches the extent", func() bool {
		nav, err := catalog.Directories.OpenNavigation(t.Context(), "p", root)
		if err != nil {
			return false
		}
		defer func() { _ = nav.Close() }()
		children, err := nav.Children(t.Context(), ".")
		if err != nil {
			return false
		}
		pending, err := children.Unresolved(t.Context())
		if err != nil || pending != 0 {
			return false
		}
		total, err := children.Extent(t.Context())
		return err == nil && total == want
	})
}

func TestInventoryRetriesFailedFrontierPublication(t *testing.T) {
	catalog, root := indexFixture(t)
	writeIndexFile(t, root.Path, "nested/file.txt", "source")
	store, err := catalog.Trees.indexStore(t.Context(), "p", root)
	testutil.FailErr(t, "get catalog", err)
	moved := root.Path + "-unavailable"
	testutil.FailErr(t, "make root unavailable", os.Rename(root.Path, moved))
	store.mu.Lock()
	store.inventory.dirty = map[string]struct{}{".": {}}
	store.mu.Unlock()
	if err := store.inventoryPass(t.Context()); err == nil {
		t.Fatal("inventory accepted an unavailable root")
	}
	store.mu.Lock()
	_, retained := store.inventory.dirty["."]
	store.mu.Unlock()
	if !retained {
		t.Fatal("failed publication dropped the pending root")
	}
	testutil.FailErr(t, "restore root", os.Rename(moved, root.Path))
	testutil.FailErr(t, "retry inventory", store.inventoryPass(t.Context()))
	waitInventoryExtent(t, catalog, root, 2)
}

func TestInitialInventoryFailureSettlesWaitersAndRecovers(t *testing.T) {
	catalog, root := indexFixture(t)
	writeIndexFile(t, root.Path, "nested/file.txt", "source")
	store, err := catalog.Trees.indexStore(t.Context(), "p", root)
	testutil.FailErr(t, "get catalog", err)
	moved := root.Path + "-unavailable"
	testutil.FailErr(t, "make root unavailable", os.Rename(root.Path, moved))
	testutil.FailErr(t, "start inventory", store.startInventory(t.Context()))
	ctx := t.Context()
	err = store.awaitInitialInventory(ctx)
	if err == nil || ctx.Err() != nil {
		t.Fatalf("initial inventory must settle with its failure, got %v (context %v)", err, ctx.Err())
	}
	testutil.FailErr(t, "restore root", os.Rename(moved, root.Path))
	testutil.WaitFor(t, "the initial inventory is awaited without error", func() bool { return store.awaitInitialInventory(ctx) == nil })
	waitInventoryExtent(t, catalog, root, 2)
}

// A structure demand reads the inventory state while a pass starts. The pass
// holds until the demand's wake token is queued. A channel's length adds no
// ordering, where a receive or lock would order the accesses and hide a
// missing store lock, so only that lock orders the demand's read before the
// pass marks itself running.
func TestStructureDemandAndInventoryPassStartShareTheStoreLock(t *testing.T) {
	catalog, root := indexFixture(t)
	armed := make(chan struct{})
	woken := make(chan struct{})
	var expired <-chan time.Time
	if deadline, ok := testutil.WaitDeadline(t); ok {
		expire := time.NewTimer(time.Until(deadline))
		t.Cleanup(func() { expire.Stop() })
		expired = expire.C
	}
	var once sync.Once
	var store *indexStore
	catalog.Directories.onInventoryWake = func(string) {
		select {
		case <-armed:
		default:
			return
		}
		once.Do(func() {
			close(woken)
			poll := time.NewTicker(time.Millisecond)
			defer poll.Stop()
			for len(store.inventory.wake) == 0 {
				select {
				case <-poll.C:
				case <-t.Context().Done():
					return
				case <-expired:
					t.Errorf("the structure demand queued no inventory wake by the test deadline")
					return
				}
			}
		})
	}
	writeIndexFile(t, root.Path, "known.txt", "known")
	testutil.FailErr(t, "finish initial inventory", catalog.Directories.AwaitNavigation(t.Context(), "p", root))
	var err error
	store, err = catalog.Trees.indexStore(t.Context(), "p", root)
	testutil.FailErr(t, "get initialized store", err)
	writeIndexFile(t, root.Path, "new/nested/file.txt", "new")
	store.fenceObservationSubtree(".")
	_, err = catalog.Directories.ObserveDirectory(t.Context(), "p", root, ".", DirectoryRead{})
	testutil.FailErr(t, "publish newly discovered directory", err)

	close(armed)
	select {
	case store.inventory.wake <- struct{}{}:
	default:
	}
	testutil.AwaitClosed(t, "inventory pass admitted", woken)
	testutil.FailErr(t, "prepare root while the pass starts", catalog.observeSubtree(t.Context(), "p", root, "."))
	complete, err := store.subtreeComplete(t.Context(), ".")
	testutil.FailErr(t, "read completed recursive coverage", err)
	if !complete {
		t.Fatal("structure demand returned before its pass covered new descendants")
	}
}

// Drain and a concurrent root build reach the same build records. Nothing else
// orders them, so the catalog lock alone keeps Drain from reading a record the
// build is writing, and no build outlives the final Drain.
func TestDrainAndConcurrentRootBuildShareTheCatalogLock(t *testing.T) {
	t.Setenv("LYCAON_CONFIG_DIR", t.TempDir())
	c := New()
	root := Root{ID: "drain-build", Path: t.TempDir()}
	writeIndexFile(t, root.Path, "src/a.go", "package a")
	built := make(chan struct{})
	go func() {
		defer close(built)
		_, _ = c.Snapshot(t.Context(), "p", []Root{root})
	}()
	testutil.FailErr(t, "drain during build", c.Drain(context.Background()))
	testutil.AwaitClosed(t, "root build request returns", built)
	testutil.FailErr(t, "drain after build", c.Drain(context.Background()))
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.records) == 0 {
		t.Fatal("the concurrent request claimed no root build")
	}
	for key, rec := range c.records {
		if rec.building {
			t.Fatalf("record %s is still building after Drain", key)
		}
	}
}
