package sourcecatalog

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/pagedview"
	"github.com/lycaon/lycaon/internal/testutil"
)

func setupSeededRoot(t *testing.T, name string) Root {
	t.Helper()
	dir := t.TempDir()
	testutil.FailErr(t, "write fixture file", os.WriteFile(filepath.Join(dir, name), []byte("hello\n"), 0o600))
	return Root{ID: "root-" + name, Path: dir}
}

func settleIndexRoot(t *testing.T, c *Catalog, projectID string, root Root) {
	t.Helper()
	reader, status, err := c.Trees.OpenIndex(t.Context(), projectID, root, 5*time.Second)
	testutil.FailErr(t, "open index to settle", err)
	if status.State != StateReady || reader == nil {
		t.Fatalf("expected settled ready index, got state=%q reader=%v", status.State, reader != nil)
	}
	testutil.FailErr(t, "close settled index reader", reader.Close())
	testutil.WaitFor(t, "index background build idle", func() bool {
		c.Trees.mu.Lock()
		defer c.Trees.mu.Unlock()
		for _, s := range c.Trees.trees {
			core := s.core()
			if core.projectID == projectID && core.root.Path == root.Path {
				core.mu.Lock()
				idle := !core.building
				core.mu.Unlock()
				return idle
			}
		}
		return true
	})
}

func settleSummaryRoot(t *testing.T, c *Catalog, projectID string, root Root, scope TreeScope) {
	t.Helper()
	reader, status, err := c.Trees.OpenSummary(t.Context(), projectID, root, scope, 5*time.Second)
	testutil.FailErr(t, "open summary to settle", err)
	if status.State != StateReady || reader == nil {
		t.Fatalf("expected settled ready summary, got state=%q reader=%v", status.State, reader != nil)
	}
	testutil.FailErr(t, "close settled summary reader", reader.Close())
	testutil.WaitFor(t, "summary background build idle", func() bool {
		c.Trees.mu.Lock()
		defer c.Trees.mu.Unlock()
		for _, s := range c.Trees.trees {
			core := s.core()
			if core.projectID == projectID && core.root.Path == root.Path {
				core.mu.Lock()
				idle := !core.building
				core.mu.Unlock()
				return idle
			}
		}
		return true
	})
}

func TestTreeStoresAtomicPinAndDeferredRetirement(t *testing.T) {
	t.Run("atomic_pin_blocks_capacity_eviction_for_index_and_summary", testTreeStoresAtomicPinBlocksEviction)
	t.Run("over_limit_pinned_store_evicts_on_release_without_new_open", testTreeStoresOverLimitEvictsOnRelease)
	t.Run("most_recently_used_store_not_evicted_when_other_stores_held", testTreeStoresMRUNotEvictedWhenOthersHeld)
	t.Run("suspend_project_stores_retires_immediately_and_expires_pinned_readers", testTreeStoresSuspendRetiresImmediately)
	t.Run("cancelled_reader_releases_pin_and_load_in_flight_blocks_eviction", testTreeStoresCancelledReaderReleasesPin)
	t.Run("unconditional_retirement_retires_pinned_store_and_readtx_returns_expired", testTreeStoresUnconditionalRetirement)
}

func testTreeStoresAtomicPinBlocksEviction(t *testing.T) {
	c := New()
	c.Trees.treeDir = t.TempDir()
	c.Trees.limit = 1
	t.Cleanup(func() { _ = c.Drain(context.Background()) })

	rootA := setupSeededRoot(t, "a.txt")
	rootB := setupSeededRoot(t, "b.txt")
	settleIndexRoot(t, c, "pA", rootA)

	// Acquire (lookup + atomic pin) root A, then admit unrelated root B over limit=1.
	sA, releaseA, err := c.Trees.acquireIndexStore(t.Context(), "pA", rootA)
	testutil.FailErr(t, "acquire index A", err)
	defer releaseA()

	sB, releaseB, err := c.Trees.acquireIndexStore(t.Context(), "pB", rootB)
	testutil.FailErr(t, "acquire index B", err)
	defer releaseB()
	if sB == nil {
		t.Fatal("expected index B admitted")
	}

	// Pinned store A must survive unrelated capacity eviction through openStore and readTx.
	status, err := openStore(t.Context(), sA, 0, c.Trees)
	testutil.FailErr(t, "openStore index A under over-limit capacity", err)
	if status.State != StateReady {
		t.Fatalf("index A state = %q, want ready", status.State)
	}
	db, tx, _, err := sA.readTx(t.Context(), status)
	testutil.FailErr(t, "readTx index A under over-limit capacity", err)
	_ = tx.Rollback()
	_ = db.Close()

	// Verify the same atomic pin guarantee for summaryStore.
	cSum := New()
	cSum.Trees.treeDir = t.TempDir()
	cSum.Trees.limit = 1
	t.Cleanup(func() { _ = cSum.Drain(context.Background()) })
	scope := TreeScope{Key: "default"}
	settleSummaryRoot(t, cSum, "pA", rootA, scope)

	sumA, relSumA, err := cSum.Trees.acquireSummaryStore(t.Context(), "pA", rootA, scope)
	testutil.FailErr(t, "acquire summary A", err)
	defer relSumA()

	_, relSumB, err := cSum.Trees.acquireSummaryStore(t.Context(), "pB", rootB, scope)
	testutil.FailErr(t, "acquire summary B", err)
	defer relSumB()

	sumStatus, err := openStore(t.Context(), sumA, 0, cSum.Trees)
	testutil.FailErr(t, "openStore summary A under over-limit capacity", err)
	if sumStatus.State != StateReady {
		t.Fatalf("summary A state = %q, want ready", sumStatus.State)
	}
	sdb, stx, _, err := sumA.readTx(t.Context(), sumStatus)
	testutil.FailErr(t, "readTx summary A under over-limit capacity", err)
	_ = stx.Rollback()
	_ = sdb.Close()
}

func testTreeStoresOverLimitEvictsOnRelease(t *testing.T) {
	c := New()
	c.Trees.treeDir = t.TempDir()
	c.Trees.limit = 1
	t.Cleanup(func() { _ = c.Drain(context.Background()) })

	rootA := setupSeededRoot(t, "a.txt")
	rootB := setupSeededRoot(t, "b.txt")

	// Nothing has read A, so no background work keeps it open besides the pin.
	sA, releaseA, err := c.Trees.acquireIndexStore(t.Context(), "pA", rootA)
	testutil.FailErr(t, "acquire index A", err)

	// Opening unrelated root B pushes resident count to 2 > limit(1) because A is pinned.
	_, releaseB, err := c.Trees.acquireIndexStore(t.Context(), "pB", rootB)
	testutil.FailErr(t, "acquire index B", err)
	defer releaseB()

	c.Trees.mu.Lock()
	residentDuringPin := len(c.Trees.trees)
	c.Trees.mu.Unlock()
	if residentDuringPin != 2 {
		t.Fatalf("resident stores while pinned = %d, want 2", residentDuringPin)
	}

	// Releasing A must immediately evict over-limit store A without needing another open.
	releaseA()

	c.Trees.mu.Lock()
	residentAfterRelease := len(c.Trees.trees)
	c.Trees.mu.Unlock()
	sA.mu.Lock()
	retiredA := sA.retired
	sA.mu.Unlock()
	if residentAfterRelease != 1 || !retiredA {
		t.Fatalf("after releasing over-limit A: resident=%d retiredA=%t, want (1, true)", residentAfterRelease, retiredA)
	}
}

// A store that background work or an overlay kept past the limit goes when that
// ends, without another open.
func TestTreeStoreOverLimitGoesWhenItsWorkEnds(t *testing.T) {
	for name, use := range map[string]func(t *testing.T, c *Catalog, s *indexStore) (end func()){
		"checkpoint": func(t *testing.T, _ *Catalog, s *indexStore) func() {
			held := make(chan struct{})
			s.checkpoint.Schedule(t.Context(), func(context.Context) (bool, error) {
				<-held
				return false, nil
			})
			return func() { close(held) }
		},
		"literal preparation": func(t *testing.T, c *Catalog, s *indexStore) func() {
			// The read below publishes the index, whose checkpoint would keep it open too.
			s.checkpoint.Drain()
			settleIndexRoot(t, c, s.projectID, s.root)
			reader, _, err := c.Trees.OpenIndex(t.Context(), s.projectID, s.root, 5*time.Second)
			testutil.FailErr(t, "open index reader", err)
			started, held := make(chan struct{}), make(chan struct{})
			query := LiteralQuery{IncludeKey: "test", Open: func(entry Entry) (io.ReadCloser, error) {
				close(started)
				<-held
				return literalTestOpener(s.root.Path)(entry)
			}}
			if !c.Literals.prepareIndexLiterals(t.Context(), reader, query) {
				t.Fatal("no literal preparation started")
			}
			testutil.FailErr(t, "close index reader", reader.Close())
			<-started
			return func() { close(held) }
		},
		"overlay": func(t *testing.T, _ *Catalog, s *indexStore) func() {
			overlay, err := newTreeOverlay(t.Context(), s)
			testutil.FailErr(t, "open overlay", err)
			return overlay.Close
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.Trees.treeDir = t.TempDir()
			c.Trees.limit = 1
			t.Cleanup(func() { _ = c.Drain(context.Background()) })
			rootA, rootB := setupSeededRoot(t, "a.txt"), setupSeededRoot(t, "b.txt")
			sA, releaseA, err := c.Trees.acquireIndexStore(t.Context(), "pA", rootA)
			testutil.FailErr(t, "acquire index A", err)
			end := use(t, c, sA)
			_, releaseB, err := c.Trees.acquireIndexStore(t.Context(), "pB", rootB)
			testutil.FailErr(t, "acquire index B", err)
			defer releaseB()
			releaseA()
			retired := func() bool {
				sA.mu.Lock()
				defer sA.mu.Unlock()
				return sA.retired
			}
			if retired() {
				t.Fatal("store A was retired in use")
			}
			end()
			testutil.WaitFor(t, "store A retired", retired)
		})
	}
}

func testTreeStoresMRUNotEvictedWhenOthersHeld(t *testing.T) {
	c := New()
	c.Trees.treeDir = t.TempDir()
	c.Trees.limit = 1
	t.Cleanup(func() { _ = c.Drain(context.Background()) })

	rootA := setupSeededRoot(t, "held.txt")
	rootB := setupSeededRoot(t, "recent.txt")
	settleIndexRoot(t, c, "pA", rootA)

	// Hold every other store in the cache.
	releaseA, err := c.Trees.HoldRoot(t.Context(), "pA", rootA)
	testutil.FailErr(t, "HoldRoot A", err)
	defer releaseA()

	// Open root B three times in a row, settling its background pass between
	// opens so releaseStore/reapStore evaluate capacity eviction on an idle
	// store. Because B is the most recently used store, releasing/reaping B
	// must not evict it, so all three opens reuse the same single built
	// instance.
	var firstInstance uint64
	for i := range 3 {
		reader, status, err := c.Trees.OpenIndex(t.Context(), "pB", rootB, 5*time.Second)
		testutil.FailErr(t, "open index B", err)
		if status.State != StateReady || reader == nil {
			t.Fatalf("open %d: expected ready index B, got state=%q reader=%v", i+1, status.State, reader != nil)
		}
		if i == 0 {
			firstInstance = status.Instance
		} else if status.Instance != firstInstance {
			_ = reader.Close()
			t.Fatalf("open %d rebuilt store B: instance=%d, want %d (1 build)", i+1, status.Instance, firstInstance)
		}
		testutil.FailErr(t, "close index B reader", reader.Close())
		testutil.WaitFor(t, "index B background work idle", func() bool {
			c.Trees.mu.Lock()
			defer c.Trees.mu.Unlock()
			for _, s := range c.Trees.trees {
				core := s.core()
				if core.projectID == "pB" && core.root.Path == rootB.Path {
					core.mu.Lock()
					idle := treeStoreEvictableLocked(s)
					core.mu.Unlock()
					return idle
				}
			}
			return true
		})
	}
}

func testTreeStoresSuspendRetiresImmediately(t *testing.T) {
	c := New()
	c.Trees.treeDir = t.TempDir()
	c.Trees.limit = 8
	t.Cleanup(func() { _ = c.Drain(context.Background()) })

	rootA := setupSeededRoot(t, "a.txt")
	settleIndexRoot(t, c, "pA", rootA)

	// Two concurrent brief readers pin store A.
	sA, release1, err := c.Trees.acquireIndexStore(t.Context(), "pA", rootA)
	testutil.FailErr(t, "acquire reader 1", err)
	sA2, release2, err := c.Trees.acquireIndexStore(t.Context(), "pA", rootA)
	testutil.FailErr(t, "acquire reader 2", err)
	if sA != sA2 {
		t.Fatal("expected concurrent readers to share resident store A")
	}

	// Park project pA while readers are active: suspension retires immediately via
	// beginRootRetirement, and pinned readers observe ErrExpired on readTx.
	c.Trees.SuspendProjectStores(t.Context(), "pA")
	sA.mu.Lock()
	retiredAfterSuspend := sA.retired
	sA.mu.Unlock()
	if !retiredAfterSuspend {
		t.Fatal("expected SuspendProjectStores to retire store A")
	}
	if _, _, _, err := sA.readTx(t.Context(), TreeStatus{State: StateReady}); !errors.Is(err, pagedview.ErrExpired) {
		t.Fatalf("readTx on suspended store err = %v, want %v", err, pagedview.ErrExpired)
	}
	release1()
	release2()
	c.Trees.mu.Lock()
	residentCount := len(c.Trees.trees)
	c.Trees.mu.Unlock()
	if residentCount != 0 {
		t.Fatalf("after suspend and release: resident=%d, want 0", residentCount)
	}
}

func testTreeStoresCancelledReaderReleasesPin(t *testing.T) {
	c := New()
	c.Trees.treeDir = t.TempDir()
	c.Trees.limit = 1
	t.Cleanup(func() { _ = c.Drain(context.Background()) })

	rootA := setupSeededRoot(t, "a.txt")
	rootB := setupSeededRoot(t, "b.txt")

	// Admit store A with an in-flight disk status load (status.State == "" and loading != nil).
	sA, err := c.Trees.indexStore(t.Context(), "pA", rootA)
	testutil.FailErr(t, "admit index A", err)
	loadGate := make(chan struct{})
	sA.mu.Lock()
	sA.status = TreeStatus{}
	sA.loading = loadGate
	sA.mu.Unlock()
	defer func() {
		sA.mu.Lock()
		if sA.loading == loadGate {
			sA.loading = nil
			close(loadGate)
		}
		sA.mu.Unlock()
	}()

	// Even with holders == 0, an in-flight load must block unrelated capacity eviction.
	_, releaseB, err := c.Trees.acquireIndexStore(t.Context(), "pB", rootB)
	testutil.FailErr(t, "acquire index B while A loading", err)
	defer releaseB()

	sA.mu.Lock()
	retiredWhileLoading := sA.retired
	sA.mu.Unlock()
	if retiredWhileLoading {
		t.Fatal("capacity eviction retired store A while load was in flight")
	}

	// A waiting reader whose context cancels must release its pin immediately on cancellation.
	cancelCtx, cancel := context.WithCancel(t.Context())
	cancel()
	_, _, err = c.Trees.OpenIndex(cancelCtx, "pA", rootA, time.Second)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("OpenIndex with canceled ctx = %v, want context.Canceled", err)
	}
	sA.mu.Lock()
	holdersAfterCancel := sA.holders
	sA.loading = nil
	close(loadGate)
	sA.mu.Unlock()
	if holdersAfterCancel != 0 {
		t.Fatalf("holders after canceled OpenIndex = %d, want 0", holdersAfterCancel)
	}

	// Once load finishes and B is released, over-limit eviction brings count back to limit.
	releaseB()
	c.Trees.reapStore(sA.treeKey, sA)
	c.Trees.mu.Lock()
	resident := len(c.Trees.trees)
	c.Trees.mu.Unlock()
	if resident != 1 {
		t.Fatalf("resident stores after load finished and release = %d, want 1", resident)
	}
}

func testTreeStoresUnconditionalRetirement(t *testing.T) {
	c := New()
	c.Trees.treeDir = t.TempDir()
	c.Trees.limit = 8
	t.Cleanup(func() { _ = c.Drain(context.Background()) })

	rootA := setupSeededRoot(t, "a.txt")
	settleIndexRoot(t, c, "pA", rootA)

	sA, releaseA, err := c.Trees.acquireIndexStore(t.Context(), "pA", rootA)
	testutil.FailErr(t, "acquire pinned store A", err)
	status, err := openStore(t.Context(), sA, 0, c.Trees)
	testutil.FailErr(t, "openStore before release", err)

	// Unconditional root retirement must retire sA immediately even while pinned.
	testutil.FailErr(t, "ReleaseTreeRoot", c.Trees.ReleaseTreeRoot(t.Context(), rootA.Path))
	sA.mu.Lock()
	retired := sA.retired
	sA.mu.Unlock()
	if !retired {
		t.Fatal("ReleaseTreeRoot did not unconditionally retire pinned store")
	}

	// readTx on the retired store must return pagedview.ErrExpired, never raw SQLITE_CANTOPEN.
	_, _, _, err = sA.readTx(t.Context(), status)
	if !errors.Is(err, pagedview.ErrExpired) {
		t.Fatalf("readTx after ReleaseTreeRoot = %v, want pagedview.ErrExpired", err)
	}

	// Reader finishing after unconditional eviction/retirement releases cleanly without panic.
	releaseA()
	releaseA()

	// ClearTreeStores and Drain also remain unconditional on pinned stores, and
	// acquiring a retired store fails fast with pagedview.ErrExpired (no blind retry).
	rootB := setupSeededRoot(t, "b.txt")
	settleIndexRoot(t, c, "pB", rootB)
	holdRelease, err := c.Trees.HoldRoot(t.Context(), "pB", rootB)
	testutil.FailErr(t, "HoldRoot B", err)
	stB, err := c.Trees.IndexStatus(t.Context(), "pB", rootB)
	testutil.FailErr(t, "IndexStatus B", err)
	if stB.State != StateReady {
		t.Fatalf("IndexStatus B state = %q, want ready", stB.State)
	}
	sB, releaseB, err := c.Trees.acquireIndexStore(t.Context(), "pB", rootB)
	testutil.FailErr(t, "acquire pinned store B", err)
	testutil.FailErr(t, "ClearTreeStores", c.Trees.ClearTreeStores(t.Context(), func() error { return nil }))
	sB.mu.Lock()
	retiredB := sB.retired
	sB.mu.Unlock()
	if !retiredB {
		t.Fatal("ClearTreeStores did not unconditionally retire pinned store")
	}
	releaseB()
	holdRelease()

	// Drain remains unconditional even while a store is pinned, and acquiring a
	// retired store fails fast with pagedview.ErrExpired (no blind retry).
	rootC := setupSeededRoot(t, "c.txt")
	settleIndexRoot(t, c, "pC", rootC)
	settleSummaryRoot(t, c, "pC", rootC, TreeScope{Key: "default"})
	sC, relC, err := c.Trees.acquireIndexStore(t.Context(), "pC", rootC)
	testutil.FailErr(t, "acquire index C", err)
	sumC, relSumC, err := c.Trees.acquireSummaryStore(t.Context(), "pC", rootC, TreeScope{Key: "default"})
	testutil.FailErr(t, "acquire summary C", err)
	testutil.FailErr(t, "Drain catalog while pinned", c.Drain(t.Context()))
	relC()
	relSumC()

	sC.mu.Lock()
	sC.retired = true
	sC.mu.Unlock()
	sumC.mu.Lock()
	sumC.retired = true
	sumC.mu.Unlock()
	if _, _, err := c.Trees.acquireIndexStore(t.Context(), "pC", rootC); !errors.Is(err, pagedview.ErrExpired) {
		t.Fatalf("acquireIndexStore on retired store = %v, want pagedview.ErrExpired", err)
	}
	if _, _, err := c.Trees.acquireSummaryStore(t.Context(), "pC", rootC, TreeScope{Key: "default"}); !errors.Is(err, pagedview.ErrExpired) {
		t.Fatalf("acquireSummaryStore on retired store = %v, want pagedview.ErrExpired", err)
	}
	ioErr := errors.New("synthetic read error")
	if got := (&storeCore{}).retiredReadErr(ioErr); !errors.Is(got, ioErr) {
		t.Fatalf("retiredReadErr on live store = %v, want original error", got)
	}
	if got := (&storeCore{retired: true}).retiredReadErr(ioErr); !errors.Is(got, pagedview.ErrExpired) {
		t.Fatalf("retiredReadErr on retired store = %v, want pagedview.ErrExpired", got)
	}
	if db, tx, _, err := sC.readTx(t.Context(), TreeStatus{}); !errors.Is(err, pagedview.ErrExpired) || db != nil || tx != nil {
		t.Fatalf("readTx on retired store = (db=%v tx=%v err=%v), want pagedview.ErrExpired", db, tx, err)
	}
}
