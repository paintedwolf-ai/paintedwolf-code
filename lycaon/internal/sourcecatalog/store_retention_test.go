package sourcecatalog

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/pagedview"
	"github.com/lycaon/lycaon/internal/sourcecatalog/declindex"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestShippedTreeStorePolicy(t *testing.T) {
	raw, err := config.Read(config.StorageSourceCatalog)
	testutil.FailErr(t, "read shipped source retention", err)
	policy, err := decodeTreeStorePolicy(raw)
	testutil.FailErr(t, "decode shipped source retention", err)
	if policy.retention != 14*24*time.Hour || policy.maxBytes != 1610612736 || policy.vacuumPages != 2048 {
		t.Fatalf("unexpected shipped retention policy: %+v", policy)
	}
	if got := defaultTreeStorePolicy(); got != policy {
		t.Fatalf("loaded policy=%+v, want %+v", got, policy)
	}
}

func TestTreeStorePolicyRejectsInvalidBudgets(t *testing.T) {
	for name, raw := range map[string]string{
		"malformed": "source_catalog: [",
		"missing":   "source_catalog: {}",
		"age":       "source_catalog: {retention_days: -1, max_total_bytes: 1024, vacuum_pages: 10}",
		"bytes":     "source_catalog: {retention_days: 1, max_total_bytes: 0, vacuum_pages: 10}",
		"vacuum":    "source_catalog: {retention_days: 1, max_total_bytes: 1024, vacuum_pages: -10}",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := decodeTreeStorePolicy([]byte(raw)); err == nil {
				t.Fatal("invalid retention policy was accepted")
			}
		})
	}
}

func TestVacuumPreservesIdleStoreLastUse(t *testing.T) {
	catalog := treeTestCatalog(t)
	old := filepath.Join(catalog.Trees.treeDir, "z-old.db")
	recent := filepath.Join(catalog.Trees.treeDir, "a-recent.db")
	for _, file := range []string{old, recent} {
		database, err := openTreeDB(t.Context(), file)
		testutil.FailErr(t, "open retained store", err)
		_, err = database.ExecContext(t.Context(), "CREATE TABLE fixture(body BLOB); INSERT INTO fixture VALUES(zeroblob(1048576)); PRAGMA wal_checkpoint(TRUNCATE)")
		testutil.FailErr(t, "populate retained store", err)
		if file == old {
			_, err = database.ExecContext(t.Context(), "DELETE FROM fixture; PRAGMA wal_checkpoint(TRUNCATE)")
			testutil.FailErr(t, "free old store pages", err)
		}
		testutil.FailErr(t, "close retained store", database.Close())
	}
	lastUsed := time.Now().Add(-time.Hour)
	testutil.FailErr(t, "mark old store idle", os.Chtimes(old, lastUsed, lastUsed))
	lastUsed = mustLastTreeUse(t, old)
	_, err := catalog.Trees.reconcileTreeStores(t.Context(), nil, treeStorePolicy{retention: 24 * time.Hour, maxBytes: 1 << 30, vacuumPages: 2048})
	testutil.FailErr(t, "reclaim idle stores without eviction", err)
	if got := mustLastTreeUse(t, old); !got.Equal(lastUsed) {
		t.Fatalf("vacuum renewed idle store use: got %s, want %s", got, lastUsed)
	}
	removed, err := catalog.Trees.reconcileTreeStores(t.Context(), nil, treeStorePolicy{retention: 24 * time.Hour, maxBytes: mustTreeStoreBytes(t, recent), vacuumPages: 2048})
	testutil.FailErr(t, "reconcile old and recent stores", err)
	if removed != 1 {
		t.Fatalf("removed=%d, want one oldest idle store", removed)
	}
	if _, err := os.Stat(old); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("vacuum changed eviction order: old store still exists: %v", err)
	}
	if _, err := os.Stat(recent); err != nil {
		t.Fatalf("recent store removed before vacuumed old store: %v", err)
	}
}

func TestReconcileTreeStoresRemovesRetiredDeclarationDirs(t *testing.T) {
	catalog := treeTestCatalog(t)
	retired := filepath.Join(catalog.Trees.treeDir, "declarations-v1")
	current := filepath.Join(catalog.Trees.treeDir, declarationStoreDirName)
	testutil.FailErr(t, "mkdir retired", os.MkdirAll(retired, 0o700))
	testutil.FailErr(t, "write retired db", os.WriteFile(filepath.Join(retired, "stale.db-wal"), []byte("stale"), 0o600))
	testutil.FailErr(t, "mkdir current", os.MkdirAll(current, 0o700))

	_, err := catalog.Trees.reconcileTreeStores(t.Context(), nil, treeStorePolicy{retention: 24 * time.Hour, maxBytes: 1 << 30, vacuumPages: 2048})
	testutil.FailErr(t, "reconcile retired declaration dirs", err)
	if _, err := os.Stat(retired); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("retired declarations-v1 dir still exists: %v", err)
	}
	if _, err := os.Stat(current); err != nil {
		t.Fatalf("current declaration dir removed: %v", err)
	}
}

func TestTreeEvictionDoesNotWaitForAnotherRoot(t *testing.T) {
	t.Setenv("LYCAON_CONFIG_DIR", t.TempDir())
	catalog := New()
	trees := catalog.Trees
	trees.limit = 2
	t.Cleanup(func() { testutil.FailErr(t, "drain eviction fixture", catalog.Drain(context.Background())) })

	busyRoot := Root{ID: "busy", Path: t.TempDir()}
	idleRoot := Root{ID: "idle", Path: t.TempDir()}
	newRoot := Root{ID: "new", Path: t.TempDir()}
	busy, err := trees.indexStore(t.Context(), "project", busyRoot)
	testutil.FailErr(t, "open busy root store", err)
	idle, err := trees.indexStore(t.Context(), "project", idleRoot)
	testutil.FailErr(t, "open idle root store", err)

	busy.mu.Lock()
	admitted := make(chan error, 1)
	go func() {
		_, err := trees.indexStore(t.Context(), "project", newRoot)
		admitted <- err
	}()
	select {
	case err = <-admitted:
		busy.mu.Unlock()
	case <-time.After(2 * time.Second):
		busy.mu.Unlock()
		<-admitted
		t.Fatal("admitting an unrelated root waited for a busy tree store")
	}
	testutil.FailErr(t, "admit unrelated root", err)
	if busy.retired || !idle.retired {
		t.Fatalf("retired busy root = %v, idle root = %v", busy.retired, idle.retired)
	}
}

// Another root's admission makes the selected store compete for the one slot.
func evictionCandidate(t *testing.T) (*indexStore, func()) {
	t.Helper()
	t.Setenv("LYCAON_CONFIG_DIR", t.TempDir())
	catalog := New()
	catalog.Trees.limit = 1
	t.Cleanup(func() { testutil.FailErr(t, "drain eviction fixture", catalog.Drain(context.Background())) })
	admit := func() *indexStore {
		t.Helper()
		store, err := catalog.Trees.indexStore(t.Context(), "project", Root{ID: "root", Path: t.TempDir()})
		testutil.FailErr(t, "admit eviction candidate", err)
		return store
	}
	return admit(), func() { admit() }
}

func TestTreeEvictionRechecksPinAdmittedAfterSelection(t *testing.T) {
	store, evict := evictionCandidate(t)
	generation, segment, page := lifecycleGeneration(t, store, 1)
	store.mu.Lock()
	store.initializeStructureLocked()
	releases := store.installStructureLocked(generation)
	selected := treeStoreEvictableLocked(store)
	store.mu.Unlock()
	releases.run()
	if !selected {
		t.Fatal("idle store was not an eviction candidate")
	}
	// Another caller enters after selection and before retirement takes the lock.
	pin, err := store.retainGeneration(1, false)
	testutil.FailErr(t, "retain selected generation", err)
	defer pin.Release()
	evict()
	if store.retired {
		t.Fatal("eviction retired a newly pinned generation")
	}
	_, err = segment.bytes.Read(t.Context(), page&structuralOffsetMask)
	testutil.FailErr(t, "read generation protected from eviction", err)
	// The head and latest-complete snapshot own independent references. The pin
	// prevents retirement from releasing either while coordinates are active.
	if segment.refs.Load() != 2 {
		t.Fatalf("protected segment references = %d", segment.refs.Load())
	}
	pin.Release()
	evict()
	if !store.retired {
		t.Fatal("released store remained ineligible for retirement")
	}
	if _, err := segment.bytes.Read(t.Context(), page&structuralOffsetMask); !errors.Is(err, errStructuralSegmentsClosed) {
		t.Fatalf("retired segment remains readable: %v", err)
	}
	if segment.refs.Load() != 0 {
		t.Fatalf("retired segment released more than once: %d", segment.refs.Load())
	}
}

// Review overlays write into their store between frames, when no navigation
// or pin holds it. Retiring it under an open overlay would fail every later
// write with ErrExpired.
func TestTreeEvictionSkipsStoreWithOpenOverlay(t *testing.T) {
	store, evict := evictionCandidate(t)
	overlay, err := newTreeOverlay(t.Context(), store)
	testutil.FailErr(t, "open overlay", err)
	store.mu.Lock()
	selected := treeStoreEvictableLocked(store)
	store.mu.Unlock()
	if selected {
		t.Fatal("eviction selected a store whose overlay is open")
	}
	evict()
	if store.retired {
		t.Fatal("eviction retired a store whose overlay is open")
	}
	testutil.FailErr(t, "write through the open overlay", overlay.Release(t.Context()))
	overlay.Close()
	evict()
	if !store.retired {
		t.Fatal("store stayed ineligible after its overlay closed")
	}
}

// contextStep runs step when the context is consulted for the nth time.
type contextStep struct {
	context.Context
	left atomic.Int64
	step func()
}

func (c *contextStep) consulted() {
	if c.left.Add(-1) == 0 {
		c.step()
	}
}
func (c *contextStep) Done() <-chan struct{} { c.consulted(); return c.Context.Done() }
func (c *contextStep) Err() error            { c.consulted(); return c.Context.Err() }
func (c *contextStep) Value(key any) any     { c.consulted(); return c.Context.Value(key) }

// Wherever retirement meets an overlay that is opening, either the store stays
// or the overlay is refused.
func TestOpenOverlayNeverHoldsARetiredStore(t *testing.T) {
	refused := 0
	for n := int64(1); ; n++ {
		store, _ := evictionCandidate(t)
		ctx := &contextStep{Context: t.Context(), step: func() {
			store.mu.Lock()
			_, release := retireTreeStoreLocked(store)
			store.mu.Unlock()
			release()
		}}
		ctx.left.Store(n)
		overlay, err := newTreeOverlay(ctx, store)
		reached := ctx.left.Load() <= 0
		store.mu.Lock()
		retired := store.retired
		store.mu.Unlock()
		switch {
		case err == nil && retired:
			t.Fatalf("retirement at consultation %d left an open overlay in a retired store", n)
		case err != nil && (!retired || !errors.Is(err, pagedview.ErrExpired)):
			t.Fatalf("open overlay with retirement at consultation %d: %v", n, err)
		case err != nil:
			refused++
		default:
			overlay.Close()
		}
		if !reached {
			break
		}
	}
	if refused == 0 {
		t.Fatal("retirement never met an opening overlay")
	}
}

// An open view reads its root between frames without pinning a generation.
// Its hold keeps the store through store-count eviction until released.
func TestTreeEvictionSkipsHeldRoot(t *testing.T) {
	t.Setenv("LYCAON_CONFIG_DIR", t.TempDir())
	catalog := New()
	t.Cleanup(func() { testutil.FailErr(t, "drain catalog", catalog.Drain(context.Background())) })
	held := Root{ID: "held", Path: t.TempDir()}
	release, err := catalog.Trees.HoldRoot(t.Context(), "project", held)
	testutil.FailErr(t, "hold root", err)
	store, err := catalog.Trees.indexStore(t.Context(), "project", held)
	testutil.FailErr(t, "resolve held store", err)
	churn := func(prefix string) {
		for i := range catalog.Trees.limit + 4 {
			_, err := catalog.Trees.indexStore(t.Context(), "project", Root{ID: fmt.Sprintf("%s-%d", prefix, i), Path: t.TempDir()})
			testutil.FailErr(t, "open another root", err)
		}
	}
	churn("while-held")
	store.mu.Lock()
	retired := store.retired
	store.mu.Unlock()
	if retired {
		t.Fatal("eviction retired a held root")
	}
	release()
	release()
	churn("after-release")
	store.mu.Lock()
	retired = store.retired
	store.mu.Unlock()
	if !retired {
		t.Fatal("released root stayed resident past the store bound")
	}
}

// A reader pinned to an earlier generation defers truncation; it must not
// hold the writer lock against every writer until the busy timeout.
func TestTruncateTreeWALDoesNotStallWritersBehindAPinnedReader(t *testing.T) {
	ctx := context.Background()
	file := filepath.Join(t.TempDir(), "tree"+treeFileSuffix)
	db, err := openTreeDB(ctx, file)
	testutil.FailErr(t, "open tree store", err)
	t.Cleanup(func() { _ = db.Close() })
	_, err = db.ExecContext(ctx, "CREATE TABLE rows_written (v INTEGER); INSERT INTO rows_written VALUES (1)")
	testutil.FailErr(t, "seed", err)

	reader, err := openTreeDB(ctx, file)
	testutil.FailErr(t, "open reader", err)
	t.Cleanup(func() { _ = reader.Close() })
	pinned, err := reader.BeginTx(ctx, nil)
	testutil.FailErr(t, "pin reader", err)
	t.Cleanup(func() { _ = pinned.Rollback() })
	var n int
	testutil.FailErr(t, "read", pinned.QueryRowContext(ctx, "SELECT count(*) FROM rows_written").Scan(&n))
	_, err = db.ExecContext(ctx, "INSERT INTO rows_written VALUES (2)")
	testutil.FailErr(t, "write past the pinned snapshot", err)

	writer, err := openTreeDB(ctx, file)
	testutil.FailErr(t, "open writer", err)
	t.Cleanup(func() { _ = writer.Close() })
	_, err = writer.ExecContext(ctx, "PRAGMA busy_timeout=100")
	testutil.FailErr(t, "shorten writer wait", err)

	// Run checkpoint concurrently with a writer behind the pinned reader so
	// a blocking checkpoint would trip the 100ms busy_timeout.
	checkpointDone := make(chan struct{})
	go func() {
		defer close(checkpointDone)
		truncateTreeWAL(ctx, file)
	}()
	_, err = writer.ExecContext(ctx, "INSERT INTO rows_written VALUES (3)")
	testutil.FailErr(t, "write during checkpoint behind pinned reader", err)
	<-checkpointDone
}

func TestReconcileRemovesParkedAndDetachedDeclarationStoreAndKeepsInUse(t *testing.T) {
	ctx := t.Context()
	treeDir := filepath.Join(t.TempDir(), "trees")
	rootDetached := Root{ID: "detached", Path: t.TempDir()}
	rootActive := Root{ID: "active", Path: t.TempDir()}
	testutil.FailErr(t, "write detached file", os.WriteFile(filepath.Join(rootDetached.Path, "a.go"), []byte("DECL function Detached\n"), 0o600))
	testutil.FailErr(t, "write active file", os.WriteFile(filepath.Join(rootActive.Path, "b.go"), []byte("DECL function Active\n"), 0o600))

	ext := &countingDeclExtractor{}
	cat1 := New()
	cat1.Trees.treeDir = treeDir
	t.Cleanup(func() { testutil.FailErr(t, "drain cat1", cat1.Drain(context.Background())) })

	for _, root := range []Root{rootDetached, rootActive} {
		_, err := cat1.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
			ProjectID: "p1",
			Root:      root,
			Scope:     FileScope{Audience: HumanAudience, IncludeHidden: true},
			Extractor: ext,
		})
		testutil.FailErr(t, "warm declarations for "+root.ID, err)
	}
	detachedStore, err := cat1.Trees.declManager().StoreFor(ctx, declindex.Tree{Key: rootKey("p1", rootDetached), ProjectID: "p1", RootID: rootDetached.ID, RootPath: rootDetached.Path})
	testutil.FailErr(t, "detached decl store", err)
	activeStore, err := cat1.Trees.declManager().StoreFor(ctx, declindex.Tree{Key: rootKey("p1", rootActive), ProjectID: "p1", RootID: rootActive.ID, RootPath: rootActive.Path})
	testutil.FailErr(t, "active decl store", err)
	detachedFile := detachedStore.File()
	activeFile := activeStore.File()

	// Park the project, then detach rootDetached while nothing is in memory.
	cat1.Trees.SuspendProjectStores(ctx, "p1")
	testutil.FailErr(t, "detach parked root", cat1.Trees.ReleaseTreeRoot(ctx, rootDetached.Path))
	if _, statErr := os.Stat(detachedFile); statErr != nil {
		t.Fatalf("expected detached declaration DB to still exist before retention pass: %v", statErr)
	}

	// Age both declaration files past retention before reopening.
	old := time.Now().Add(-48 * time.Hour)
	for _, file := range []string{detachedFile, activeFile} {
		testutil.FailErr(t, "age decl db", os.Chtimes(file, old, old))
	}

	// Open a fresh catalog (restart) and use rootActive so last-use stamping runs.
	cat2 := New()
	cat2.Trees.treeDir = treeDir
	t.Cleanup(func() { testutil.FailErr(t, "drain cat2", cat2.Drain(context.Background())) })

	res, err := cat2.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p1",
		Root:      rootActive,
		Scope:     FileScope{Audience: HumanAudience, IncludeHidden: true},
		Extractor: ext,
	})
	testutil.FailErr(t, "enumerate active after restart", err)
	if len(res.Rows) != 1 || res.Rows[0].Name != "Active" {
		t.Fatalf("active declarations = %+v, want [Active]", res.Rows)
	}
	if got := mustLastTreeUse(t, activeFile); !got.After(old.Add(time.Hour)) {
		t.Fatalf("active declaration DB mtime not stamped on use: got %s, old %s", got, old)
	}

	removed, err := cat2.Trees.reconcileTreeStores(ctx, nil, treeStorePolicy{retention: 24 * time.Hour, maxBytes: 1 << 30, vacuumPages: 2048})
	testutil.FailErr(t, "reconcile aged declaration stores", err)
	if removed != 1 {
		t.Fatalf("removed = %d, want 1", removed)
	}
	if _, statErr := os.Stat(detachedFile); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("detached declaration DB survived retention pass: %v", statErr)
	}
	if _, statErr := os.Stat(activeFile); statErr != nil {
		t.Fatalf("active declaration DB was removed: %v", statErr)
	}

	// Even after parking cat2, the freshly stamped active declaration DB stays
	// within retention.
	cat2.Trees.SuspendProjectStores(ctx, "p1")
	removed, err = cat2.Trees.reconcileTreeStores(ctx, []string{rootActive.Path}, treeStorePolicy{retention: 24 * time.Hour, maxBytes: 1 << 30, vacuumPages: 2048})
	testutil.FailErr(t, "reconcile recently-used parked declaration store", err)
	if removed != 0 {
		t.Fatalf("removed = %d, want 0 for recently-stamped declaration DB", removed)
	}
	if _, statErr := os.Stat(activeFile); statErr != nil {
		t.Fatalf("recently-stamped declaration DB was removed: %v", statErr)
	}

	removed, err = cat2.Trees.ReconcileTreeStores(ctx, nil)
	testutil.FailErr(t, "reconcile after last attachment leaves", err)
	if _, statErr := os.Stat(activeFile); removed != 1 || !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("detached store: removed=%d stat=%v", removed, statErr)
	}
}

func TestReconcileEvictsTreeAndDeclarationStoresUnderOneSizeBudget(t *testing.T) {
	ctx := t.Context()
	catalog := treeTestCatalog(t)
	declDir, err := catalog.Trees.declarationDirPath()
	testutil.FailErr(t, "declaration dir", err)
	testutil.FailErr(t, "mkdir declarations", os.MkdirAll(declDir, 0o700))

	treeFile := filepath.Join(catalog.Trees.treeDir, "recent-tree"+treeFileSuffix)
	declFile := filepath.Join(declDir, "older-decl.db")
	for _, file := range []string{treeFile, declFile} {
		db, openErr := openTreeDB(ctx, file)
		testutil.FailErr(t, "open store fixture", openErr)
		_, execErr := db.ExecContext(ctx, "CREATE TABLE fixture(body BLOB); INSERT INTO fixture VALUES(zeroblob(65536)); PRAGMA wal_checkpoint(TRUNCATE)")
		testutil.FailErr(t, "seed store fixture", execErr)
		testutil.FailErr(t, "close store fixture", db.Close())
	}
	older := time.Now().Add(-2 * time.Hour)
	newer := time.Now().Add(-10 * time.Minute)
	testutil.FailErr(t, "timestamp older decl", os.Chtimes(declFile, older, older))
	testutil.FailErr(t, "timestamp newer tree", os.Chtimes(treeFile, newer, newer))

	// Single combined size budget fits only the newer tree store.
	removed, err := catalog.Trees.reconcileTreeStores(ctx, nil, treeStorePolicy{
		retention:   24 * time.Hour,
		maxBytes:    mustTreeStoreBytes(t, treeFile),
		vacuumPages: 2048,
	})
	testutil.FailErr(t, "reconcile combined size budget", err)
	if removed != 1 {
		t.Fatalf("removed = %d, want 1", removed)
	}
	if _, statErr := os.Stat(declFile); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("older declaration DB should be evicted under shared size budget, stat err=%v", statErr)
	}
	if _, statErr := os.Stat(treeFile); statErr != nil {
		t.Fatalf("newer tree DB should remain under shared size budget, stat err=%v", statErr)
	}
}

func TestReleaseTreeRootReportsDeclarationDeleteFailure(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory write permission bits")
	}
	ctx := t.Context()
	catalog := treeTestCatalog(t)
	root := Root{ID: "r1", Path: t.TempDir()}
	testutil.FailErr(t, "write source file", os.WriteFile(filepath.Join(root.Path, "main.go"), []byte("DECL function Main\n"), 0o600))

	_, err := catalog.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p1",
		Root:      root,
		Scope:     FileScope{Audience: HumanAudience, IncludeHidden: true},
		Extractor: &countingDeclExtractor{},
	})
	testutil.FailErr(t, "warm declarations", err)

	declDir, err := catalog.Trees.declarationDirPath()
	testutil.FailErr(t, "declaration dir", err)
	testutil.FailErr(t, "chmod declarations dir read-only", os.Chmod(declDir, 0o500))
	t.Cleanup(func() { _ = os.Chmod(declDir, 0o700) })

	if releaseErr := catalog.Trees.ReleaseTreeRoot(ctx, root.Path); releaseErr == nil {
		t.Fatal("ReleaseTreeRoot returned nil error when declaration DB could not be unlinked")
	}
}

func TestConcurrentDeclarationEnumerateAndReleaseOrReconcileDoNotDeadlock(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	catalog := treeTestCatalog(t)
	root := Root{ID: "r1", Path: t.TempDir()}
	testutil.FailErr(t, "write source file", os.WriteFile(filepath.Join(root.Path, "main.go"), []byte("DECL function Main\n"), 0o600))
	ext := &countingDeclExtractor{}

	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 25 {
				if ctx.Err() != nil {
					return
				}
				_, err := catalog.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
					ProjectID: "p1",
					Root:      root,
					Scope:     FileScope{Audience: HumanAudience, IncludeHidden: true},
					Extractor: ext,
				})
				if err != nil && !errors.Is(err, pagedview.ErrExpired) && !errors.Is(err, context.DeadlineExceeded) {
					t.Errorf("EnumerateDeclarations unexpected error: %v", err)
					return
				}
			}
		}()
	}
	wg.Add(2)
	go func() {
		defer wg.Done()
		for range 20 {
			if ctx.Err() != nil {
				return
			}
			if err := catalog.Trees.ReleaseTreeRoot(ctx, root.Path); err != nil {
				t.Errorf("ReleaseTreeRoot error: %v", err)
				return
			}
		}
	}()
	go func() {
		defer wg.Done()
		for range 20 {
			if ctx.Err() != nil {
				return
			}
			if _, err := catalog.Trees.reconcileTreeStores(ctx, nil, treeStorePolicy{
				retention:   time.Nanosecond,
				maxBytes:    1,
				vacuumPages: 2048,
			}); err != nil {
				t.Errorf("reconcileTreeStores error: %v", err)
				return
			}
		}
	}()

	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("deadlock or timeout racing EnumerateDeclarations with ReleaseTreeRoot and reconcileTreeStores")
	}
}

func mustLastTreeUse(t *testing.T, file string) time.Time {
	t.Helper()
	lastUsed, _, err := statTreeStore(file)
	testutil.FailErr(t, "stat tree store "+file, err)
	return lastUsed
}

func mustTreeStoreBytes(t *testing.T, file string) int64 {
	t.Helper()
	_, size, err := statTreeStore(file)
	testutil.FailErr(t, "stat tree store "+file, err)
	return size
}

func TestReconcileKeepsStatFailureAndRemovesOldPeerForTreeAndDeclarationStores(t *testing.T) {
	ctx := t.Context()
	catalog := treeTestCatalog(t)
	declDir, err := catalog.Trees.declarationDirPath()
	testutil.FailErr(t, "declaration dir", err)
	testutil.FailErr(t, "mkdir declarations", os.MkdirAll(declDir, 0o700))

	oldTree := filepath.Join(catalog.Trees.treeDir, "old-tree"+treeFileSuffix)
	badTree := filepath.Join(catalog.Trees.treeDir, "bad-tree"+treeFileSuffix)
	oldDecl := filepath.Join(declDir, "old-decl.db")
	badDecl := filepath.Join(declDir, "bad-decl.db")

	old := time.Now().Add(-48 * time.Hour)
	for _, file := range []string{oldTree, oldDecl} {
		db, openErr := openTreeDB(ctx, file)
		testutil.FailErr(t, "open old store "+file, openErr)
		testutil.FailErr(t, "close old store "+file, db.Close())
		testutil.FailErr(t, "age old store "+file, os.Chtimes(file, old, old))
	}
	for _, bad := range []string{badTree, badDecl} {
		testutil.FailErr(t, "create symlink loop "+bad, os.Symlink(filepath.Base(bad), bad))
	}

	removed, err := catalog.Trees.reconcileTreeStores(ctx, nil, treeStorePolicy{
		retention:   24 * time.Hour,
		maxBytes:    1 << 30,
		vacuumPages: 2048,
	})
	if err == nil {
		t.Fatal("expected reconcileTreeStores to report stat errors for unreadable generations")
	}
	for _, bad := range []string{badTree, badDecl} {
		if !strings.Contains(err.Error(), filepath.Base(bad)) {
			t.Fatalf("expected error to mention %s, got: %v", filepath.Base(bad), err)
		}
		if _, lstatErr := os.Lstat(bad); lstatErr != nil {
			t.Fatalf("expected stat-failing generation %s to be kept, lstat err=%v", bad, lstatErr)
		}
	}
	if removed != 2 {
		t.Fatalf("removed = %d, want 2 (old tree and old declaration peer)", removed)
	}
	for _, oldFile := range []string{oldTree, oldDecl} {
		if _, statErr := os.Stat(oldFile); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("expected expired peer %s to be removed, stat err=%v", oldFile, statErr)
		}
	}
}

func TestCheckpointTreeStoreHandlesStatErrorsAndFailedCheckpointDoesNotExemptSizeEviction(t *testing.T) {
	ctx := t.Context()
	catalog := treeTestCatalog(t)

	missing := filepath.Join(catalog.Trees.treeDir, "missing"+treeFileSuffix)
	if err := checkpointTreeStore(ctx, missing, 2048); err != nil {
		t.Fatalf("checkpointTreeStore on missing file = %v, want nil", err)
	}
	if _, statErr := os.Stat(missing); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("checkpointTreeStore created missing file: %v", statErr)
	}

	bad := filepath.Join(catalog.Trees.treeDir, "bad-checkpoint"+treeFileSuffix)
	testutil.FailErr(t, "create symlink loop", os.Symlink(filepath.Base(bad), bad))
	if err := checkpointTreeStore(ctx, bad, 2048); err == nil {
		t.Fatal("expected checkpointTreeStore to fail when stat fails")
	}
	testutil.FailErr(t, "remove symlink loop", os.Remove(bad))

	corrupt := filepath.Join(catalog.Trees.treeDir, "corrupt"+treeFileSuffix)
	testutil.FailErr(t, "write corrupt store", os.WriteFile(corrupt, []byte("not a sqlite database"), 0o600))
	removed, err := catalog.Trees.reconcileTreeStores(ctx, nil, treeStorePolicy{
		retention:   24 * time.Hour,
		maxBytes:    1,
		vacuumPages: 2048,
	})
	if err == nil {
		t.Fatal("expected reconcileTreeStores to report checkpoint failure for corrupt store")
	}
	if removed != 1 {
		t.Fatalf("removed = %d, want 1 (failed checkpoint must not exempt size eviction)", removed)
	}
	if _, statErr := os.Stat(corrupt); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected corrupt store to be evicted under size budget, stat err=%v", statErr)
	}
}

func TestDetachSharedFolderRetiresDeclarationStoreForRetention(t *testing.T) {
	ctx := t.Context()
	catalog := treeTestCatalog(t)
	sharedDir := t.TempDir()
	testutil.FailErr(t, "write source", os.WriteFile(filepath.Join(sharedDir, "alpha.go"), []byte("DECL function Alpha\n"), 0o600))
	ext := &countingDeclExtractor{}

	// Project B keeps the shared folder attached throughout.
	rootB := Root{ID: "root-b", Path: sharedDir}
	resB, err := catalog.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "project-b", Root: rootB,
		Scope: FileScope{Audience: HumanAudience, IncludeHidden: true}, Extractor: ext,
	})
	testutil.FailErr(t, "enumerate project B", err)
	if len(resB.Rows) != 1 || resB.Rows[0].Name != "Alpha" {
		t.Fatalf("project B rows = %+v, want [Alpha]", resB.Rows)
	}
	storeB, err := catalog.Trees.declManager().StoreFor(ctx, declindex.Tree{Key: rootKey("project-b", rootB), ProjectID: "project-b", RootID: rootB.ID, RootPath: rootB.Path})
	testutil.FailErr(t, "store B", err)

	// Project A attaches and detaches the same folder three times while Project B
	// still holds it (so ReleaseTreeRoot does not run).
	var detachedFiles []string
	for i := range 3 {
		rootA := Root{ID: fmt.Sprintf("root-a-%d", i), Path: sharedDir}
		resA, enumErr := catalog.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
			ProjectID: "project-a", Root: rootA,
			Scope: FileScope{Audience: HumanAudience, IncludeHidden: true}, Extractor: ext,
		})
		testutil.FailErr(t, "enumerate project A", enumErr)
		if len(resA.Rows) != 1 {
			t.Fatalf("project A attach %d rows = %+v, want 1", i, resA.Rows)
		}
		storeA, storeErr := catalog.Trees.declManager().StoreFor(ctx, declindex.Tree{Key: rootKey("project-a", rootA), ProjectID: "project-a", RootID: rootA.ID, RootPath: rootA.Path})
		testutil.FailErr(t, "store A", storeErr)
		detachedFiles = append(detachedFiles, storeA.File())

		resume, fenceErr := catalog.Trees.FenceBindings(ctx, "project-a", []string{sharedDir})
		testutil.FailErr(t, "fence project A detach", fenceErr)
		resume()
	}

	// Only Project B's declaration store remains registered in OpenFiles.
	open := catalog.Trees.declManager().OpenFiles()
	if len(open) != 1 {
		t.Fatalf("OpenFiles after repeated detach = %d (%v), want 1 (only project B)", len(open), open)
	}
	if _, ok := open[storeB.File()]; !ok {
		t.Fatalf("OpenFiles missing project B store %s: %v", storeB.File(), open)
	}

	// Detached files stay on disk until ordinary retention expires them.
	old := time.Now().Add(-30 * 24 * time.Hour)
	for _, f := range detachedFiles {
		if _, statErr := os.Stat(f); statErr != nil {
			t.Fatalf("detached declaration file %s missing before retention: %v", f, statErr)
		}
		testutil.FailErr(t, "age detached file", os.Chtimes(f, old, old))
	}
	testutil.FailErr(t, "age project B file", os.Chtimes(storeB.File(), old, old))

	removed, err := catalog.Trees.ReconcileTreeStores(ctx, []string{sharedDir})
	testutil.FailErr(t, "reconcile aged stores", err)
	if removed != len(detachedFiles) {
		t.Fatalf("reconcile removed = %d, want %d detached leftovers", removed, len(detachedFiles))
	}
	for _, f := range detachedFiles {
		if _, statErr := os.Stat(f); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("detached leftover %s survived retention, stat err=%v", f, statErr)
		}
	}

	// Project B's declaration index still answers cleanly.
	afterB, err := catalog.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "project-b", Root: rootB,
		Scope: FileScope{Audience: HumanAudience, IncludeHidden: true}, Extractor: ext,
	})
	testutil.FailErr(t, "enumerate project B after cleanup", err)
	if len(afterB.Rows) != 1 || afterB.Rows[0].Name != "Alpha" {
		t.Fatalf("project B after cleanup = %+v, want [Alpha]", afterB.Rows)
	}
}

func TestWarmDeclarationsHeldDuringDetachDoesNotReRegister(t *testing.T) {
	ctx := t.Context()
	catalog := treeTestCatalog(t)
	dir := t.TempDir()
	testutil.FailErr(t, "write source", os.WriteFile(filepath.Join(dir, "beta.go"), []byte("DECL function Beta\n"), 0o600))
	ext := &countingDeclExtractor{}
	root := Root{ID: "root-warm", Path: dir}

	// Start an in-flight warm-up on the binding and hold it open until canceled.
	started, stopped := make(chan struct{}), make(chan struct{})
	t.Cleanup(func() { _ = catalog.Trees.Drain(context.Background()) })
	catalog.Trees.declManager().Warm(ctx, declindex.Tree{Key: rootKey("project-a", root), ProjectID: "project-a", RootID: root.ID, RootPath: root.Path}, ext, func(runCtx context.Context) {
		close(started)
		<-runCtx.Done()
		close(stopped)
	})
	testutil.AwaitClosed(t, "warm-up started", started)

	resume, err := catalog.Trees.FenceBindings(ctx, "project-a", []string{dir})
	testutil.FailErr(t, "fence binding", err)
	select {
	case <-stopped:
	default:
		resume()
		t.Fatal("in-flight declaration warm-up survived FenceBindings")
	}

	// While the fence is held, the retired store stays registered so a last
	// ReleaseTreeRoot can still delete its files, while a late warm-up or
	// enumerate for a fresh root ID must not register behind the fence.
	lateRoot := Root{ID: "root-warm-late", Path: dir}
	catalog.Trees.WarmDeclarations(ctx, "project-a", lateRoot, FileScope{Audience: HumanAudience, IncludeHidden: true}, ext)
	if _, enumErr := catalog.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "project-a", Root: lateRoot,
		Scope: FileScope{Audience: HumanAudience, IncludeHidden: true}, Extractor: ext,
	}); !errors.Is(enumErr, pagedview.ErrExpired) {
		t.Fatalf("EnumerateDeclarations while fenced = %v, want pagedview.ErrExpired", enumErr)
	}
	if open := catalog.Trees.declManager().OpenFiles(); len(open) != 1 {
		t.Fatalf("OpenFiles while fenced = %d (%v), want 1 (only the retired store, not lateRoot)", len(open), open)
	}

	resume()
	if open := catalog.Trees.declManager().OpenFiles(); len(open) != 0 {
		t.Fatalf("OpenFiles non-empty after fence release: %v", open)
	}
}

func TestFailedDetachLeavesDeclarationStoreUsable(t *testing.T) {
	ctx := t.Context()
	catalog := treeTestCatalog(t)
	dir := t.TempDir()
	testutil.FailErr(t, "write source", os.WriteFile(filepath.Join(dir, "gamma.go"), []byte("DECL function Gamma\n"), 0o600))
	ext := &countingDeclExtractor{}
	root := Root{ID: "root-fail-detach", Path: dir}

	treeReader := readyIndex(t, catalog, root)
	testutil.FailErr(t, "close initial tree reader", treeReader.Close())
	treeStore, err := catalog.Trees.indexStore(ctx, "project", root)
	testutil.FailErr(t, "tree store before failed detach", err)
	treeFile := treeStore.core().file

	first, err := catalog.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "project", Root: root,
		Scope: FileScope{Audience: HumanAudience, IncludeHidden: true}, Extractor: ext,
	})
	testutil.FailErr(t, "initial enumerate", err)
	if len(first.Rows) != 1 || first.Rows[0].Name != "Gamma" {
		t.Fatalf("initial rows = %+v, want [Gamma]", first.Rows)
	}
	store, err := catalog.Trees.declManager().StoreFor(ctx, declindex.Tree{Key: rootKey("project", root), ProjectID: "project", RootID: root.ID, RootPath: root.Path})
	testutil.FailErr(t, "store before failed detach", err)
	dbFile := store.File()

	// Simulate a detach that fences the binding, fails before committing, and
	// releases the fence without removing the root.
	resume, err := catalog.Trees.FenceBindings(ctx, "project", []string{dir})
	testutil.FailErr(t, "fence binding", err)
	resume()

	catalog.Trees.mu.Lock()
	remainingTrees := len(catalog.Trees.trees)
	catalog.Trees.mu.Unlock()
	if remainingTrees != 0 {
		t.Fatalf("retired tree stores not forgotten after failed detach: %d", remainingTrees)
	}
	if open := catalog.Trees.declManager().OpenFiles(); len(open) != 0 {
		t.Fatalf("retired declaration stores not forgotten after failed detach: %v", open)
	}
	if _, statErr := os.Stat(treeFile); statErr != nil {
		t.Fatalf("tree file deleted on failed detach: %v", statErr)
	}
	if _, statErr := os.Stat(dbFile); statErr != nil {
		t.Fatalf("declaration file deleted on failed detach: %v", statErr)
	}

	reopenedTree := readyIndex(t, catalog, root)
	testutil.FailErr(t, "close reopened tree reader", reopenedTree.Close())
	after, err := catalog.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "project", Root: root,
		Scope: FileScope{Audience: HumanAudience, IncludeHidden: true}, Extractor: ext,
	})
	testutil.FailErr(t, "enumerate after failed detach", err)
	if len(after.Rows) != 1 || after.Rows[0].Name != "Gamma" {
		t.Fatalf("rows after failed detach = %+v, want [Gamma]", after.Rows)
	}
}

func TestFenceLastReleaseResumeRemovesBothTreeAndDeclarationFiles(t *testing.T) {
	ctx := t.Context()
	catalog := treeTestCatalog(t)
	dir := t.TempDir()
	testutil.FailErr(t, "write source", os.WriteFile(filepath.Join(dir, "last.go"), []byte("DECL function Last\n"), 0o600))
	ext := &countingDeclExtractor{}
	root := Root{ID: "root-last", Path: dir}

	reader := readyIndex(t, catalog, root)
	testutil.FailErr(t, "close tree reader", reader.Close())
	idxStore, err := catalog.Trees.indexStore(ctx, "project", root)
	testutil.FailErr(t, "tree store", err)
	treeFile := idxStore.core().file
	structFile := idxStore.structureFile

	res, err := catalog.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "project", Root: root,
		Scope: FileScope{Audience: HumanAudience, IncludeHidden: true}, Extractor: ext,
	})
	testutil.FailErr(t, "enumerate declarations", err)
	if len(res.Rows) != 1 || res.Rows[0].Name != "Last" {
		t.Fatalf("rows = %+v, want [Last]", res.Rows)
	}
	declStore, err := catalog.Trees.declManager().StoreFor(ctx, declindex.Tree{Key: rootKey("project", root), ProjectID: "project", RootID: root.ID, RootPath: root.Path})
	testutil.FailErr(t, "decl store", err)
	declFile := declStore.File()

	// Real detach/delete sequence with an intervening park/suspend:
	// FenceBindings -> SuspendProjectStores -> ReleaseTreeRoot -> resume.
	resume, err := catalog.Trees.FenceBindings(ctx, "project", []string{dir})
	testutil.FailErr(t, "fence binding", err)
	catalog.Trees.SuspendProjectStores(ctx, "project")
	testutil.FailErr(t, "release last root", catalog.Trees.ReleaseTreeRoot(ctx, dir))
	resume()

	for _, file := range []string{treeFile, structFile, declFile} {
		if file == "" {
			continue
		}
		if _, statErr := os.Stat(file); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("expected %s to be deleted after FenceBindings -> ReleaseTreeRoot -> resume, stat err=%v", file, statErr)
		}
	}
	catalog.Trees.mu.Lock()
	treeCount := len(catalog.Trees.trees)
	catalog.Trees.mu.Unlock()
	if treeCount != 0 {
		t.Fatalf("trees remaining after last release = %d, want 0", treeCount)
	}
	if open := catalog.Trees.declManager().OpenFiles(); len(open) != 0 {
		t.Fatalf("declaration OpenFiles remaining after last release = %v, want empty", open)
	}
}

type blockingDeclExtractor struct {
	countingDeclExtractor
	entered chan struct{}
	proceed chan struct{}
	once    sync.Once
}

func (e *blockingDeclExtractor) ExtractDeclarations(ctx context.Context, relPath string, content []byte) declindex.DeclarationExtraction {
	e.once.Do(func() {
		close(e.entered)
		<-e.proceed
	})
	return e.countingDeclExtractor.ExtractDeclarations(ctx, relPath, content)
}

func TestReconcileSkipsRetiringTreeFilesWhileWriterHeld(t *testing.T) {
	old := time.Now().Add(-30 * 24 * time.Hour)
	for _, mode := range []string{"detach", "suspend"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			catalog := treeTestCatalog(t)
			dir := t.TempDir()
			testutil.FailErr(t, "write source", os.WriteFile(filepath.Join(dir, "held.go"), []byte("package p\n"), 0o600))
			root := Root{ID: "root-held-tree", Path: dir}

			reader := readyIndex(t, catalog, root)
			testutil.FailErr(t, "close tree reader", reader.Close())
			idxStore, err := catalog.Trees.indexStore(ctx, "project", root)
			testutil.FailErr(t, "index store", err)
			treeFile := idxStore.core().file
			ageSQLiteFiles := func(base string) {
				for _, f := range enginepaths.SQLiteFiles(base) {
					if err := os.Chtimes(f, old, old); err != nil && !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("age %s: %v", f, err)
					}
				}
			}
			ageSQLiteFiles(treeFile)

			// Hold the tree store's write lock so retirement pauses before done.
			releaseWriter, err := idxStore.writer.Lock(ctx)
			testutil.FailErr(t, "lock tree writer", err)
			released := false
			defer func() {
				if !released {
					releaseWriter()
				}
			}()

			done := make(chan func(), 1)
			go func() {
				if mode == "detach" {
					resume, fenceErr := catalog.Trees.FenceBindings(ctx, "project", []string{dir})
					if fenceErr != nil {
						t.Errorf("FenceBindings: %v", fenceErr)
					}
					done <- resume
					return
				}
				catalog.Trees.SuspendProjectStores(ctx, "project")
				done <- nil
			}()

			// Wait until beginRootRetirement has marked the store retired.
			for {
				idxStore.core().mu.Lock()
				retired := idxStore.core().retired
				idxStore.core().mu.Unlock()
				if retired {
					break
				}
				if ctx.Err() != nil {
					t.Fatal("timed out waiting for tree store retirement")
				}
				runtime.Gosched()
			}

			removed, err := catalog.Trees.ReconcileTreeStores(ctx, nil)
			testutil.FailErr(t, "reconcile while tree writer held", err)
			if removed != 0 {
				t.Fatalf("ReconcileTreeStores removed %d files while tree writer was held, want 0", removed)
			}
			if _, statErr := os.Stat(treeFile); statErr != nil {
				t.Fatalf("tree file %s disappeared while writer was held: %v", treeFile, statErr)
			}

			released = true
			releaseWriter()
			if resume := <-done; resume != nil {
				resume()
			}
			ageSQLiteFiles(treeFile)

			removedAfter, err := catalog.Trees.ReconcileTreeStores(ctx, nil)
			testutil.FailErr(t, "reconcile after tree retirement finished", err)
			if removedAfter == 0 {
				t.Fatalf("aged tree file %s was not cleaned after retirement finished", treeFile)
			}
		})
	}
}

func TestReconcileSkipsRetiringDeclarationFilesWhileWriterHeld(t *testing.T) {
	old := time.Now().Add(-30 * 24 * time.Hour)
	for _, mode := range []string{"detach", "suspend"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			catalog := treeTestCatalog(t)
			dir := t.TempDir()
			testutil.FailErr(t, "write source", os.WriteFile(filepath.Join(dir, "held.go"), []byte("DECL function Held\n"), 0o600))
			root := Root{ID: "root-held-decl", Path: dir}

			// Seed the declaration DB first, then hold a second EnumerateDeclarations
			// inside the extractor so the store's DB lease is actively held.
			seedExt := &countingDeclExtractor{}
			_, err := catalog.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
				ProjectID: "project", Root: root,
				Scope: FileScope{Audience: HumanAudience, IncludeHidden: true}, Extractor: seedExt,
			})
			testutil.FailErr(t, "seed declarations", err)
			declStore, err := catalog.Trees.declManager().StoreFor(ctx, declindex.Tree{Key: rootKey("project", root), ProjectID: "project", RootID: root.ID, RootPath: root.Path})
			testutil.FailErr(t, "decl store", err)
			declFile := declStore.File()
			testutil.FailErr(t, "modify source for re-scan", os.WriteFile(filepath.Join(dir, "held.go"), []byte("DECL function HeldV2\n"), 0o600))
			catalog.InvalidateRoot(dir, "held.go")
			testutil.FailErr(t, "age decl file", os.Chtimes(declFile, old, old))

			ext := &blockingDeclExtractor{
				entered: make(chan struct{}),
				proceed: make(chan struct{}),
			}
			enumDone := make(chan struct{})
			go func() {
				defer close(enumDone)
				_, _ = catalog.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
					ProjectID: "project", Root: root,
					Scope: FileScope{Audience: HumanAudience, IncludeHidden: true}, Extractor: ext,
				})
			}()
			testutil.AwaitClosed(t, "decl scan entered extractor", ext.entered)

			retireDone := make(chan func(), 1)
			go func() {
				if mode == "detach" {
					resume, fenceErr := catalog.Trees.FenceBindings(ctx, "project", []string{dir})
					if fenceErr != nil {
						t.Errorf("FenceBindings: %v", fenceErr)
					}
					retireDone <- resume
					return
				}
				catalog.Trees.SuspendProjectStores(ctx, "project")
				retireDone <- nil
			}()

			// Wait until RetireBinding has marked the declaration store retired.
			for !declStore.IsRetired() {
				if ctx.Err() != nil {
					t.Fatal("timed out waiting for declaration store retirement")
				}
				runtime.Gosched()
			}

			removed, err := catalog.Trees.ReconcileTreeStores(ctx, nil)
			testutil.FailErr(t, "reconcile while decl lease held", err)
			if removed != 0 {
				t.Fatalf("ReconcileTreeStores removed %d files while declaration store was draining, want 0", removed)
			}
			if _, statErr := os.Stat(declFile); statErr != nil {
				t.Fatalf("declaration file %s disappeared while draining: %v", declFile, statErr)
			}

			close(ext.proceed)
			<-enumDone
			if resume := <-retireDone; resume != nil {
				resume()
			}
			// Re-age after DB close (WAL checkpoint on close may bump mtime).
			testutil.FailErr(t, "re-age decl file", os.Chtimes(declFile, old, old))
			removedAfter, err := catalog.Trees.ReconcileTreeStores(ctx, nil)
			testutil.FailErr(t, "reconcile after decl retirement finished", err)
			if removedAfter != 1 {
				t.Fatalf("aged declaration file %s was not cleaned after retirement finished: removed=%d", declFile, removedAfter)
			}
		})
	}
}

func TestRetiredTreeAndSummaryWaitOnSuspension(t *testing.T) {
	ctx := t.Context()
	catalog := treeTestCatalog(t)
	dir := t.TempDir()
	testutil.FailErr(t, "write source", os.WriteFile(filepath.Join(dir, "main.go"), []byte("package p\n"), 0o600))
	root := Root{ID: "root-retiring", Path: dir}

	rIdx := readyIndex(t, catalog, root)
	testutil.FailErr(t, "close index reader", rIdx.Close())
	rSum := readySummary(t, catalog, root, TreeScope{Key: "all"})
	testutil.FailErr(t, "close summary reader", rSum.Close())

	idxStore, err := catalog.Trees.indexStore(ctx, "project", root)
	testutil.FailErr(t, "index store", err)
	sumStore, err := catalog.Trees.summaryStore(ctx, "project", root, TreeScope{Key: "all"})
	testutil.FailErr(t, "summary store", err)
	releaseWriter, err := idxStore.writer.Lock(ctx)
	testutil.FailErr(t, "lock tree writer", err)
	released := false
	defer func() {
		if !released {
			releaseWriter()
		}
	}()

	suspendDone := make(chan struct{})
	go func() {
		defer close(suspendDone)
		catalog.Trees.SuspendProjectStores(ctx, "project")
	}()

	for {
		idxStore.core().mu.Lock()
		retired := idxStore.core().retired
		idxStore.core().mu.Unlock()
		if retired {
			break
		}
		if ctx.Err() != nil {
			t.Fatal("timed out waiting for retirement")
		}
		runtime.Gosched()
	}

	// A canceled caller stops waiting immediately and returns context.Canceled.
	canceledIdxCtx, cancelIdx := context.WithCancel(ctx)
	cancelIdx()
	if _, _, err := catalog.Trees.OpenIndex(canceledIdxCtx, "project", root, 0); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled OpenIndex while retiring = %v, want context.Canceled", err)
	}
	canceledSumCtx, cancelSum := context.WithCancel(ctx)
	cancelSum()
	if _, err := catalog.Trees.summaryStore(canceledSumCtx, "project", root, TreeScope{Key: "all"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled summaryStore while retiring = %v, want context.Canceled", err)
	}

	// Uncanceled callers wait until the retired stores are forgotten, then succeed.
	type idxResult struct {
		reader *IndexReader
		err    error
	}
	type sumResult struct {
		store *summaryStore
		err   error
	}
	idxCh := make(chan idxResult, 1)
	sumCh := make(chan sumResult, 1)
	go func() {
		r, _, openErr := catalog.Trees.OpenIndex(ctx, "project", root, 5*time.Second)
		idxCh <- idxResult{reader: r, err: openErr}
	}()
	go func() {
		s, sumErr := catalog.Trees.summaryStore(ctx, "project", root, TreeScope{Key: "all"})
		sumCh <- sumResult{store: s, err: sumErr}
	}()

	released = true
	releaseWriter()
	<-suspendDone

	gotIdx := <-idxCh
	testutil.FailErr(t, "OpenIndex after suspension drain", gotIdx.err)
	if gotIdx.reader != nil {
		testutil.FailErr(t, "close reopened index reader", gotIdx.reader.Close())
	}
	gotSum := <-sumCh
	testutil.FailErr(t, "summaryStore after suspension drain", gotSum.err)
	if gotSum.store == sumStore {
		t.Fatal("expected summaryStore after suspension drain to open a new store")
	}
}

func TestRetiredDeclarationWaitsOnSuspension(t *testing.T) {
	ctx := t.Context()
	catalog := treeTestCatalog(t)
	dir := t.TempDir()
	testutil.FailErr(t, "write source", os.WriteFile(filepath.Join(dir, "held.go"), []byte("DECL function Held\n"), 0o600))
	root := Root{ID: "root-retiring-decl", Path: dir}

	seedExt := &countingDeclExtractor{}
	_, err := catalog.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "project", Root: root,
		Scope: FileScope{Audience: HumanAudience, IncludeHidden: true}, Extractor: seedExt,
	})
	testutil.FailErr(t, "seed declarations", err)
	declStore, err := catalog.Trees.declManager().StoreFor(ctx, declindex.Tree{Key: rootKey("project", root), ProjectID: "project", RootID: root.ID, RootPath: root.Path})
	testutil.FailErr(t, "decl store", err)

	testutil.FailErr(t, "modify source", os.WriteFile(filepath.Join(dir, "held.go"), []byte("DECL function HeldV2\n"), 0o600))
	catalog.InvalidateRoot(dir, "held.go")

	ext := &blockingDeclExtractor{
		entered: make(chan struct{}),
		proceed: make(chan struct{}),
	}
	enumDone := make(chan struct{})
	go func() {
		defer close(enumDone)
		_, _ = catalog.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
			ProjectID: "project", Root: root,
			Scope: FileScope{Audience: HumanAudience, IncludeHidden: true}, Extractor: ext,
		})
	}()
	testutil.AwaitClosed(t, "decl scan entered extractor", ext.entered)

	suspendDone := make(chan struct{})
	go func() {
		defer close(suspendDone)
		catalog.Trees.SuspendProjectStores(ctx, "project")
	}()

	for !declStore.IsRetired() {
		if ctx.Err() != nil {
			t.Fatal("timed out waiting for declaration store retirement")
		}
		runtime.Gosched()
	}

	// A canceled caller stops waiting immediately.
	canceledDeclCtx, cancelDecl := context.WithCancel(ctx)
	cancelDecl()
	if _, err := catalog.Trees.EnumerateDeclarations(canceledDeclCtx, DeclarationQuery{
		ProjectID: "project", Root: root,
		Scope: FileScope{Audience: HumanAudience, IncludeHidden: true}, Extractor: seedExt,
	}); !errors.Is(err, context.Canceled) {
		close(ext.proceed)
		<-enumDone
		<-suspendDone
		t.Fatalf("canceled EnumerateDeclarations while retiring = %v, want context.Canceled", err)
	}

	// An uncanceled caller waits for retirement to finish, then succeeds on a new store.
	type declResult struct {
		res declindex.DeclarationResult
		err error
	}
	declCh := make(chan declResult, 1)
	go func() {
		res, declErr := catalog.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
			ProjectID: "project", Root: root,
			Scope: FileScope{Audience: HumanAudience, IncludeHidden: true}, Extractor: seedExt,
		})
		declCh <- declResult{res: res, err: declErr}
	}()

	close(ext.proceed)
	<-enumDone
	<-suspendDone

	gotDecl := <-declCh
	testutil.FailErr(t, "EnumerateDeclarations after suspension drain", gotDecl.err)
	if len(gotDecl.res.Rows) != 1 || gotDecl.res.Rows[0].Name != "HeldV2" {
		t.Fatalf("unexpected declaration result after suspension drain: %+v", gotDecl.res.Rows)
	}
}

func TestRetiredStoreRefusesOnFenceAndBlocksEviction(t *testing.T) {
	ctx := t.Context()

	t.Run("fenced_retirement_refuses_tree_summary_and_declaration_admission", func(t *testing.T) {
		catalog := treeTestCatalog(t)
		dir := t.TempDir()
		testutil.FailErr(t, "write source", os.WriteFile(filepath.Join(dir, "main.go"), []byte("DECL function Fenced\n"), 0o600))
		root := Root{ID: "root-fenced", Path: dir}

		rIdx := readyIndex(t, catalog, root)
		testutil.FailErr(t, "close index reader", rIdx.Close())
		rSum := readySummary(t, catalog, root, TreeScope{Key: "all"})
		testutil.FailErr(t, "close summary reader", rSum.Close())
		seedExt := &countingDeclExtractor{}
		_, err := catalog.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
			ProjectID: "project", Root: root,
			Scope: FileScope{Audience: HumanAudience, IncludeHidden: true}, Extractor: seedExt,
		})
		testutil.FailErr(t, "seed declarations", err)

		resume, err := catalog.Trees.FenceBindings(ctx, "project", []string{dir})
		testutil.FailErr(t, "fence bindings", err)
		defer resume()

		if _, _, err := catalog.Trees.OpenIndex(ctx, "project", root, 0); !errors.Is(err, pagedview.ErrExpired) {
			t.Fatalf("OpenIndex while fenced = %v, want pagedview.ErrExpired", err)
		}
		if _, err := catalog.Trees.summaryStore(ctx, "project", root, TreeScope{Key: "all"}); !errors.Is(err, pagedview.ErrExpired) {
			t.Fatalf("summaryStore while fenced = %v, want pagedview.ErrExpired", err)
		}
		if _, err := catalog.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
			ProjectID: "project", Root: root,
			Scope: FileScope{Audience: HumanAudience, IncludeHidden: true}, Extractor: seedExt,
		}); !errors.Is(err, pagedview.ErrExpired) {
			t.Fatalf("EnumerateDeclarations while fenced = %v, want pagedview.ErrExpired", err)
		}
	})

	t.Run("lru_eviction_does_not_drop_fenced_retired_store", func(t *testing.T) {
		catalog := treeTestCatalog(t)
		catalog.Trees.limit = 1
		dir1, dir2 := t.TempDir(), t.TempDir()
		testutil.FailErr(t, "write dir1", os.WriteFile(filepath.Join(dir1, "a.go"), []byte("package a\n"), 0o600))
		testutil.FailErr(t, "write dir2", os.WriteFile(filepath.Join(dir2, "b.go"), []byte("package b\n"), 0o600))
		root1 := Root{ID: "r1", Path: dir1}
		root2 := Root{ID: "r2", Path: dir2}

		r1 := readyIndex(t, catalog, root1)
		testutil.FailErr(t, "close r1", r1.Close())
		store1, err := catalog.Trees.indexStore(ctx, "project", root1)
		testutil.FailErr(t, "store1", err)
		file1 := store1.core().file

		// Fence root1 so its retired store stays registered for ReleaseTreeRoot.
		resume, err := catalog.Trees.FenceBindings(ctx, "project", []string{dir1})
		testutil.FailErr(t, "fence root1", err)

		// Opening an unrelated root triggers LRU eviction (limit=1); it must
		// not drop the fenced retired store before ReleaseTreeRoot runs.
		r2 := readyIndex(t, catalog, root2)
		testutil.FailErr(t, "close r2", r2.Close())

		testutil.FailErr(t, "release root1", catalog.Trees.ReleaseTreeRoot(ctx, dir1))
		resume()

		if _, statErr := os.Stat(file1); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("expected fenced retired file %s to be deleted by ReleaseTreeRoot, stat err=%v", file1, statErr)
		}
	})
}

func TestConcurrentRetirementsJoinWritersWithoutDeadlock(t *testing.T) {
	setupTwoRoots := func(t *testing.T) (*Catalog, *indexStore, *indexStore) {
		t.Helper()
		ctx := t.Context()
		catalog := treeTestCatalog(t)
		dirA, dirB := t.TempDir(), t.TempDir()
		testutil.FailErr(t, "write a.go", os.WriteFile(filepath.Join(dirA, "a.go"), []byte("package a\n"), 0o600))
		testutil.FailErr(t, "write b.go", os.WriteFile(filepath.Join(dirB, "b.go"), []byte("package b\n"), 0o600))
		rootA, rootB := Root{ID: "rA", Path: dirA}, Root{ID: "rB", Path: dirB}
		rA := readyIndex(t, catalog, rootA)
		testutil.FailErr(t, "close rA", rA.Close())
		rB := readyIndex(t, catalog, rootB)
		testutil.FailErr(t, "close rB", rB.Close())
		sA, err := catalog.Trees.indexStore(ctx, "project", rootA)
		testutil.FailErr(t, "index store A", err)
		sB, err := catalog.Trees.indexStore(ctx, "project", rootB)
		testutil.FailErr(t, "index store B", err)
		return catalog, sA, sB
	}

	waitRetired := func(t *testing.T, s *indexStore) {
		t.Helper()
		for {
			s.core().mu.Lock()
			retired := s.core().retired
			s.core().mu.Unlock()
			if retired {
				return
			}
			if t.Context().Err() != nil {
				t.Fatal("timed out waiting for store retirement")
			}
			runtime.Gosched()
		}
	}

	t.Run("suspend_vs_clear", func(t *testing.T) {
		ctx := t.Context()
		catalog, sA, sB := setupTwoRoots(t)
		relA, err := sA.writer.Lock(ctx)
		testutil.FailErr(t, "lock writer A", err)
		relB, err := sB.writer.Lock(ctx)
		testutil.FailErr(t, "lock writer B", err)

		suspendDone := make(chan struct{})
		clearDone := make(chan error, 1)
		go func() {
			defer close(suspendDone)
			catalog.Trees.SuspendProjectStores(ctx, "project")
		}()
		go func() {
			clearDone <- catalog.Trees.ClearTreeStores(ctx, nil)
		}()

		waitRetired(t, sA)
		waitRetired(t, sB)
		relA()
		relB()

		<-suspendDone
		testutil.FailErr(t, "ClearTreeStores alongside SuspendProjectStores", <-clearDone)
	})

	t.Run("suspend_vs_suspend", func(t *testing.T) {
		ctx := t.Context()
		catalog, sA, sB := setupTwoRoots(t)
		relA, err := sA.writer.Lock(ctx)
		testutil.FailErr(t, "lock writer A", err)
		relB, err := sB.writer.Lock(ctx)
		testutil.FailErr(t, "lock writer B", err)

		done1, done2 := make(chan struct{}), make(chan struct{})
		go func() { defer close(done1); catalog.Trees.SuspendProjectStores(ctx, "project") }()
		go func() { defer close(done2); catalog.Trees.SuspendProjectStores(ctx, "project") }()

		waitRetired(t, sA)
		waitRetired(t, sB)
		relA()
		relB()

		<-done1
		<-done2
	})

	t.Run("release_removes_files_only_after_held_write_ends", func(t *testing.T) {
		ctx := t.Context()
		catalog := treeTestCatalog(t)
		dir := t.TempDir()
		testutil.FailErr(t, "write a.go", os.WriteFile(filepath.Join(dir, "a.go"), []byte("package a\n"), 0o600))
		root := Root{ID: "r-release", Path: dir}
		r := readyIndex(t, catalog, root)
		testutil.FailErr(t, "close r", r.Close())
		s, err := catalog.Trees.indexStore(ctx, "project", root)
		testutil.FailErr(t, "index store", err)
		treeFile, structFile := s.core().file, s.structureFile
		if _, statErr := os.Stat(treeFile); statErr != nil {
			t.Fatalf("expected tree file %s to exist before ReleaseTreeRoot: %v", treeFile, statErr)
		}
		_, structErr := os.Stat(structFile)
		hasStructFile := structErr == nil

		rel, err := s.writer.Lock(ctx)
		testutil.FailErr(t, "lock writer", err)
		releaseDone := make(chan error, 1)
		go func() { releaseDone <- catalog.Trees.ReleaseTreeRoot(ctx, dir) }()

		waitRetired(t, s)
		if _, statErr := os.Stat(treeFile); statErr != nil {
			rel()
			t.Fatalf("tree file removed while write was held: %v", statErr)
		}
		if hasStructFile {
			if _, statErr := os.Stat(structFile); statErr != nil {
				rel()
				t.Fatalf("structure file removed while write was held: %v", statErr)
			}
		}
		rel()
		testutil.FailErr(t, "ReleaseTreeRoot after write ended", <-releaseDone)
		for _, file := range []string{treeFile, structFile} {
			if _, statErr := os.Stat(file); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("expected %s deleted after held write ended, stat err=%v", file, statErr)
			}
		}
	})
}

func TestSuspendSkipsFencedFolderAndSuspendsUnfencedFolder(t *testing.T) {
	ctx := t.Context()
	catalog := treeTestCatalog(t)
	dirFenced, dirUnfenced := t.TempDir(), t.TempDir()
	testutil.FailErr(t, "write fenced", os.WriteFile(filepath.Join(dirFenced, "f.go"), []byte("DECL function Fenced\n"), 0o600))
	testutil.FailErr(t, "write unfenced", os.WriteFile(filepath.Join(dirUnfenced, "u.go"), []byte("DECL function Unfenced\n"), 0o600))
	rootFenced := Root{ID: "r-fenced", Path: dirFenced}
	rootUnfenced := Root{ID: "r-unfenced", Path: dirUnfenced}
	ext := &countingDeclExtractor{}

	for _, root := range []Root{rootFenced, rootUnfenced} {
		r := readyIndex(t, catalog, root)
		testutil.FailErr(t, "close tree reader", r.Close())
		_, err := catalog.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
			ProjectID: "project", Root: root,
			Scope: FileScope{Audience: HumanAudience, IncludeHidden: true}, Extractor: ext,
		})
		testutil.FailErr(t, "seed declarations", err)
	}
	fencedTree, err := catalog.Trees.indexStore(ctx, "project", rootFenced)
	testutil.FailErr(t, "fenced tree store", err)
	fencedDecl, err := catalog.Trees.declManager().StoreFor(ctx, declindex.Tree{Key: rootKey("project", rootFenced), ProjectID: "project", RootID: rootFenced.ID, RootPath: rootFenced.Path})
	testutil.FailErr(t, "fenced decl store", err)

	resume, err := catalog.Trees.FenceBindings(ctx, "project", []string{dirFenced})
	testutil.FailErr(t, "fence folder", err)

	// Suspending the project must forget the unfenced folder's stores while
	// leaving the fenced folder's retired stores registered for the fence.
	catalog.Trees.SuspendProjectStores(ctx, "project")

	catalog.Trees.mu.Lock()
	remainingTrees := len(catalog.Trees.trees)
	_, fencedTreeKept := catalog.Trees.trees[indexStoreKey("project", rootFenced)]
	catalog.Trees.mu.Unlock()
	if remainingTrees != 1 || !fencedTreeKept {
		resume()
		t.Fatalf("trees after suspend = %d (fenced kept=%v), want 1 with only fenced store", remainingTrees, fencedTreeKept)
	}
	openDecls := catalog.Trees.declManager().OpenFiles()
	if len(openDecls) != 1 {
		resume()
		t.Fatalf("declaration OpenFiles after suspend = %v, want only fenced store", openDecls)
	}
	if _, ok := openDecls[fencedDecl.File()]; !ok {
		resume()
		t.Fatalf("fenced declaration store %s was forgotten by suspend; open=%v", fencedDecl.File(), openDecls)
	}

	testutil.FailErr(t, "release fenced root", catalog.Trees.ReleaseTreeRoot(ctx, dirFenced))
	resume()
	for _, file := range []string{fencedTree.core().file, fencedTree.structureFile, fencedDecl.File()} {
		if _, statErr := os.Stat(file); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("expected %s deleted after ReleaseTreeRoot, stat err=%v", file, statErr)
		}
	}
}

func TestRetentionReclaimsClosedDeclarationsWithoutLosingLiveRoots(t *testing.T) {
	ctx := t.Context()
	catalog := treeTestCatalog(t)
	var roots []string
	var first DeclarationQuery
	var oldest string
	for i := range defaultRootRecordLimit + 1 {
		root := Root{ID: fmt.Sprint(i), Path: t.TempDir()}
		roots = append(roots, root.Path)
		writeDeclFile(t, root.Path, "a.go", "DECL function Saved\n")
		q := DeclarationQuery{Root: root, ProjectID: "p", Extractor: &stubDeclExtractor{version: "retention"}}
		_, err := catalog.Trees.EnumerateDeclarations(ctx, q)
		testutil.FailErr(t, "read source", err)
		if i == 0 {
			store, err := catalog.Trees.declManager().StoreFor(ctx, declarationTree("p", root))
			testutil.FailErr(t, "find oldest store", err)
			first, oldest = q, store.File()
		}
	}
	aged := time.Now().Add(-48 * time.Hour)
	testutil.FailErr(t, "age closed database", os.Chtimes(oldest, aged, aged))
	n, err := catalog.Trees.reconcileTreeStores(ctx, roots, treeStorePolicy{retention: 24 * time.Hour, maxBytes: 1 << 30})
	testutil.FailErr(t, "reclaim", err)
	if _, statErr := os.Stat(oldest); n != 1 || !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("reclaimed %d stores, oldest stat %v", n, statErr)
	}
	writeDeclFile(t, first.Root.Path, "a.go", "DECL function Current\n")
	res, err := catalog.Trees.EnumerateDeclarations(ctx, first)
	testutil.FailErr(t, "reopen", err)
	if len(res.Rows) != 1 || res.Rows[0].Name != "Current" || res.FilesScanned != 1 {
		t.Fatalf("reopened declarations = %+v", res)
	}
}
