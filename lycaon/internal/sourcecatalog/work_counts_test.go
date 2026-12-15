package sourcecatalog

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lycaon/lycaon/internal/backgroundwork"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workcount"
)

// A first index pass covers the whole tree; a named change is one more pass
// that covers only that change. Each started pass completes.
func TestIndexWalksCountPassesPerRoot(t *testing.T) {
	c, root := indexFixture(t)
	root.ID = "work-count-root"
	writeIndexFile(t, root.Path, "src/a.go", "package src\n")
	waitIndex(t, c, root)
	walks := func() (started, full, completed int64) {
		return catalogWalksStarted.Count(root.ID), catalogWalksFull.Count(root.ID), catalogWalksCompleted.Count(root.ID)
	}
	if started, full, completed := walks(); started != 1 || full != 1 || completed != 1 {
		t.Fatalf("first pass counted started %d, full %d, completed %d; want 1 each", started, full, completed)
	}

	writeIndexFile(t, root.Path, "src/b.go", "package src\n")
	c.InvalidateRoot(root.Path, "src")
	waitIndex(t, c, root)
	if started, full, completed := walks(); started != 2 || full != 1 || completed != 2 {
		t.Fatalf("incremental pass counted started %d, full %d, completed %d; want 2, 1, 2", started, full, completed)
	}
}

// Only an admission that found another writer holding the gate counts as waited.
func TestWriteAdmissionCountsWaitedAdmissions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var gate writeAdmission
		acquired, waited := writeAdmissions.Count("acquired"), writeAdmissions.Count("waited")
		release, err := gate.Lock(t.Context())
		testutil.FailErr(t, "first admission", err)
		if writeAdmissions.Count("acquired")-acquired != 1 || writeAdmissions.Count("waited") != waited {
			t.Fatal("an uncontended admission was not counted as acquired without waiting")
		}
		admitted := make(chan func(), 1)
		go func() {
			next, err := gate.Lock(context.Background())
			testutil.FailErr(t, "second admission", err)
			admitted <- next
		}()
		synctest.Wait()
		release()
		(<-admitted)()
		if got := writeAdmissions.Count("acquired") - acquired; got != 2 {
			t.Fatalf("two admissions counted %d acquired", got)
		}
		if got := writeAdmissions.Count("waited") - waited; got != 1 {
			t.Fatalf("one contended admission counted %d waited", got)
		}
	})
}

// A read that joins a build still running counts one catalog-readiness wait
// for its operation, while the build it started waits for its lease outside
// that operation. A read of the ready index makes no blocking wait.
func TestIndexReadsCountReadinessWaitsPerOperation(t *testing.T) {
	c, root := indexFixture(t)
	writeIndexFile(t, root.Path, "src/a.go", "package src\n")
	// Index builds observe directories through directory leases; holding
	// every one keeps the build from finishing. Every other resource the
	// build uses needs capacity of its own.
	c.Trees.broker = backgroundwork.New(map[backgroundwork.Resource]backgroundwork.Limits{
		backgroundwork.ResourceDirectory: {Total: 2, PerLane: 2},
		backgroundwork.ResourceMetadata:  {Total: 4, PerLane: 1},
		backgroundwork.ResourceIO:        {Total: 1},
		backgroundwork.ResourceCPU:       {Total: 2},
	})
	var holds []func()
	for _, key := range []string{"hold-a", "hold-b"} {
		hold, err := c.Trees.broker.Acquire(t.Context(), backgroundwork.Request{Key: key, Lane: root.Path, Resources: []backgroundwork.Resource{backgroundwork.ResourceDirectory}})
		testutil.FailErr(t, "hold the directory workers", err)
		holds = append(holds, hold)
	}
	release := func() {
		for _, hold := range holds {
			hold()
		}
	}
	const operation = "readiness-wait-test"
	ctx := workcount.Operation(t.Context(), operation)
	waits := workcount.For("blocking_waits")
	operationWaits := func() map[string]int64 {
		out := map[string]int64{}
		for key, n := range workcount.Snapshot()["blocking_waits"] {
			if strings.HasPrefix(key, operation+".") {
				out[key] = n
			}
		}
		return out
	}

	reader, _, err := c.Trees.OpenIndex(ctx, "p", root, 10*time.Millisecond)
	testutil.FailErr(t, "read the cold index", err)
	if reader != nil {
		t.Fatal("a cold index was readable while its build was held")
	}
	if got := waits.Count(operation + "." + string(workcount.WaitCatalogReadiness)); got != 1 {
		t.Fatalf("joining a running build counted %d readiness waits, want 1", got)
	}
	release()
	ready := waitIndex(t, c, root)
	testutil.FailErr(t, "close settled reader", ready.Close())
	if got := waits.Count(operation + "." + string(workcount.WaitLease)); got != 0 {
		t.Fatalf("the build's lease wait counted %d times under the reading operation", got)
	}

	before := operationWaits()
	reader, _, err = c.Trees.OpenIndex(ctx, "p", root, time.Second)
	testutil.FailErr(t, "read the ready index", err)
	if reader == nil {
		t.Fatal("the ready index was not readable")
	}
	testutil.FailErr(t, "close ready reader", reader.Close())
	if after := operationWaits(); !maps.Equal(before, after) {
		t.Fatalf("reading a ready index changed the operation's waits from %v to %v", before, after)
	}
}

func TestSettledIndexIsReadableBeforeWorkerReturns(t *testing.T) {
	root := Root{ID: "r", Path: t.TempDir()}
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		store := &indexStore{storeCore: storeCore{
			root: root, building: true, done: make(chan struct{}), touched: start,
		}}
		store.publishFinalLocked(TreeStatus{State: StateReady, Complete: true, ValidatedAt: start}, repochange.CurrentEpoch(root.Path))
		status, err := openStore(t.Context(), store, time.Hour, nil)
		testutil.FailErr(t, "open settled generation", err)
		if !status.Complete || status.Refreshing || !time.Now().Equal(start) {
			t.Fatalf("opening a settled generation took %v and returned %+v", time.Since(start), status)
		}
	})
}

func TestPeekIndexStatusNeverJoinsBoardContention(t *testing.T) {
	ctx := workcount.Operation(t.Context(), "getBoard")
	root := Root{ID: "r", Path: t.TempDir()}
	c := &TreeStores{}
	count := func() int64 { return workcount.For("blocking_waits").Count("getBoard.lock") }
	before := count()
	peek := func() (TreeStatus, bool) { return c.PeekIndexStatus(ctx, "project", root) }
	if status, ok := peek(); !ok || status.Instance != 0 || len(c.trees) != 0 {
		t.Fatalf("missing store was admitted: %+v, %v", status, ok)
	}
	epoch, probe := repochange.CaptureEpoch(root.Path)
	store := &indexStore{storeCore: storeCore{root: root, instance: 10, epoch: epoch, epochProbe: probe, status: TreeStatus{State: StateReady, Complete: true, Revision: 2, ValidatedAt: time.Now()}}}
	c.trees = map[string]projectionStore{"index\x00" + rootKey("project", root): store}
	for _, lock := range []interface {
		Lock()
		Unlock()
	}{&c.treeLifecycle, &c.mu, &store.mu} {
		lock.Lock()
		status, ok := peek()
		lock.Unlock()
		if ok || status.Complete {
			t.Fatalf("contended %T returned %+v, %v", lock, status, ok)
		}
	}
	if status, ok := peek(); !ok || status.Instance != 10 || !status.Complete || status.Refreshing {
		t.Fatalf("ready generation: %+v, %v", status, ok)
	}
	store.status.ValidatedAt = time.Time{}
	if status, ok := peek(); !ok || !status.Refreshing {
		t.Fatalf("expired coverage: %+v, %v", status, ok)
	}
	store.coverageChecked = time.Now()
	if status, ok := peek(); !ok || status.Refreshing {
		t.Fatalf("revalidated coverage: %+v, %v", status, ok)
	}
	repochange.Advance(root.Path)
	if status, ok := peek(); !ok || !status.Refreshing || store.building {
		t.Fatalf("stale generation: %+v, %v building=%v", status, ok, store.building)
	}
	store.retired = true
	if _, ok := peek(); ok {
		t.Fatal("retired store remained visible")
	}
	if count() != before {
		t.Fatalf("board status joined %d lock waits", count()-before)
	}
}

func TestPeekIndexStatusRevokesEqualEpochAfterPhysicalRebind(t *testing.T) {
	dir := t.TempDir()
	original, other := filepath.Join(dir, "root"), filepath.Join(dir, "other")
	testutil.FailErr(t, "original", os.Mkdir(original, 0700))
	testutil.FailErr(t, "other", os.Mkdir(other, 0700))
	root := Root{ID: "r", Path: original}
	store := &indexStore{storeCore: storeCore{root: root, instance: 10}}
	c := &TreeStores{trees: map[string]projectionStore{"index\x00" + rootKey("project", root): store}}
	originalEpoch := store.captureEpochLocked()
	if otherEpoch := repochange.CurrentEpoch(other); otherEpoch != originalEpoch {
		t.Fatalf("fixture requires matching initial epochs, got %v and %v", otherEpoch, originalEpoch)
	}
	check := func(refreshing bool) {
		t.Helper()
		status, ok := c.PeekIndexStatus(t.Context(), "project", root)
		if !ok || status.Refreshing != refreshing {
			t.Fatalf("want refreshing=%t, got %+v,%t", refreshing, status, ok)
		}
	}
	publish := func(revision uint64) {
		if revision > 1 {
			if full, changed := store.takeWork(originalEpoch); !full || len(changed) != 0 {
				t.Fatalf("rebind did not schedule a full walk: full=%t changed=%v", full, changed)
			}
		}
		store.publishFinalLocked(TreeStatus{State: StateReady, Complete: true, Revision: revision, ValidatedAt: time.Now()}, originalEpoch)
		check(false)
	}
	publish(1)
	saved := filepath.Join(dir, "saved")
	testutil.FailErr(t, "move original", os.Rename(original, saved))
	testutil.FailErr(t, "replace with alias", os.Symlink(other, original))
	c.observeTreeEpoch(original)
	check(true)
	// Late settlement of a pass that opened the original cannot acknowledge
	// work requested for a replacement with the same epoch number.
	store.publishFinalLocked(store.status, originalEpoch)
	check(true)
	publish(2)
	testutil.FailErr(t, "remove alias", os.Remove(original))
	testutil.FailErr(t, "restore original", os.Rename(saved, original))
	store.settleEpoch(originalEpoch)
	check(true)
	publish(3)
	repochange.Advance(other)
	check(false)
	repochange.Advance(original)
	check(true)
}
