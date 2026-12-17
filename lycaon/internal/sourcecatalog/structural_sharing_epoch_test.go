package sourcecatalog

import (
	"context"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/testutil"
)

// completedPeerHead returns a catalog whose project A holds a complete head
// for a watched root. The fixture catalog does not observe repochange, so
// later epoch advances reach only the root's epoch, never A's invalidations.
func completedPeerHead(t *testing.T) (*Catalog, Root, *repochangetest.Deliveries) {
	t.Helper()
	c, first := indexFixture(t)
	deliveries := watchCatalogRoot(t, first.Path)
	setup := deliveries.Begin()
	setup.Write(t, "src/file.txt", []byte("content"))
	setup.Write(t, "src/deep/file.txt", []byte("content"))
	setup.Await(t)
	testutil.FailErr(t, "await first registration", c.Directories.AwaitNavigation(t.Context(), "A", first))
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
	if got := headVerifiedEpoch(t, c, "C", third); got != epoch {
		t.Fatalf("adopted head verified at %+v, want %+v", got, epoch)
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
	if got := headVerifiedEpoch(t, c, "C", third); got != verifying {
		t.Fatalf("adopted head verified at %+v, want the epoch read before its stamps %+v (advanced to %+v during them)", got, verifying, during)
	}
}
