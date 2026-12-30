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
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workcount"
)

// A first index pass covers the whole tree; a named change is one more pass
// that covers only that change. Each started pass completes.
func TestIndexWalksCountPassesPerRoot(t *testing.T) {
	c, root := indexFixture(t)
	root.ID = "work-count-" + filepath.Base(filepath.Dir(root.Path))
	writeIndexFile(t, root.Path, "src/a.go", "package src\n")
	reader := waitIndex(t, c, root)
	fullStamp := func() time.Time {
		reader.store.mu.Lock()
		defer reader.store.mu.Unlock()
		return reader.store.wholeWalk
	}
	firstWalk := fullStamp()
	if firstWalk.IsZero() {
		t.Fatal("initial discovery did not record its coverage")
	}
	walks := func() (started, full, completed int64) {
		return catalogWalksStarted.Count(root.ID), catalogWalksFull.Count(root.ID), catalogWalksCompleted.Count(root.ID)
	}
	if started, full, completed := walks(); started != 1 || full != 1 || completed != 1 {
		t.Fatalf("first pass counted started %d, full %d, completed %d; want 1 each", started, full, completed)
	}

	writeIndexFile(t, root.Path, "src/b.go", "package src\n")
	c.InvalidateRoot(root.Path, "src")
	waitIndex(t, c, root)
	if !firstWalk.Equal(fullStamp()) {
		t.Fatal("subtree reconciliation replaced the whole-tree proof")
	}
	for range 4 {
		status, err := c.Trees.IndexStatus(t.Context(), "p", root)
		testutil.FailErr(t, "ready status", err)
		if status.Refreshing || !status.Complete {
			t.Fatalf("healthy unwatched index requested another pass: %+v", status)
		}
	}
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
	// Counts are process-wide; a key per fixture keeps repeated runs separate.
	operation := "readiness-wait-test-" + filepath.Base(filepath.Dir(root.Path))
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
	awaitIndexWorker(t, c, root)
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
		store := &indexStore{storeCore: storeCore{wholeWalk: start,
			root: root, building: true, done: make(chan struct{}), touched: start,
		}}
		store.publishFinalLocked(TreeStatus{State: StateReady, Complete: true, ValidatedAt: start}, repochange.CurrentEpoch(root.Path))
		status, err := openStore(t.Context(), store, time.Hour, &TreeStores{})
		testutil.FailErr(t, "open settled generation", err)
		if !status.Complete || status.Refreshing || !time.Now().Equal(start) {
			t.Fatalf("opening a settled generation took %v and returned %+v", time.Since(start), status)
		}
	})
}

func TestPeekIndexStatusNeverJoinsBoardContention(t *testing.T) {
	repochangetest.Acquire(t)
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
	store := &indexStore{storeCore: storeCore{wholeWalk: time.Now(), root: root, instance: 10, epoch: epoch, epochProbe: probe, status: TreeStatus{State: StateReady, Complete: true, Revision: 2, ValidatedAt: time.Now()}}}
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
	if status, ok := peek(); !ok || !status.Refreshing {
		t.Fatalf("absent watch extended an expired walk: %+v, %v", status, ok)
	}
	store.status.ValidatedAt = time.Now()
	store.wholeWalk = time.Time{}
	if status, ok := peek(); !ok || !status.Refreshing {
		t.Fatalf("delta or restored metadata certified a missing walk: %+v, %v", status, ok)
	}
	store.wholeWalk = store.status.ValidatedAt
	store.recordCoverageLocked(repochange.WatchCoverage{Watching: true, Complete: true, Opened: epoch}, false)
	if status, ok := peek(); !ok || !status.Refreshing {
		t.Fatalf("equal epoch concealed watch loss: %+v, %v", status, ok)
	}
	store.captureEpochLocked()
	if !store.full || !store.coverageChecked.IsZero() || !store.wholeWalk.IsZero() {
		t.Fatal("loss failed to request reconciliation")
	}
	store.takeWork(epoch)
	store.status.Error = "failed reconciliation"
	store.full = true
	if status, ok := peek(); !ok || status.Error == "" || !store.wholeWalk.IsZero() {
		t.Fatalf("failure restored watch proof: %+v %v", status, ok)
	}
	store.takeWork(epoch)
	store.status.Error = ""
	store.wholeWalk = time.Now()
	store.publishFinalLocked(store.status, epoch)
	if status, ok := peek(); !ok || status.Refreshing {
		t.Fatalf("recent complete walk did not restore an unwatched root: %+v, %v", status, ok)
	}
	repochangetest.Touch(t, root.Path)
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
	repochangetest.Acquire(t)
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
		store.wholeWalk = time.Now()
		store.publishFinalLocked(TreeStatus{State: StateReady, Complete: true, Revision: revision, ValidatedAt: store.wholeWalk}, originalEpoch)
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
	repochangetest.Touch(t, other)
	check(false)
	repochangetest.Touch(t, original)
	check(true)
}

func TestPeekIndexStatusRevokesWatchDuringWalk(t *testing.T) {
	root := Root{ID: "r", Path: t.TempDir()}
	repochangetest.Watch(t, root.Path)
	store := &indexStore{storeCore: storeCore{root: root, instance: 10}}
	c := &TreeStores{trees: map[string]projectionStore{"index\x00" + rootKey("project", root): store}}
	epoch := store.captureEpochLocked()
	publish := func() {
		store.wholeWalk = time.Now()
		store.publishFinalLocked(TreeStatus{State: StateReady, Complete: true, Revision: 2, ValidatedAt: store.wholeWalk}, epoch)
	}
	check := func(refresh bool) {
		t.Helper()
		status, ok := c.PeekIndexStatus(t.Context(), "project", root)
		if !ok || status.Refreshing != refresh {
			t.Fatalf("want refreshing=%t, got %+v, %v", refresh, status, ok)
		}
	}
	publish()
	check(false)
	if !store.lastWatch.Complete {
		t.Fatal("fixture needs a live watcher")
	}
	if _, ok := store.peekBoardLocked(Root{ID: root.ID, Path: root.Path, Within: filepath.Dir(root.Path)}); ok {
		t.Fatal("single-epoch peek certified a nested root")
	}
	repochange.CloseRoot(root.Path)
	if repochange.CurrentEpoch(root.Path) != epoch {
		t.Fatal("unexpected advance on close")
	}
	check(true)
	publish()
	if !store.full {
		t.Fatal("late publication forgot watch loss")
	}
	check(true)
	store.takeWork(epoch)
	publish()
	check(false)
	repochangetest.Watch(t, root.Path)
	check(true)
	epoch = store.captureEpochLocked()
	publish()
	check(true)
	if full, _ := store.takeWork(epoch); !full {
		t.Fatal("new watch trusted the unwatched interval")
	}
	publish()
	check(false)
}

func TestPeekIndexStatusRevokesReboundStreamBeforeNextProbe(t *testing.T) {
	path, replace := repochangetest.RebindableWatch(t)
	root := Root{ID: "r", Path: path}
	store := &indexStore{storeCore: storeCore{root: root, instance: 7}}
	epoch := store.captureEpochLocked()
	store.wholeWalk = time.Now()
	store.publishFinalLocked(TreeStatus{State: StateReady, Complete: true, Revision: 1, ValidatedAt: store.wholeWalk}, epoch)
	if status, ok := store.peekBoardLocked(root); !ok || status.Refreshing {
		t.Fatalf("initial generation: %+v,%v", status, ok)
	}
	replace()
	if status, ok := store.peekBoardLocked(root); !ok || !status.Refreshing {
		t.Fatalf("registration replaced between physical probes: %+v,%v", status, ok)
	}
	store.captureEpochLocked()
	if !store.full || !store.wholeWalk.IsZero() {
		t.Fatal("replacement left the old walk eligible")
	}
}

func TestPeekIndexStatusFirstRegistrationRequiresWalk(t *testing.T) {
	for _, unknown := range []bool{false, true} {
		root := Root{ID: "r", Path: t.TempDir()}
		repochangetest.Acquire(t)
		store := &indexStore{storeCore: storeCore{root: root, instance: 7}}
		epoch := store.captureEpochLocked()
		store.wholeWalk = time.Now()
		store.publishFinalLocked(TreeStatus{State: StateReady, Complete: true, Revision: 1, ValidatedAt: store.wholeWalk}, epoch)
		if unknown {
			store.lastWatch = repochange.WatchCoverage{}
		}
		writeIndexFile(t, root.Path, "missing.go", "package p")
		repochangetest.Watch(t, root.Path)
		// Even if an observer reports the opening epoch as settled, its
		// registration cannot cover a change predating that observer.
		store.observed = repochange.CurrentEpoch(root.Path)
		store.settleEpoch(epoch)
		if !store.full || !store.wholeWalk.IsZero() {
			t.Fatalf("unknown=%t: new registration trusted prior walk", unknown)
		}
		if status, ok := store.peekBoardLocked(root); !ok || !status.Refreshing {
			t.Fatalf("old publication escaped: %+v %v", status, ok)
		}
	}
}

func TestResumedSubtreeDoesNotValidateWholeWalk(t *testing.T) {
	c, root := indexFixture(t)
	writeIndexFile(t, root.Path, "src/file.go", "package src")
	s, w := indexWalkFixture(t, c, root)
	defer closeIndexWalkFixture(t, w)
	epoch := s.captureEpochLocked()
	s.takeWork(epoch)
	if dir := stepIndexDir(t, w); dir != "." {
		t.Fatalf("first directory=%q", dir)
	}
	testutil.FailErr(t, "resume frontier", w.prepare(t.Context(), false, nil))
	if dir := stepIndexDir(t, w); dir != "src" {
		t.Fatalf("resumed directory=%q", dir)
	}
	if dir := stepIndexDir(t, w); dir != "" {
		t.Fatalf("unexpected directory=%q", dir)
	}
	testutil.FailErr(t, "finish frontier", w.finish(t.Context(), epoch))
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.status.Complete || !s.wholeWalk.IsZero() {
		t.Fatalf("completed subtree status=%+v whole=%v", s.status, s.wholeWalk)
	}
}

func TestIndexRegistrationReconcilesUnobservedMembership(t *testing.T) {
	c, root := indexFixture(t)
	repochangetest.Acquire(t)
	writeIndexFile(t, root.Path, "old.go", "package p")
	before := waitIndex(t, c, root)
	if repochange.Coverage(root.Path).Watching {
		t.Fatal("unexpected initial watcher")
	}
	testutil.FailErr(t, "close old generation", before.Close())
	writeIndexFile(t, root.Path, "new.go", "package p")
	repochangetest.Watch(t, root.Path)
	repochangetest.SettleWatch(t, root.Path)
	after := waitIndex(t, c, root)
	got := indexedPaths(t, after, FileScope{Audience: HumanAudience, IncludeHidden: true})
	if len(got) != 2 || got[0] != "new.go" || got[1] != "old.go" {
		t.Fatalf("first watch reused stale root listing: %v", got)
	}
}

func TestDirectReaderFirstRegistrationRejectsUnobservedListing(t *testing.T) {
	c, root := indexFixture(t)
	repochangetest.Acquire(t)
	read := func() DirectoryListing {
		t.Helper()
		r := c.Directories.NewDirectoryReader("p", root)
		listing, err := r.ReadDirectory(t.Context(), ".", 0, nil)
		testutil.FailErr(t, "read root", err)
		testutil.FailErr(t, "close reader", r.Close(t.Context()))
		return listing
	}
	writeIndexFile(t, root.Path, "old.go", "package p")
	if first := read(); len(first.Entries) != 1 {
		t.Fatalf("initial=%+v", first)
	}
	writeIndexFile(t, root.Path, "new.go", "package p")
	repochangetest.Watch(t, root.Path)
	repochangetest.SettleWatch(t, root.Path)
	if after := read(); len(after.Entries) != 2 || after.Entries[0].Name != "new.go" || after.Reused {
		t.Fatalf("stale listing=%+v", after)
	}
	if warm := read(); len(warm.Entries) != 2 || !warm.Reused {
		t.Fatalf("stable listing=%+v", warm)
	}
}

func TestDirectReaderRegistrationBeforePublicationLeavesOldListingStale(t *testing.T) {
	c, root := indexFixture(t)
	repochangetest.Acquire(t)
	writeIndexFile(t, root.Path, "old.go", "package p")
	reader := c.Directories.NewDirectoryReader("p", root)
	old, err := reader.ReadDirectory(t.Context(), ".", 0, nil)
	testutil.FailErr(t, "collect root before watch", err)
	if len(old.Entries) != 1 || len(reader.pending) != 1 {
		t.Fatalf("expected pending listing: %+v", old)
	}
	store := reader.store
	floor := store.observationMark(".")
	writeIndexFile(t, root.Path, "new.go", "package p")
	repochangetest.Watch(t, root.Path)
	repochangetest.SettleWatch(t, root.Path)
	testutil.FailErr(t, "finish old observation", reader.Close(t.Context()))
	if store.observationMark(".") <= floor {
		t.Fatal("publication did not revoke old coverage")
	}
	late, err := store.readObservation(t.Context(), ".")
	testutil.FailErr(t, "read late observation", err)
	if store.observationFresh(late) {
		t.Fatal("old collection was certified by a new watch")
	}
	current := waitIndex(t, c, root)
	if got := indexedPaths(t, current, FileScope{Audience: HumanAudience, IncludeHidden: true}); len(got) != 2 || got[0] != "new.go" {
		t.Fatalf("recovery did not reconcile new membership: %v", got)
	}
}

func TestNestedListingDeclinesSeparateStreamWithoutRediscovery(t *testing.T) {
	c, parent := indexFixture(t)
	root := Root{ID: "nested-" + filepath.Base(filepath.Dir(parent.Path)), Path: filepath.Join(parent.Path, "sub"), Within: parent.Path}
	writeIndexFile(t, parent.Path, "sub/old.go", "package p")
	repochangetest.Watch(t, parent.Path)
	repochangetest.Watch(t, root.Path)
	repochangetest.SettleWatch(t, parent.Path)
	repochangetest.SettleWatch(t, root.Path)
	index := waitIndex(t, c, root)
	observation, err := index.store.readObservation(t.Context(), ".")
	testutil.FailErr(t, "read nested root observation", err)
	if !observation.Complete || !repochange.DirWatched(root.Path, ".") || index.store.observationFresh(observation) {
		t.Fatalf("nested root certified by unrelated stream: %+v", observation)
	}
	for range 3 {
		reader := c.Directories.NewDirectoryReader("p", root)
		listing, err := reader.ReadDirectory(t.Context(), ".", 0, nil)
		testutil.FailErr(t, "read nested membership", err)
		testutil.FailErr(t, "close nested reader", reader.Close(t.Context()))
		if len(listing.Entries) != 1 || listing.Entries[0].Name != "old.go" {
			t.Fatalf("nested listing changed: %+v", listing)
		}
		status, err := c.Trees.IndexStatus(t.Context(), "p", root)
		testutil.FailErr(t, "read nested index", err)
		if status.Refreshing || !status.Complete {
			t.Fatalf("nested fallback scheduled discovery: %+v", status)
		}
	}
	if passes := catalogWalksStarted.Count(root.ID); passes != 1 {
		t.Fatalf("nested discovery=%d want 1", passes)
	}
}

func TestUnavailableFirstWatchSampleDoesNotCertifyNextRegistration(t *testing.T) {
	root := Root{ID: "root", Path: t.TempDir()}
	repochangetest.Watch(t, root.Path)
	coverage := repochange.Coverage(root.Path)
	// A missing root cannot be sampled. This follows the same unavailable
	// branch as contention on the watcher registry.
	s := &storeCore{}
	if s.pollWatchLocked() || !s.watchSampled || s.lastWatch.Watching {
		t.Fatal("unknown first sample acquired authority")
	}
	s.root = root
	s.recordCoverageLocked(coverage, false)
	if !s.full {
		t.Fatal("accepted a new stream after an unknown sample")
	}
	s.takeWork(coverage.Opened)
	s.recordCoverageLocked(coverage, false)
	if s.full {
		t.Fatal("stable registration requested another walk")
	}
	initial := &storeCore{root: root}
	initial.recordCoverageLocked(coverage, false)
	if initial.full || !initial.lastWatch.SameContinuity(coverage) {
		t.Fatal("healthy first sample did not bind the first pass")
	}
}

// awaitIndexWorker joins the build worker. A generation is readable before
// the worker's final bookkeeping, which takes the store lock.
func awaitIndexWorker(t *testing.T, c *Catalog, root Root) {
	t.Helper()
	store, err := c.Trees.indexStore(t.Context(), "p", root)
	testutil.FailErr(t, "find the index store", err)
	store.mu.Lock()
	done, building := store.done, store.building
	store.mu.Unlock()
	if !building {
		return
	}
	select {
	case <-done:
	case <-t.Context().Done():
		t.Fatal("the index build worker never finished")
	}
}
