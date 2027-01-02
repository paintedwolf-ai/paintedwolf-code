package sourcecatalog

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/pagedview"
	"github.com/lycaon/lycaon/internal/testutil"
)

// A committed reconciliation folds its log back into the main file; the log
// left on disk is empty rather than the size of the generation.
func TestTreeReconcileTruncatesWriteAheadLog(t *testing.T) {
	c := treeTestCatalog(t)
	root := Root{ID: "root", Path: t.TempDir()}
	for i := range 64 {
		writeTreeTestFile(t, root.Path, filepath.Join("dir", string(rune('a'+i%26)), "file"+string(rune('a'+i%26))+".go"), "package material")
	}
	first := readyIndex(t, c, root)
	testutil.FailErr(t, "release pinned reader", first.Close())
	writeTreeTestFile(t, root.Path, "extra.go", "more")
	c.InvalidateRoot(root.Path)
	next := readyIndex(t, c, root)
	if next.Status.Revision <= first.Status.Revision {
		t.Fatalf("full reconcile did not advance: %+v", next.Status)
	}
	info, err := os.Stat(projectIndex(t, c, root).file + "-wal")
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		testutil.FailErr(t, "stat write-ahead log", err)
	}
	if err == nil && info.Size() != 0 {
		t.Fatalf("write-ahead log holds %d bytes after reconcile; want it truncated", info.Size())
	}
}

func TestTreeStoreRetentionRemovesOnlyUnusedGenerations(t *testing.T) {
	c := treeTestCatalog(t)
	root := Root{ID: "root", Path: t.TempDir()}
	writeTreeTestFile(t, root.Path, "a.go", "package source")
	_ = readyIndex(t, c, root)
	live := projectIndex(t, c, root)
	stale := time.Now().Add(-2 * defaultTreeStorePolicy().retention)
	testutil.FailErr(t, "age live generation", os.Chtimes(live.file, stale, stale))
	orphan := filepath.Join(c.Trees.treeDir, "0000deadbeef"+treeFileSuffix)
	orphanFiles := []string{orphan, orphan + "-wal", orphan + "-shm", orphan + "-journal"}
	for _, path := range orphanFiles {
		testutil.FailErr(t, "write orphan generation", os.WriteFile(path, []byte("stale"), 0o600))
		testutil.FailErr(t, "age orphan generation", os.Chtimes(path, stale, stale))
	}
	recent := filepath.Join(c.Trees.treeDir, "0000cafef00d"+treeFileSuffix)
	recentDB, err := openTreeDB(t.Context(), recent)
	testutil.FailErr(t, "open recent generation", err)
	testutil.FailErr(t, "close recent generation", recentDB.Close())
	removed, err := c.Trees.ReconcileTreeStores(t.Context(), nil)
	testutil.FailErr(t, "reconcile generations", err)
	if removed != 1 {
		t.Fatalf("removed %d generations, want the one stale orphan", removed)
	}
	for _, path := range orphanFiles {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("stale orphan %s survived: err=%v", path, err)
		}
	}
	if _, err := os.Stat(recent); err != nil {
		t.Fatalf("recent generation removed: %v", err)
	}
	if _, err := os.Stat(live.file); err != nil {
		t.Fatalf("open generation removed: %v", err)
	}
}

// An open stamps use on the file, so a root that is only ever read still
// counts as in use for retention.
func TestTreeOpenStampsUseForRetention(t *testing.T) {
	c := treeTestCatalog(t)
	root := Root{ID: "root", Path: t.TempDir()}
	writeTreeTestFile(t, root.Path, "a.go", "package source")
	_ = readyIndex(t, c, root)
	store := projectIndex(t, c, root)
	stale := time.Now().Add(-2 * defaultTreeStorePolicy().retention)
	testutil.FailErr(t, "age generation", os.Chtimes(store.file, stale, stale))
	store.mu.Lock()
	store.touched = time.Time{}
	store.mu.Unlock()
	_ = readyIndex(t, c, root)
	info, err := os.Stat(store.file)
	testutil.FailErr(t, "stat generation", err)
	if !info.ModTime().After(stale.Add(defaultTreeStorePolicy().retention)) {
		t.Fatalf("open did not stamp use: mtime=%s", info.ModTime())
	}
}

func TestClearTreeStoresRebuildsOnNextOpen(t *testing.T) {
	c := treeTestCatalog(t)
	root := Root{ID: "root", Path: t.TempDir()}
	writeTreeTestFile(t, root.Path, "a.go", "package source")
	first := readyIndex(t, c, root)
	file := projectIndex(t, c, root).file
	testutil.FailErr(t, "release reader", first.Close())
	testutil.FailErr(t, "clear generations", c.Trees.ClearTreeStores(context.Background(), nil))
	testutil.FailErr(t, "remove generation files", removeTreeStore(file))
	rebuilt := readyIndex(t, c, root)
	if files := indexedFileCount(t, rebuilt); files != 1 {
		t.Fatalf("rebuilt generation holds %d files", files)
	}
}

func TestClearTreeStoresExcludesNewAdmissionAndRetiresCapturedStore(t *testing.T) {
	c := treeTestCatalog(t)
	root := Root{ID: "root", Path: t.TempDir()}
	stale, err := c.Trees.indexStore(t.Context(), "p", root)
	testutil.FailErr(t, "create initial store", err)
	entered := make(chan struct{})
	release := make(chan struct{})
	cleared := make(chan error, 1)
	go func() {
		cleared <- c.Trees.ClearTreeStores(t.Context(), func() error {
			close(entered)
			<-release
			return nil
		})
	}()
	<-entered
	if _, err := openStore(t.Context(), stale, 0, c.Trees); !errors.Is(err, pagedview.ErrExpired) {
		t.Fatalf("captured store admitted work during clear: %v", err)
	}
	opened := make(chan *indexStore, 1)
	openErr := make(chan error, 1)
	started := make(chan struct{})
	go func() {
		close(started)
		store, err := c.Trees.indexStore(t.Context(), "p", root)
		opened <- store
		openErr <- err
	}()
	<-started
	runtime.Gosched()
	select {
	case <-opened:
		t.Fatal("new store admitted before catalog storage clear completed")
	default:
	}
	close(release)
	testutil.FailErr(t, "clear tree stores", <-cleared)
	next := <-opened
	testutil.FailErr(t, "open replacement store", <-openErr)
	if next == stale {
		t.Fatal("clear reused retired store")
	}
}

func TestReleaseTreeRootRemovesObsoleteCache(t *testing.T) {
	c := treeTestCatalog(t)
	root := Root{ID: "root", Path: t.TempDir()}
	writeTreeTestFile(t, root.Path, "a.go", "package source")
	reader := readyIndex(t, c, root)
	testutil.FailErr(t, "close reader", reader.Close())
	file := projectIndex(t, c, root).file

	testutil.FailErr(t, "release detached root", c.Trees.ReleaseTreeRoot(t.Context(), root.Path))
	if _, err := os.Stat(file); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("detached root cache remains: %v", err)
	}
}

func TestClearTreeStoresJoinsPreviouslyAdmittedWriter(t *testing.T) {
	c := treeTestCatalog(t)
	root := Root{ID: "root", Path: t.TempDir()}
	store, err := c.Trees.indexStore(t.Context(), "p", root)
	testutil.FailErr(t, "create store", err)
	unwrite, err := store.writer.Write(t.Context(), store.writable)
	testutil.FailErr(t, "admit writer", err)
	clearing := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- c.Trees.ClearTreeStores(t.Context(), func() error {
			close(clearing)
			return nil
		})
	}()
	testutil.WaitFor(t, "the store retires", func() bool {
		store.mu.Lock()
		defer store.mu.Unlock()
		return store.retired
	})
	select {
	case <-clearing:
		t.Fatal("storage clear overtook an admitted writer")
	default:
	}
	unwrite()
	select {
	case <-clearing:
	case <-t.Context().Done():
		t.Fatal("storage clear did not join released writer")
	}
	testutil.FailErr(t, "clear tree stores", <-done)
	if _, err := store.writer.Write(t.Context(), store.writable); !errors.Is(err, pagedview.ErrExpired) {
		t.Fatalf("retired store admitted writer: %v", err)
	}
}

func TestTreeStoreBudgetIncludesOpenStoreAndEvictsClosedLRU(t *testing.T) {
	c := treeTestCatalog(t)
	root := Root{ID: "root", Path: t.TempDir()}
	writeTreeTestFile(t, root.Path, "a.go", "package source")
	settleIndexRoot(t, c, "project", root)
	live := projectIndex(t, c, root)
	old := filepath.Join(c.Trees.treeDir, "old.db")
	recent := filepath.Join(c.Trees.treeDir, "recent.db")
	for _, file := range []string{old, recent} {
		database, err := openTreeDB(t.Context(), file)
		testutil.FailErr(t, "open closed fixture", err)
		_, err = database.ExecContext(t.Context(), "CREATE TABLE fixture(body BLOB); INSERT INTO fixture VALUES(zeroblob(65536))")
		testutil.FailErr(t, "populate closed fixture", err)
		testutil.FailErr(t, "close fixture", database.Close())
	}
	aged := time.Now().Add(-time.Hour)
	testutil.FailErr(t, "age LRU fixture", os.Chtimes(old, aged, aged))
	budget := mustTreeStoreBytes(t, live.file) + mustTreeStoreBytes(t, recent)
	if _, structure, err := statTreeStore(live.structureFile); err == nil {
		budget += structure
	} else if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stat the structure store: %v", err)
	}
	removed, err := c.Trees.reconcileTreeStores(t.Context(), nil, treeStorePolicy{retention: 24 * time.Hour, maxBytes: budget, vacuumPages: 2048})
	testutil.FailErr(t, "reconcile shared budget", err)
	if removed != 1 {
		t.Fatalf("removed=%d, want only closed LRU", removed)
	}
	if _, err := os.Stat(old); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("closed LRU survived open-store usage")
	}
	for _, file := range []string{live.file, recent} {
		if _, err := os.Stat(file); err != nil {
			t.Fatalf("retained store removed: %s: %v", file, err)
		}
	}
}

func TestRetainedTreeStoreReturnsFreePagesToFilesystem(t *testing.T) {
	c := treeTestCatalog(t)
	file := filepath.Join(c.Trees.treeDir, "retained.db")
	database, err := openTreeDB(t.Context(), file)
	testutil.FailErr(t, "open vacuum fixture", err)
	var mode int
	testutil.FailErr(t, "read vacuum mode", database.QueryRowContext(t.Context(), "PRAGMA auto_vacuum").Scan(&mode))
	if mode != 2 {
		t.Fatalf("new store vacuum mode=%d, want incremental", mode)
	}
	_, err = database.ExecContext(t.Context(), "CREATE TABLE fixture(body BLOB); INSERT INTO fixture VALUES(zeroblob(4194304)); PRAGMA wal_checkpoint(TRUNCATE)")
	testutil.FailErr(t, "populate vacuum fixture", err)
	before := mustTreeStoreBytes(t, file)
	_, err = database.ExecContext(t.Context(), "DELETE FROM fixture; PRAGMA wal_checkpoint(TRUNCATE)")
	testutil.FailErr(t, "free fixture pages", err)
	testutil.FailErr(t, "close vacuum fixture", database.Close())
	_, err = c.Trees.ReconcileTreeStores(t.Context(), nil)
	testutil.FailErr(t, "reclaim free pages", err)
	if after := mustTreeStoreBytes(t, file); after >= before {
		t.Fatalf("retained store did not shrink: before=%d after=%d", before, after)
	}
}
