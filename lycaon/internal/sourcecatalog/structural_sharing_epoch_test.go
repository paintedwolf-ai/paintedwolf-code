package sourcecatalog

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/testutil"
)

// completedPeerHead returns a catalog whose project A holds a complete head
// for a watched root, persisted as A's checkpoint. The fixture catalog does
// not observe repochange, so later epoch advances reach only the root's epoch,
// never A's invalidations.
func completedPeerHead(t *testing.T) (*Catalog, Root, *repochangetest.Deliveries) {
	t.Helper()
	c, first := indexFixture(t)
	deliveries := watchCatalogRoot(t, first.Path)
	setup := deliveries.Begin()
	setup.Write(t, "src/file.txt", []byte("content"))
	setup.Write(t, "src/deep/file.txt", []byte("content"))
	setup.Await(t)
	// Date the directories before A lists them so their stamps are not
	// racily clean against A's checkpoint.
	settled := time.Now().Add(-time.Hour)
	for _, dir := range []string{".", "src", "src/deep"} {
		testutil.FailErr(t, "date fixture directory", os.Chtimes(filepath.Join(first.Path, dir), settled, settled))
	}
	testutil.FailErr(t, "await first registration", c.Directories.AwaitNavigation(t.Context(), "A", first))
	store, err := c.Trees.indexStore(t.Context(), "A", first)
	testutil.FailErr(t, "lookup A store", err)
	_, err = store.checkpointStructure(t.Context())
	testutil.FailErr(t, "persist A's head", err)
	return c, first, deliveries
}

// publishResync publishes a watcher resync for root, which advances its epoch
// without changing any directory, and returns the epoch after it.
func publishResync(ctx context.Context, root string) repochange.Epoch {
	repochange.Notify(ctx, repochange.Event{ProjectDir: root, Kind: repochange.WorktreeChanged, Source: repochange.SourceWatcher,
		Changes: []repochange.WorktreeChange{{Path: ".", Kind: repochange.WorktreeChangeResync}}})
	return repochange.CurrentEpoch(root)
}

func advanceEpochByResync(t *testing.T, root string) repochange.Epoch {
	t.Helper()
	before := repochange.CurrentEpoch(root)
	after := publishResync(t.Context(), root)
	if after.Value <= before.Value {
		t.Fatalf("resync left epoch at %+v, want past %+v", after, before)
	}
	return after
}

func headVerifiedEpoch(t *testing.T, c *Catalog, project string, root Root) repochange.Epoch {
	t.Helper()
	store, err := c.Trees.indexStore(t.Context(), project, root)
	testutil.FailErr(t, "lookup "+project+" store", err)
	store.mu.Lock()
	defer store.mu.Unlock()
	return store.structure.verifiedEpoch
}

func TestPeerHeadReusedAfterEpochAdvanceThatChangedNoDirectory(t *testing.T) {
	c, first, _ := completedPeerHead(t)
	epoch := advanceEpochByResync(t, first.Path)
	before := c.Directories.Metrics()

	third := Root{ID: "third-registration", Path: first.Path}
	testutil.FailErr(t, "await third registration", c.Directories.AwaitNavigation(t.Context(), "C", third))
	after := c.Directories.Metrics()
	if after.PhysicalDirectoryReads != before.PhysicalDirectoryReads || after.BoundaryEncodes != before.BoundaryEncodes ||
		after.EncodedBytes != before.EncodedBytes || after.LanePublications != before.LanePublications {
		t.Fatalf("third registration rebuilt a verified peer head: %+v -> %+v", before, after)
	}
	if after.HeadPublications != before.HeadPublications+1 {
		t.Fatalf("head publications = %d, want %d", after.HeadPublications, before.HeadPublications+1)
	}
	if got := headVerifiedEpoch(t, c, "C", third); got.BootID != epoch.BootID || got.Value < epoch.Value {
		t.Fatalf("adopted head verified at %+v, want at or after %+v", got, epoch)
	}
}

func TestPeerHeadNotReusedAcrossDeliveredMembershipChange(t *testing.T) {
	c, first, deliveries := completedPeerHead(t)
	added := deliveries.Begin()
	added.Write(t, "src/added.txt", []byte("fresh"))
	added.Await(t)

	third := Root{ID: "third-registration", Path: first.Path}
	testutil.FailErr(t, "await third registration", c.Directories.AwaitNavigation(t.Context(), "C", third))
	nav, err := c.Directories.OpenNavigation(t.Context(), "C", third)
	testutil.FailErr(t, "open third navigation", err)
	defer func() { _ = nav.Close() }()
	_, err = nav.Entry(t.Context(), "src/added.txt")
	testutil.FailErr(t, "third registration sees src/added.txt", err)
}

func TestPeerHeadVerifiedOnlyAtEpochReadBeforeItsStamps(t *testing.T) {
	c, first, _ := completedPeerHead(t)
	verifying := advanceEpochByResync(t, first.Path)
	var advance sync.Once
	var during repochange.Epoch
	c.Directories.onVerifyStamp = func(rootPath, _ string) {
		if rootPath == first.Path {
			advance.Do(func() { during = publishResync(t.Context(), first.Path) })
		}
	}
	before := c.Directories.Metrics()

	third := Root{ID: "third-registration", Path: first.Path}
	testutil.FailErr(t, "await third registration", c.Directories.AwaitNavigation(t.Context(), "C", third))
	if after := c.Directories.Metrics(); after.PhysicalDirectoryReads != before.PhysicalDirectoryReads {
		t.Fatalf("third registration did not adopt the unchanged peer head: %+v -> %+v", before, after)
	}
	advance.Do(func() {}) // orders the hook's write before this read
	if during.Value <= verifying.Value {
		t.Fatalf("stamp verification never advanced the epoch past %+v", verifying)
	}
	if got := headVerifiedEpoch(t, c, "C", third); got.BootID != during.BootID || got.Value < verifying.Value || got.Value >= during.Value {
		t.Fatalf("adopted head verified at %+v, want an epoch read before its stamps, from %+v and before %+v", got, verifying, during)
	}
}

// A peer head is adopted on its stamps only against its persisted record; one
// with no record leaves the third registration to its own listing.
func TestPeerHeadNotReusedWithoutItsRecord(t *testing.T) {
	c, first, _ := completedPeerHead(t)
	storeA, err := c.Trees.indexStore(t.Context(), "A", first)
	testutil.FailErr(t, "lookup A store", err)
	testutil.FailErr(t, "remove A's record", os.Remove(storeA.structureFile))
	advanceEpochByResync(t, first.Path)
	before := c.Directories.Metrics()

	third := Root{ID: "third-registration", Path: first.Path}
	testutil.FailErr(t, "await third registration", c.Directories.AwaitNavigation(t.Context(), "C", third))
	if after := c.Directories.Metrics(); after.PhysicalDirectoryReads == before.PhysicalDirectoryReads {
		t.Fatalf("third registration adopted a head with no record: %+v -> %+v", before, after)
	}
	nav, err := c.Directories.OpenNavigation(t.Context(), "C", third)
	testutil.FailErr(t, "open third navigation", err)
	defer func() { _ = nav.Close() }()
	_, err = nav.Entry(t.Context(), "src/deep/file.txt")
	testutil.FailErr(t, "third registration lists the tree", err)
}

func TestStructuralCheckpointRecordedAtMatchesPersistedHead(t *testing.T) {
	c, first, _ := completedPeerHead(t)
	store, err := c.Trees.indexStore(t.Context(), "A", first)
	testutil.FailErr(t, "lookup A store", err)

	head, _ := store.cloneShareableCompleted(1)
	if head == nil {
		t.Fatal("expected clean completed head from A")
	}
	defer head.close()

	recorded, ok := store.checkpoint.recordedAt(t.Context(), store.structureFile, head)
	if !ok || recorded.IsZero() {
		t.Fatalf("recordedAt(existing) = (%v, %v), want non-zero time and true", recorded, ok)
	}

	if _, ok := store.checkpoint.recordedAt(t.Context(), store.structureFile+".missing", head); ok {
		t.Fatal("recordedAt(missing) = true, want false")
	}

	store.checkpoint.mu.Lock()
	store.checkpoint.hasFingerprint = false
	store.checkpoint.mu.Unlock()
	if _, ok := store.checkpoint.recordedAt(t.Context(), store.structureFile, head); ok {
		t.Fatal("recordedAt(unfingerprinted) = true, want false")
	}
}

func TestCloneShareableCompletedRejectsPendingInvalidation(t *testing.T) {
	c, first, _ := completedPeerHead(t)
	store, err := c.Trees.indexStore(t.Context(), "A", first)
	testutil.FailErr(t, "lookup A store", err)

	clean, _ := store.cloneShareableCompleted(1)
	if clean == nil {
		t.Fatal("expected clean completed head")
	}
	clean.close()

	store.mu.Lock()
	store.invalidateObservationsLocked([]string{"src/file.txt"})
	store.mu.Unlock()

	if dirty, _ := store.cloneShareableCompleted(2); dirty != nil {
		dirty.close()
		t.Fatal("cloneShareableCompleted returned a head with pending invalidations")
	}
}
