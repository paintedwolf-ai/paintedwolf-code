package sourcecatalog

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"runtime"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/backgroundwork"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestTreeUnwatchedChangesReconcileAfterReuseWindow(t *testing.T) {
	c := treeTestCatalog(t)
	root := Root{ID: "root", Path: t.TempDir()}
	writeTreeTestFile(t, root.Path, "first.go", "first")
	first := readyIndex(t, c, root)
	writeTreeTestFile(t, root.Path, "unreported.go", "added without an event")
	store := projectIndex(t, c, root)
	store.mu.Lock()
	store.status.ValidatedAt = time.Now().Add(-repochange.CoverageRevalidationInterval - time.Minute)
	store.mu.Unlock()
	next := readyIndex(t, c, root)
	if files := indexedFileCount(t, next); files != 2 || next.Status.Revision <= first.Status.Revision {
		t.Fatalf("unwatched generation did not refresh: files=%d status=%+v", files, next.Status)
	}
}

func TestTreeEventOverflowFallsBackToBoundedReconciliation(t *testing.T) {
	s := &storeCore{}
	for i := range maxPendingTreePaths + 1000 {
		s.recordChanges([]string{fmt.Sprintf("file-%d", i)})
	}
	if !s.full || len(s.dirty) != 0 {
		t.Fatalf("overflow retained pending paths: full=%v paths=%d", s.full, len(s.dirty))
	}
}

func TestTreeReconcilesChangesArrivingDuringDiscovery(t *testing.T) {
	c := treeTestCatalog(t)
	root := Root{ID: "root", Path: t.TempDir()}
	writeTreeTestFile(t, root.Path, "a.go", "original")
	store := projectIndex(t, c, root)
	// Discovery takes its pending work, then waits for the writer held here.
	unlock, err := store.writer.Write(t.Context(), store.writable)
	testutil.FailErr(t, "hold the index writer", err)
	release := sync.OnceFunc(unlock)
	defer release()
	_, _, err = c.Trees.OpenIndex(t.Context(), "project", root, 0)
	testutil.FailErr(t, "start discovery", err)
	testutil.WaitFor(t, "discovery takes its work", func() bool {
		store.mu.Lock()
		defer store.mu.Unlock()
		return store.building && !store.full
	})
	writeTreeTestFile(t, root.Path, "a.go", "updated material")
	c.InvalidateRoot(root.Path, "a.go")
	release()
	testutil.WaitFor(t, "discovery settles", func() bool {
		status, err := openStore(t.Context(), store, time.Second)
		testutil.FailErr(t, "read index status", err)
		return status.Complete && !status.Refreshing
	})
	entries, err := readyIndex(t, c, root).FilePage(t.Context(), FileScope{}, "", TreeFilePageLimit)
	testutil.FailErr(t, "reconciled files", err)
	if len(entries) != 1 || entries[0].Size != int64(len("updated material")) {
		t.Fatalf("discovery lost concurrent edit: %+v", entries)
	}
}

func TestTreeColdReadDoesNotWaitForIndexer(t *testing.T) {
	c := treeTestCatalog(t)
	root := Root{ID: "root", Path: t.TempDir()}
	writeTreeTestFile(t, root.Path, "a.go", "package source")
	c.Trees.broker = backgroundwork.New(map[backgroundwork.Resource]backgroundwork.Limits{backgroundwork.ResourceDirectory: {Total: 1, PerLane: 1}})
	release, err := c.Trees.broker.Acquire(t.Context(), backgroundwork.Request{Key: "hold", Lane: root.Path, Resources: []backgroundwork.Resource{backgroundwork.ResourceDirectory}})
	testutil.FailErr(t, "hold indexing lane", err)
	defer release()
	r, status, err := c.Trees.OpenIndex(t.Context(), "project", root, 0)
	testutil.FailErr(t, "cold nonblocking read", err)
	if r != nil || status.State != StateWarming || !status.Refreshing {
		t.Fatalf("cold status=%+v reader=%v", status, r)
	}
	testutil.FailErr(t, "cancel queued indexing", c.Drain(t.Context()))
}

func TestTreeRestartServesPersistedGenerationDuringReconciliation(t *testing.T) {
	c := treeTestCatalog(t)
	root := Root{ID: "root", Path: t.TempDir()}
	writeTreeTestFile(t, root.Path, "a.go", "package source")
	first := readyIndex(t, c, root)
	// The first engine exits before the second opens its file.
	testutil.FailErr(t, "stop first engine", c.Drain(t.Context()))
	restarted := treeTestCatalog(t)
	restarted.Trees.treeDir = c.Trees.treeDir
	restarted.Trees.broker = backgroundwork.New(map[backgroundwork.Resource]backgroundwork.Limits{backgroundwork.ResourceDirectory: {Total: 1, PerLane: 1}})
	release, err := restarted.Trees.broker.Acquire(t.Context(), backgroundwork.Request{Key: "hold", Lane: root.Path, Resources: []backgroundwork.Resource{backgroundwork.ResourceDirectory}})
	testutil.FailErr(t, "hold startup reconciliation", err)
	defer release()
	r, status, err := restarted.Trees.OpenIndex(t.Context(), "project", root, 0)
	testutil.FailErr(t, "reopen persisted view", err)
	if r == nil {
		t.Fatalf("persisted view unavailable: %+v", status)
	}
	defer func() { _ = r.Close() }()
	if files := indexedFileCount(t, r); files != 1 || status.Revision != first.Status.Revision || !status.Refreshing {
		t.Fatalf("persisted files=%d status=%+v", files, status)
	}
	testutil.FailErr(t, "drain startup refresh", restarted.Drain(context.Background()))
}

func TestScopedRootInvalidationRebasesParentEvents(t *testing.T) {
	c := treeTestCatalog(t)
	parent := t.TempDir()
	writeTreeTestFile(t, parent, "nested/old.go", "old")
	root := Root{ID: "nested", Path: parent + "/nested", Within: parent}
	_ = readyIndex(t, c, root)
	writeTreeTestFile(t, parent, "nested/new.go", "new")
	c.InvalidateRoot(parent, "nested/new.go")
	r := readyIndex(t, c, root)
	if files := indexedFileCount(t, r); files != 2 {
		t.Fatalf("scoped index holds %d files", files)
	}
}

func TestTreeReadTransactionIsReadOnly(t *testing.T) {
	c := treeTestCatalog(t)
	root := Root{ID: "root", Path: t.TempDir()}
	r := readyIndex(t, c, root)
	ctx := t.Context()
	if _, err := r.tx.ExecContext(ctx, "DELETE FROM nodes"); err == nil {
		t.Fatal("read generation allowed mutation")
	}
}

func TestSuspendProjectStoresRetiresInMemoryProjection(t *testing.T) {
	c := treeTestCatalog(t)
	root := Root{ID: "root", Path: t.TempDir()}
	writeTreeTestFile(t, root.Path, "main.go", "package main")
	r := readyIndex(t, c, root)
	_ = r.Close()

	c.Trees.mu.Lock()
	storeCount := len(c.Trees.trees)
	c.Trees.mu.Unlock()
	if storeCount == 0 {
		t.Fatal("expected cached tree store")
	}

	c.Trees.SuspendProjectStores("project")

	c.Trees.mu.Lock()
	afterCount := len(c.Trees.trees)
	c.Trees.mu.Unlock()
	if afterCount != 0 {
		t.Fatalf("expected 0 stores after suspend, got %d", afterCount)
	}

	reopened := readyIndex(t, c, root)
	if files := indexedFileCount(t, reopened); files != 1 {
		t.Fatalf("expected 1 file after disk reload, got %d", files)
	}
}

func trackTreeLockHolds(t *testing.T) func() (map[treeLock]int, map[treeLock]int) {
	t.Helper()
	var mu sync.Mutex
	held := map[uint64]map[treeLock]int{}
	acquires, fileCalls := map[treeLock]int{}, map[treeLock]int{}
	probe := &treeLockProbe{
		acquired: func(lock treeLock) {
			id := goroutineID()
			mu.Lock()
			defer mu.Unlock()
			if held[id] == nil {
				held[id] = map[treeLock]int{}
			}
			held[id][lock]++
			acquires[lock]++
		},
		released: func(lock treeLock) {
			id := goroutineID()
			mu.Lock()
			defer mu.Unlock()
			if held[id][lock] > 0 {
				held[id][lock]--
			}
		},
		filesystemCall: func() {
			id := goroutineID()
			mu.Lock()
			defer mu.Unlock()
			for lock, count := range held[id] {
				if count > 0 {
					fileCalls[lock]++
				}
			}
		},
	}
	if !holds.probe.CompareAndSwap(nil, probe) {
		t.Fatal("tree lock tracking already active")
	}
	stop := func() { holds.probe.CompareAndSwap(probe, nil) }
	t.Cleanup(stop)
	return func() (map[treeLock]int, map[treeLock]int) {
		stop()
		mu.Lock()
		defer mu.Unlock()
		return maps.Clone(acquires), maps.Clone(fileCalls)
	}
}

func goroutineID() uint64 {
	var buf [64]byte
	header := buf[:runtime.Stack(buf[:], false)]
	header = bytes.TrimPrefix(header, []byte("goroutine "))
	id, _ := strconv.ParseUint(string(header[:bytes.IndexByte(header, ' ')]), 10, 64)
	return id
}

// Every tree-store lock guards memory only: across admission, eviction,
// concurrent first opens, holds, suspension, fencing, release, retention,
// drain and clearing, no filesystem call runs while one is held.
func TestTreeStoreLocksAreHeldOverNoFilesystemCall(t *testing.T) {
	c := treeTestCatalog(t)
	c.Trees.limit = 2
	project := "project"
	roots := make([]Root, 4)
	for i := range roots {
		roots[i] = Root{ID: fmt.Sprintf("root-%d", i), Path: t.TempDir()}
		writeTreeTestFile(t, roots[i].Path, "main.go", "package main")
	}
	stop := trackTreeLockHolds(t)
	for _, root := range roots[:3] {
		_ = readyIndex(t, c, root).Close()
	}
	_ = readyIndex(t, c, roots[0]).Close()
	var opens sync.WaitGroup
	for range 4 {
		opens.Go(func() {
			reader, _, err := c.Trees.OpenIndex(t.Context(), project, roots[3], 0)
			testutil.FailErr(t, "open new root concurrently", err)
			_ = reader.Close()
		})
	}
	opens.Wait()
	release, err := c.Trees.HoldRoot(t.Context(), project, roots[3])
	testutil.FailErr(t, "hold root", err)
	release()
	c.Trees.SuspendProjectStores(project)
	_ = readyIndex(t, c, roots[1]).Close()
	resume, err := c.Trees.FenceBindings(t.Context(), project, []string{roots[1].Path})
	testutil.FailErr(t, "fence binding", err)
	resume()
	testutil.FailErr(t, "release root", c.Trees.ReleaseTreeRoot(t.Context(), roots[2].Path))
	_, err = c.Trees.reconcileTreeStores(t.Context(), treeStorePolicy{retention: time.Nanosecond})
	testutil.FailErr(t, "reconcile retention", err)
	_ = readyIndex(t, c, roots[0]).Close()
	testutil.FailErr(t, "drain", c.Trees.Drain(t.Context()))
	testutil.FailErr(t, "clear", c.Trees.ClearTreeStores(t.Context(), func() error { return nil }))
	acquires, fileCalls := stop()
	for _, lock := range []treeLock{treeStoresLock, treeLifecycleLock, treeStoreLock} {
		if acquires[lock] == 0 {
			t.Errorf("workload never took %s", lock)
		}
		if fileCalls[lock] != 0 {
			t.Errorf("%s was held over %d filesystem calls", lock, fileCalls[lock])
		}
	}
}
