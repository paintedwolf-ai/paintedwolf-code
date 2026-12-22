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
	store.checkpoint.record = checkpointRecord{}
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

func TestPeerHeadNotReusedWhenCheckpointFileReplaced(t *testing.T) {
	c, first, _ := completedPeerHead(t)
	storeA, err := c.Trees.indexStore(t.Context(), "A", first)
	testutil.FailErr(t, "lookup A store", err)
	headA, _ := storeA.cloneShareableCompleted(1)
	if headA == nil {
		t.Fatal("expected clean completed head from A")
	}
	defer headA.close()

	// Replace A's checkpoint file with a different regular file while A's
	// cached fingerprint remains populated.
	replacement := storeA.structureFile + ".replacement"
	testutil.FailErr(t, "write replacement file", os.WriteFile(replacement, []byte("other-record"), 0o600))
	later := time.Now().Add(time.Minute)
	testutil.FailErr(t, "date replacement file", os.Chtimes(replacement, later, later))
	testutil.FailErr(t, "replace checkpoint file", os.Rename(replacement, storeA.structureFile))

	if _, ok := storeA.checkpoint.recordedAt(t.Context(), storeA.structureFile, headA); ok {
		t.Fatal("recordedAt accepted a replaced checkpoint file")
	}

	advanceEpochByResync(t, first.Path)
	before := c.Directories.Metrics()
	third := Root{ID: "third-registration", Path: first.Path}
	testutil.FailErr(t, "await third registration", c.Directories.AwaitNavigation(t.Context(), "C", third))
	if after := c.Directories.Metrics(); after.PhysicalDirectoryReads == before.PhysicalDirectoryReads {
		t.Fatalf("third registration reused head whose checkpoint file was replaced: %+v -> %+v", before, after)
	}
	nav, err := c.Directories.OpenNavigation(t.Context(), "C", third)
	testutil.FailErr(t, "open third navigation", err)
	defer func() { _ = nav.Close() }()
	_, err = nav.Entry(t.Context(), "src/deep/file.txt")
	testutil.FailErr(t, "third registration sees fresh membership", err)
}

func TestPeerHeadNotReusedBetweenCheckpointReplaceAndFingerprintPublish(t *testing.T) {
	c, first, deliveries := completedPeerHead(t)
	storeA, err := c.Trees.indexStore(t.Context(), "A", first)
	testutil.FailErr(t, "lookup A store", err)
	headA, _ := storeA.cloneShareableCompleted(1)
	if headA == nil {
		t.Fatal("expected clean completed head from A")
	}
	defer headA.close()

	// Stop background checkpoint scheduling so only this test's explicit
	// checkpointStructure call writes head B while the barrier is installed.
	if done := storeA.checkpoint.Drain(); done != nil {
		testutil.AwaitClosed(t, "drain background checkpoint", done)
	}

	// Produce a newer head B in A by adding a file and re-indexing A.
	added := deliveries.Begin()
	added.Write(t, "src/updated.txt", []byte("newer"))
	added.Await(t)
	settled := time.Now().Add(-time.Hour)
	for _, dir := range []string{".", "src", "src/deep"} {
		testutil.FailErr(t, "date updated directory", os.Chtimes(filepath.Join(first.Path, dir), settled, settled))
	}
	c.InvalidateRootChange(first.Path, []string{"src/updated.txt"}, repochange.StructuralPathSet{Paths: []string{"src/updated.txt"}})
	testutil.WaitFor(t, "A observes src/updated.txt", func() bool {
		nav, openErr := c.Directories.OpenNavigation(t.Context(), "A", first)
		if openErr != nil {
			return false
		}
		defer func() { _ = nav.Close() }()
		_, entryErr := nav.Entry(t.Context(), "src/updated.txt")
		return entryErr == nil
	})
	testutil.FailErr(t, "await A updated navigation", c.Directories.AwaitNavigation(t.Context(), "A", first))

	reached := make(chan struct{}, 1)
	release := make(chan struct{})
	var reachOnce sync.Once
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(unblock)

	storeA.checkpoint.mu.Lock()
	storeA.checkpoint.afterWrite = func() {
		reachOnce.Do(func() {
			reached <- struct{}{}
			<-release
		})
	}
	storeA.checkpoint.mu.Unlock()

	type writeResult struct {
		written bool
		err     error
	}
	writeDone := make(chan writeResult, 1)
	go func() {
		w, werr := storeA.checkpointStructure(t.Context())
		writeDone <- writeResult{written: w, err: werr}
	}()

	select {
	case <-reached:
	case res := <-writeDone:
		t.Fatalf("checkpointStructure finished before after-write barrier (written=%v, err=%v)", res.written, res.err)
	case <-t.Context().Done():
		t.Fatal("test ended before checkpointStructure reached after-write barrier")
	}

	if _, ok := storeA.checkpoint.recordedAt(t.Context(), storeA.structureFile, headA); ok {
		t.Fatal("recordedAt accepted head A after checkpoint file was replaced with head B")
	}

	unblock()
	res := testutil.Receive(t, "finish checkpointStructure", writeDone)
	testutil.FailErr(t, "checkpoint head B", res.err)
	if !res.written {
		t.Fatal("expected checkpointStructure to write head B")
	}

	if _, ok := storeA.checkpoint.recordedAt(t.Context(), storeA.structureFile, headA); ok {
		t.Fatal("recordedAt still accepted head A after head B was published")
	}
	pinB, err := storeA.retainGeneration(0, true)
	testutil.FailErr(t, "retain head B", err)
	defer pinB.Release()
	if recorded, ok := storeA.checkpoint.recordedAt(t.Context(), storeA.structureFile, pinB.value); !ok || recorded.IsZero() {
		t.Fatalf("recordedAt(headB) = (%v, %v), want non-zero time and true", recorded, ok)
	}
	// An unchanged head B must not rewrite the checkpoint.
	rewritten, err := storeA.checkpointStructure(t.Context())
	testutil.FailErr(t, "re-check unchanged head B checkpoint", err)
	if rewritten {
		t.Fatal("checkpointStructure rewrote an unchanged head B")
	}
	// A peer opened after head B is published must observe the new member
	// rather than reusing stale head A.
	third := Root{ID: "third-registration", Path: first.Path}
	testutil.FailErr(t, "await third registration", c.Directories.AwaitNavigation(t.Context(), "C", third))
	nav, err := c.Directories.OpenNavigation(t.Context(), "C", third)
	testutil.FailErr(t, "open third navigation", err)
	defer func() { _ = nav.Close() }()
	_, err = nav.Entry(t.Context(), "src/updated.txt")
	testutil.FailErr(t, "third registration sees src/updated.txt", err)
}
