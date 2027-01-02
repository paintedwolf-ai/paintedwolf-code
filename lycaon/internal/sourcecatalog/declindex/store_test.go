package declindex

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/pagedview"
	"github.com/lycaon/lycaon/internal/testutil"
)

type testVersionedExtractor struct {
	version string
	suffix  string
}

func (e *testVersionedExtractor) ParserVersion() string { return e.version }

func (e *testVersionedExtractor) Provides(context.Context, string, []byte) bool { return true }

func (e *testVersionedExtractor) ExtractDeclarations(_ context.Context, _ string, content []byte) DeclarationExtraction {
	var decls []ExtractedDeclaration
	for idx, line := range strings.Split(string(content), "\n") {
		if after, ok := strings.CutPrefix(strings.TrimSpace(line), "DECL "); ok {
			parts := strings.Fields(after)
			if len(parts) >= 2 {
				decls = append(decls, ExtractedDeclaration{
					Kind: parts[0],
					Name: parts[1] + e.suffix,
					Line: idx + 1,
				})
			}
		}
	}
	return DeclarationExtraction{Supported: true, Declarations: decls}
}

func newTestManager(t *testing.T) *Manager {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "declarations-v1")
	mgr := NewManager(Host{
		DirPath: func() (string, error) { return dir, nil },
	})
	t.Cleanup(func() { testutil.FailErr(t, "drain manager", mgr.Drain(context.Background())) })
	return mgr
}

func TestStoreLifecycleParserSwitchAndDetachDrain(t *testing.T) {
	ctx := context.Background()
	mgr := newTestManager(t)
	rootDir := t.TempDir()
	testutil.FailErr(t, "write a.go", os.WriteFile(filepath.Join(rootDir, "a.go"), []byte("DECL function Alpha\n"), 0o644))

	extV1 := &testVersionedExtractor{version: "v1", suffix: "_V1"}
	res1, err := mgr.Enumerate(ctx, "p1|r1", Query{
		ProjectID: "p1", RootID: "r1", RootPath: rootDir, Extractor: extV1,
	})
	testutil.FailErr(t, "enumerate v1", err)
	if res1.ParserVersion != "v1" || len(res1.Rows) != 1 || res1.Rows[0].Name != "Alpha_V1" {
		t.Fatalf("unexpected v1 result: %+v", res1)
	}

	store, err := mgr.StoreFor(t.Context(), Tree{Key: "p1|r1", ProjectID: "p1", RootID: "r1", RootPath: rootDir})
	testutil.FailErr(t, "StoreFor", err)

	// 1. Overlapping v1 lease + v2 parser switch: v2 MUST wait until the active
	// v1 lease releases and MUST NOT reset the DB while v1 is still reading.
	dbV1, metaV1, releaseV1, err := store.acquireDB(ctx, "v1")
	testutil.FailErr(t, "acquire v1 lease", err)
	if metaV1.parserVersion != "v1" {
		releaseV1()
		t.Fatalf("metaV1.parserVersion = %q, want v1", metaV1.parserVersion)
	}

	extV2 := &testVersionedExtractor{version: "v2", suffix: "_V2"}
	v2Done := make(chan DeclarationResult, 1)
	v2ErrCh := make(chan error, 1)
	go func() {
		r, e := mgr.Enumerate(ctx, "p1|r1", Query{
			ProjectID: "p1", RootID: "r1", RootPath: rootDir, Extractor: extV2,
		})
		v2ErrCh <- e
		v2Done <- r
	}()

	testutil.WaitFor(t, "v2 caller waiting on active v1 lease", func() bool {
		store.dbMu.Lock()
		waiting := store.dbIdle != nil
		store.dbMu.Unlock()
		return waiting
	})

	var nameWhileHeld string
	testutil.FailErr(t, "query v1 row under lease", dbV1.QueryRowContext(ctx, "SELECT name FROM decl_rows").Scan(&nameWhileHeld))
	if nameWhileHeld != "Alpha_V1" {
		releaseV1()
		t.Fatalf("v1 row altered while lease held: got %q, want Alpha_V1", nameWhileHeld)
	}
	releaseV1()

	testutil.FailErr(t, "enumerate v2 after v1 release", <-v2ErrCh)
	res2 := <-v2Done
	if res2.ParserVersion != "v2" || len(res2.Rows) != 1 || res2.Rows[0].Name != "Alpha_V2" {
		t.Fatalf("unexpected v2 result: %+v", res2)
	}

	// 2. Overlapping foreground reader during ReleaseRoot with an already-canceled
	// caller context: retirement must wait for the reader, close the pooled DB,
	// remove DB files, and allow clean root reuse.
	_, _, releaseReader, err := store.acquireDB(ctx, "v2")
	testutil.FailErr(t, "acquire foreground reader lease", err)

	retireErr := make(chan error, 1)
	go func() {
		retireErr <- mgr.RetireBinding("", rootDir, true, false, false)
	}()

	testutil.WaitFor(t, "retirement waiting for active foreground reader", func() bool {
		store.dbMu.Lock()
		idleWait := store.dbIdle != nil
		store.dbMu.Unlock()
		store.mu.Lock()
		waiting := store.retire.retired && store.retire.inProgress && idleWait
		store.mu.Unlock()
		return waiting
	})
	canceledCtx, cancelLookup := context.WithCancel(ctx)
	cancelLookup()
	if _, cancelErr := mgr.Enumerate(canceledCtx, "p1|r1", Query{
		ProjectID: "p1", RootID: "r1", RootPath: rootDir, Extractor: extV2,
	}); !errors.Is(cancelErr, context.Canceled) {
		releaseReader()
		t.Fatalf("expected context.Canceled for canceled lookup during unfenced retirement, got %v", cancelErr)
	}
	if _, statErr := os.Stat(store.file); statErr != nil {
		releaseReader()
		t.Fatalf("expected DB file to remain present while foreground reader holds lease, statErr=%v", statErr)
	}
	releaseReader()
	testutil.FailErr(t, "retire root binding", <-retireErr)

	store.dbMu.Lock()
	dbAfterRetire := store.db
	store.dbMu.Unlock()
	if dbAfterRetire != nil {
		t.Fatal("expected retired Store to close pooled DB even with canceled caller ctx")
	}
	if _, statErr := os.Stat(store.file); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected retired declaration DB file removed, statErr=%v", statErr)
	}
	if _, _, _, err := store.acquireDB(ctx, "v2"); !errors.Is(err, pagedview.ErrExpired) {
		t.Fatalf("expected pagedview.ErrExpired on retired store, got %v", err)
	}

	resReused, err := mgr.Enumerate(ctx, "p1|r1", Query{
		ProjectID: "p1", RootID: "r1", RootPath: rootDir, Extractor: extV2,
	})
	testutil.FailErr(t, "enumerate after root reuse", err)
	if len(resReused.Rows) != 1 || resReused.Rows[0].Name != "Alpha_V2" {
		t.Fatalf("unexpected reused root result: %+v", resReused)
	}
}

func TestStoreSuspendToReleaseUnlinkEscalation(t *testing.T) {
	ctx := context.Background()
	mgr := newTestManager(t)
	rootDir := t.TempDir()
	testutil.FailErr(t, "write a.go", os.WriteFile(filepath.Join(rootDir, "a.go"), []byte("DECL function Alpha\n"), 0o644))
	extV2 := &testVersionedExtractor{version: "v2", suffix: "_V2"}
	_, err := mgr.Enumerate(ctx, "p1|r1", Query{
		ProjectID: "p1", RootID: "r1", RootPath: rootDir, Extractor: extV2,
	})
	testutil.FailErr(t, "enumerate initial", err)

	store2, err := mgr.StoreFor(t.Context(), Tree{Key: "p1|r1", ProjectID: "p1", RootID: "r1", RootPath: rootDir})
	testutil.FailErr(t, "StoreFor", err)
	_, _, releaseLease2, err := store2.acquireDB(ctx, "v2")
	testutil.FailErr(t, "acquire lease2", err)

	suspendErr := make(chan error, 1)
	go func() {
		suspendErr <- mgr.RetireBinding("p1", "", false, false, false)
	}()
	testutil.WaitFor(t, "suspend waiting on lease2", func() bool {
		store2.dbMu.Lock()
		idleWait := store2.dbIdle != nil
		store2.dbMu.Unlock()
		store2.mu.Lock()
		waiting := store2.retire.inProgress && idleWait
		store2.mu.Unlock()
		return waiting
	})

	releaseErr := make(chan error, 1)
	go func() {
		releaseErr <- mgr.RetireBinding("", rootDir, true, false, false)
	}()
	testutil.WaitFor(t, "release escalated retireUnlink", func() bool {
		store2.mu.Lock()
		escalated := store2.retire.unlink
		store2.mu.Unlock()
		return escalated
	})
	releaseLease2()
	testutil.FailErr(t, "suspend root binding", <-suspendErr)
	testutil.FailErr(t, "release root during suspend", <-releaseErr)
	if _, statErr := os.Stat(store2.file); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected DB file unlinked after suspend->release overlap, statErr=%v", statErr)
	}
}

func TestApplyUpdatesOlderGenerationCannotOverwriteNewer(t *testing.T) {
	ctx := context.Background()
	mgr := newTestManager(t)
	rootDir := t.TempDir()
	store, err := mgr.StoreFor(t.Context(), Tree{Key: "p1|r1", ProjectID: "p1", RootID: "r1", RootPath: rootDir})
	testutil.FailErr(t, "StoreFor", err)

	db, err := openDB(ctx, store.file)
	testutil.FailErr(t, "openDB", err)
	defer func() { _ = db.Close() }()
	_, _, err = ensureParserVersion(ctx, db, "test-v1")
	testutil.FailErr(t, "ensureParserVersion", err)

	gen1 := store.nextGeneration()
	gen2 := store.nextGeneration()

	_, _, err = applyUpdates(ctx, db, "test-v1", gen2, []fileUpdate{{
		path:        "race.go",
		revisionKey: "rev-2",
		state:       DeclarationStateComplete,
		writeGen:    gen2,
		rows: []DeclarationRow{{
			Name: "NewGen", FoldKey: "newgen", Kind: "function", Path: "race.go", Line: 1, Ordinal: 0, RevisionKey: "rev-2",
		}},
	}}, nil, false, testScreen)
	testutil.FailErr(t, "publish gen2", err)

	_, published, err := applyUpdates(ctx, db, "test-v1", gen1, []fileUpdate{{
		path:        "race.go",
		revisionKey: "rev-1",
		state:       DeclarationStateComplete,
		writeGen:    gen1,
		rows: []DeclarationRow{{
			Name: "OldGen", FoldKey: "oldgen", Kind: "function", Path: "race.go", Line: 1, Ordinal: 0, RevisionKey: "rev-1",
		}},
	}}, nil, false, testScreen)
	testutil.FailErr(t, "publish gen1", err)
	if len(published) != 0 {
		t.Fatalf("older scan gen=%d should not have published over gen=%d, published=%v", gen1, gen2, published)
	}

	rows, _, _, err := queryPersisted(ctx, db, Query{}, everyFile)
	testutil.FailErr(t, "query after race", err)
	if len(rows) != 1 || rows[0].Name != "NewGen" {
		t.Fatalf("rows = %+v, want [NewGen] preserved against older scan", rows)
	}
}

func everyFile(string) bool { return true }

func testScreen(s string) string { return s }

func TestAdmissionAsksTheCallerEveryTimeAndThePolicyOnce(t *testing.T) {
	mgr := newTestManager(t)
	asked := map[string]int{}
	leaves := map[string]int{}
	admit := mgr.admission(Query{
		Boundary: Boundary{Identity: "b", Path: func(dir string) string {
			asked[dir]++
			if dir == "vendor" {
				return "boundary"
			}
			return ""
		}},
		// The caller allows one file and then revokes.
		Admits: func(rel string) bool { leaves[rel]++; return len(leaves) == 1 },
	})
	paths := []string{"vendor/v.go", "ok/a.go", "ok/b.go"}
	for i, want := range []bool{false, true, false} {
		if got := admit.file(paths[i]); got != want {
			t.Fatalf("file(%s) = %t, want %t", paths[i], got, want)
		}
	}
	if len(leaves) != 2 {
		t.Fatalf("the caller was asked about %v, want both files inside the boundary", leaves)
	}
	if asked["ok"] != 1 || asked["."] != 1 {
		t.Fatalf("policy asked %v, want once for each directory", asked)
	}
	if admit.fresh().file("ok/b.go"); asked["ok"] != 2 {
		t.Fatalf("a fresh admission asked %v, want the policy asked again", asked)
	}
}

func TestApplyUpdatesFastInsertMultiBatchAndReadFileBounded(t *testing.T) {
	ctx := t.Context()
	rootDir := t.TempDir()
	mgr := newTestManager(t)
	store, err := mgr.StoreFor(t.Context(), Tree{Key: "k", ProjectID: "p", RootID: "r", RootPath: rootDir})
	testutil.FailErr(t, "StoreFor", err)
	db, err := openDB(ctx, store.file)
	testutil.FailErr(t, "openDB", err)
	defer func() { _ = db.Close() }()
	_, _, err = ensureParserVersion(ctx, db, "test-v1")
	testutil.FailErr(t, "ensureParserVersion", err)

	gen := store.nextGeneration()
	const n = declFileInsertBatchSize + 9
	updates := make([]fileUpdate, n)
	for i := range n {
		rel := fmt.Sprintf("pkg/f%03d.go", i)
		name := fmt.Sprintf("Sym%03d", i)
		updates[i] = fileUpdate{
			path:        rel,
			revisionKey: "rev-1",
			state:       DeclarationStateComplete,
			writeGen:    gen,
			rows: []DeclarationRow{{
				Name: name, FoldKey: strings.ToLower(name), Kind: "function", Path: rel, Line: 1, Ordinal: 0, RevisionKey: "rev-1",
			}},
		}
	}
	_, published, err := applyUpdates(ctx, db, "test-v1", gen, updates, nil, true, testScreen)
	testutil.FailErr(t, "applyUpdates fastInsert", err)
	if len(published) != n {
		t.Fatalf("published = %d, want %d", len(published), n)
	}
	rows, _, _, err := queryPersisted(ctx, db, Query{}, everyFile)
	testutil.FailErr(t, "queryPersisted", err)
	if len(rows) != n {
		t.Fatalf("rows = %d, want %d", len(rows), n)
	}

	// Verify readFileBounded handles growth past initial hint and caps at maxBytes+1.
	tmpPath := filepath.Join(rootDir, "bounded.txt")
	payload := strings.Repeat("a", 2048)
	testutil.FailErr(t, "write bounded.txt", os.WriteFile(tmpPath, []byte(payload), 0o644))
	f, err := os.Open(tmpPath)
	testutil.FailErr(t, "open bounded.txt", err)
	got, err := readFileBounded(f, 0, 2048)
	_ = f.Close()
	testutil.FailErr(t, "readFileBounded exact", err)
	if len(got) != 2048 {
		t.Fatalf("readFileBounded exact len = %d, want 2048", len(got))
	}
	f2, err := os.Open(tmpPath)
	testutil.FailErr(t, "open bounded.txt 2", err)
	got2, err := readFileBounded(f2, 16, 100)
	_ = f2.Close()
	testutil.FailErr(t, "readFileBounded capped", err)
	if len(got2) != 101 {
		t.Fatalf("readFileBounded capped len = %d, want 101", len(got2))
	}
}

func TestApplyUpdatesOverlappingScansBothOrdersAndCancel(t *testing.T) {
	ctx := t.Context()

	makeStore := func() (*Store, *sql.DB) {
		mgr := newTestManager(t)
		store, err := mgr.StoreFor(t.Context(), Tree{Key: "k", ProjectID: "p", RootID: "r", RootPath: t.TempDir()})
		testutil.FailErr(t, "StoreFor", err)
		db, err := openDB(ctx, store.file)
		testutil.FailErr(t, "openDB", err)
		t.Cleanup(func() { _ = db.Close() })
		_, _, err = ensureParserVersion(ctx, db, "test-v1")
		testutil.FailErr(t, "ensureParserVersion", err)
		return store, db
	}

	makeUpdate := func(path, rev, name string, gen uint64) fileUpdate {
		return fileUpdate{
			path:        path,
			revisionKey: rev,
			state:       DeclarationStateComplete,
			writeGen:    gen,
			rows: []DeclarationRow{{
				Name: name, FoldKey: strings.ToLower(name), Kind: "function", Path: path, Line: 1, Ordinal: 0, RevisionKey: rev,
			}},
		}
	}

	// Order 1: older scan (gen1) commits first on empty DB, then newer scan (gen2)
	// arrives claiming fastInsert=true (having snapshotted empty DB earlier).
	// Transaction-level EXISTS check must fall back to guarded upsert with no PK error or duplicates.
	store1, db1 := makeStore()
	g1 := store1.nextGeneration()
	g2 := store1.nextGeneration()
	_, pub1, err := applyUpdates(ctx, db1, "test-v1", g1, []fileUpdate{makeUpdate("a.go", "rev-1", "OldSym", g1)}, nil, true, testScreen)
	testutil.FailErr(t, "order1 gen1", err)
	if len(pub1) != 1 {
		t.Fatalf("order1 gen1 published = %d, want 1", len(pub1))
	}
	_, pub2, err := applyUpdates(ctx, db1, "test-v1", g2, []fileUpdate{makeUpdate("a.go", "rev-2", "NewSym", g2)}, nil, true, testScreen)
	testutil.FailErr(t, "order1 gen2 fastInsert fallback", err)
	if len(pub2) != 1 {
		t.Fatalf("order1 gen2 published = %d, want 1", len(pub2))
	}
	rows1, _, _, err := queryPersisted(ctx, db1, Query{}, everyFile)
	testutil.FailErr(t, "order1 query", err)
	if len(rows1) != 1 || rows1[0].Name != "NewSym" {
		t.Fatalf("order1 rows = %+v, want single [NewSym]", rows1)
	}

	// Order 2: newer scan (gen2) commits first with fastInsert=true, then older scan (gen1)
	// arrives claiming fastInsert=true. Older scan must be rejected without overwriting or duplicating.
	store2, db2 := makeStore()
	h1 := store2.nextGeneration()
	h2 := store2.nextGeneration()
	_, _, err = applyUpdates(ctx, db2, "test-v1", h2, []fileUpdate{makeUpdate("a.go", "rev-2", "NewSym", h2)}, nil, true, testScreen)
	testutil.FailErr(t, "order2 gen2", err)
	_, pubOld, err := applyUpdates(ctx, db2, "test-v1", h1, []fileUpdate{makeUpdate("a.go", "rev-1", "OldSym", h1)}, nil, true, testScreen)
	testutil.FailErr(t, "order2 gen1 rejected", err)
	if len(pubOld) != 0 {
		t.Fatalf("order2 older gen1 published = %v, want empty", pubOld)
	}
	rows2, _, _, err := queryPersisted(ctx, db2, Query{}, everyFile)
	testutil.FailErr(t, "order2 query", err)
	if len(rows2) != 1 || rows2[0].Name != "NewSym" {
		t.Fatalf("order2 rows = %+v, want single [NewSym]", rows2)
	}

	// The parser of the index is compared last, after the rows were written, so a
	// scan of another parser must be rolled back whole.
	store3, db3 := makeStore()
	cGen := store3.nextGeneration()
	_, _, otherErr := applyUpdates(ctx, db3, "other-parser", cGen, []fileUpdate{makeUpdate("c.go", "rev-c", "OtherSym", cGen)}, nil, true, testScreen)
	if otherErr == nil {
		t.Fatal("a scan of another parser was published")
	}
	var left int
	testutil.FailErr(t, "count rows after the rollback", db3.QueryRowContext(ctx,
		"SELECT (SELECT COUNT(*) FROM decl_files) + (SELECT COUNT(*) FROM decl_rows)").Scan(&left))
	if left != 0 {
		t.Fatalf("the failed publication left %d rows, want none", left)
	}
}

func TestFinalizeResultReportsUncoveredOnConcurrentRemoval(t *testing.T) {
	ctx := t.Context()
	rootDir := t.TempDir()
	testutil.FailErr(t, "write a.go", os.WriteFile(filepath.Join(rootDir, "a.go"), []byte("DECL Alpha\n"), 0o644))
	testutil.FailErr(t, "write b.go", os.WriteFile(filepath.Join(rootDir, "b.go"), []byte("DECL Beta\n"), 0o644))

	mgr := newTestManager(t)
	store, err := mgr.StoreFor(t.Context(), Tree{Key: "k-cov", ProjectID: "p", RootID: "r", RootPath: rootDir})
	testutil.FailErr(t, "StoreFor", err)
	db, err := openDB(ctx, store.file)
	testutil.FailErr(t, "openDB", err)
	defer func() { _ = db.Close() }()
	_, _, err = ensureParserVersion(ctx, db, "v1")
	testutil.FailErr(t, "ensureParserVersion", err)

	// Publish only a.go; simulate b.go missing due to concurrent tombstone/removal.
	gen := store.nextGeneration()
	rev, _, err := applyUpdates(ctx, db, "v1", gen, []fileUpdate{{
		path:        "a.go",
		revisionKey: "rev-a",
		state:       DeclarationStateComplete,
		writeGen:    gen,
		rows: []DeclarationRow{{
			Name: "Alpha", FoldKey: "alpha", Kind: "function", Path: "a.go", Line: 1, Ordinal: 0, RevisionKey: "rev-a",
		}},
	}}, nil, false, testScreen)
	testutil.FailErr(t, "publish a.go", err)

	admittedSet := map[string]struct{}{"a.go": {}, "b.go": {}}
	res, err := finalizeResult(
		ctx, db, store,
		Query{Extractor: &testVersionedExtractor{version: "v1"}},
		"v1", reconciled{revision: rev, scanned: 1}, 2, admittedSet,
		nil, false, mgr.admission(Query{}),
	)
	testutil.FailErr(t, "finalizeResult", err)
	if !res.Incomplete {
		t.Fatalf("expected Incomplete=true when b.go is missing from decl_files, got %+v", res)
	}
	foundUncovered := false
	for _, reason := range res.IncompleteReasons {
		if reason == ReasonUncoveredFile {
			foundUncovered = true
			break
		}
	}
	if !foundUncovered {
		t.Fatalf("IncompleteReasons = %v, want uncovered_file", res.IncompleteReasons)
	}
}

func TestApplyUpdatesBatchDisjointnessLaterChunkOverlapAndDuplicates(t *testing.T) {
	ctx := t.Context()
	mgr := newTestManager(t)
	rootDir := t.TempDir()
	store, err := mgr.StoreFor(t.Context(), Tree{Key: "k-disjoint", ProjectID: "p", RootID: "r", RootPath: rootDir})
	testutil.FailErr(t, "StoreFor", err)
	db, err := openDB(ctx, store.file)
	testutil.FailErr(t, "openDB", err)
	defer func() { _ = db.Close() }()
	_, _, err = ensureParserVersion(ctx, db, "v1")
	testutil.FailErr(t, "ensureParserVersion", err)

	makeUpd := func(path, sym string, gen uint64) fileUpdate {
		return fileUpdate{
			path: path, revisionKey: "rev-" + sym, state: DeclarationStateComplete,
			writeGen: gen,
			rows: []DeclarationRow{{
				Name: sym, FoldKey: strings.ToLower(sym), Kind: "function", Path: path, Line: 1, Ordinal: 0, RevisionKey: "rev-" + sym,
			}},
		}
	}

	g1 := store.nextGeneration()
	g2 := store.nextGeneration()

	// Batch 1 (disjoint): inserts 300 paths (> declFileInsertBatchSize=256) on fast path.
	batch1 := make([]fileUpdate, 300)
	for i := range batch1 {
		batch1[i] = makeUpd(fmt.Sprintf("b1/f%03d.go", i), fmt.Sprintf("B1Sym%03d", i), g1)
	}
	_, pub1, err := applyUpdates(ctx, db, "v1", g1, batch1, nil, true, testScreen)
	testutil.FailErr(t, "batch1", err)
	if len(pub1) != 300 {
		t.Fatalf("batch1 published = %d, want 300", len(pub1))
	}

	// Concurrent higher-gen scan commits both an early-chunk path (b2/f010.go) and
	// a later-chunk path (b2/f280.go, beyond declFileInsertBatchSize=256) before g1's Batch 2 arrives.
	_, _, err = applyUpdates(ctx, db, "v1", g2, []fileUpdate{
		makeUpd("b2/f010.go", "NewerG2Sym", g2),
		makeUpd("b2/f280.go", "NewerG2LaterSym", g2),
	}, nil, true, testScreen)
	testutil.FailErr(t, "g2 overlap", err)

	// Batch 2 (g1, fastInsert=true) spans disjoint paths PLUS overlapping paths in
	// both chunk 0 and chunk 1, plus a duplicate path within the batch itself:
	// batchPathsDisjoint must detect the overlap inside tx and fall back to write_gen guards,
	// publishing the 298 disjoint paths without overwriting either g2 symbol.
	batch2 := make([]fileUpdate, 300)
	for i := range batch2 {
		batch2[i] = makeUpd(fmt.Sprintf("b2/f%03d.go", i), fmt.Sprintf("B2OldSym%03d", i), g1)
	}
	batch2 = append(batch2, makeUpd("b2/f001.go", "B2DupSym001", g1))
	_, pub2, err := applyUpdates(ctx, db, "v1", g1, batch2, nil, true, testScreen)
	testutil.FailErr(t, "batch2 overlap", err)
	published := make(map[string]bool, len(pub2))
	for _, path := range pub2 {
		published[path] = true
	}
	if len(published) != 298 || published["b2/f010.go"] || published["b2/f280.go"] {
		t.Fatalf("batch2 published %d paths, want 298 without b2/f010.go and b2/f280.go, which g2 guards", len(published))
	}

	rows, _, _, err := queryPersisted(ctx, db, Query{Name: "NewerG2Sym"}, everyFile)
	testutil.FailErr(t, "query NewerG2Sym", err)
	if len(rows) != 1 || rows[0].Path != "b2/f010.go" {
		t.Fatalf("NewerG2Sym rows = %+v, want single row for b2/f010.go", rows)
	}
	laterRows, _, _, err := queryPersisted(ctx, db, Query{Name: "NewerG2LaterSym"}, everyFile)
	testutil.FailErr(t, "query NewerG2LaterSym", err)
	if len(laterRows) != 1 || laterRows[0].Path != "b2/f280.go" {
		t.Fatalf("NewerG2LaterSym rows = %+v, want single row for b2/f280.go", laterRows)
	}
	staleRows, _, _, err := queryPersisted(ctx, db, Query{Name: "B2OldSym010"}, everyFile)
	testutil.FailErr(t, "query stale", err)
	if len(staleRows) != 0 {
		t.Fatalf("stale B2OldSym010 overwrote g2: %+v", staleRows)
	}
	staleLaterRows, _, _, err := queryPersisted(ctx, db, Query{Name: "B2OldSym280"}, everyFile)
	testutil.FailErr(t, "query stale later", err)
	if len(staleLaterRows) != 0 {
		t.Fatalf("stale B2OldSym280 overwrote g2: %+v", staleLaterRows)
	}
}

func TestScanBatchesPipelinedCancellationPreservesCompletedWork(t *testing.T) {
	rootDir := t.TempDir()
	const totalFiles = 600
	for i := range totalFiles {
		name := fmt.Sprintf("f%03d.go", i)
		testutil.FailErr(t, "write "+name, os.WriteFile(filepath.Join(rootDir, name), []byte(fmt.Sprintf("DECL function PipeSym%03d\n", i)), 0o644))
	}

	mgr := newTestManager(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var seen atomic.Int32
	ext := &testCancelExtractor{
		version: "v1",
		onExtract: func(path string) {
			if seen.Add(1) == 540 {
				cancel()
			}
		},
	}

	// More files than one batch commit in a pipeline.
	_, err := mgr.Enumerate(ctx, "k-pipe-cancel", Query{
		ProjectID: "p",
		RootID:    "r",
		RootPath:  rootDir,
		Extractor: ext,
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Enumerate err = %v, want context.Canceled", err)
	}

	// Follow-up Enumerate on a fresh context must reuse completed persisted files.
	res, err := mgr.Enumerate(t.Context(), "k-pipe-cancel", Query{
		ProjectID: "p",
		RootID:    "r",
		RootPath:  rootDir,
		Extractor: &testVersionedExtractor{version: "v1"},
	})
	testutil.FailErr(t, "follow-up Enumerate", err)
	if len(res.Rows) != totalFiles {
		t.Fatalf("follow-up rows = %d, want %d", len(res.Rows), totalFiles)
	}
	if res.FilesReused == 0 {
		t.Fatalf("expected follow-up Enumerate to reuse completed pipelined batches, got FilesReused=0")
	}
}

type testCancelExtractor struct {
	version   string
	onExtract func(path string)
}

func (e *testCancelExtractor) ParserVersion() string                         { return e.version }
func (e *testCancelExtractor) Provides(context.Context, string, []byte) bool { return true }
func (e *testCancelExtractor) ExtractDeclarations(ctx context.Context, path string, data []byte) DeclarationExtraction {
	if e.onExtract != nil {
		e.onExtract(path)
	}
	return (&testVersionedExtractor{version: e.version}).ExtractDeclarations(ctx, path, data)
}

func TestManagerEvictsIdleStoresAboveLimitAndReopensWarm(t *testing.T) {
	storeDir := t.TempDir()
	mgr := NewManager(Host{
		DirPath:       func() (string, error) { return storeDir, nil },
		MaxOpenStores: 2,
	})
	t.Cleanup(func() { mgr.Clear(context.Background()) })

	ext := &testVersionedExtractor{version: "v1"}
	roots := make([]string, 4)
	for i := range roots {
		r := t.TempDir()
		testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(r, "a.go"), []byte("DECL function F\n"), 0o600))
		roots[i] = r
		res, err := mgr.Enumerate(t.Context(), fmt.Sprintf("k-%d", i), Query{
			ProjectID: "p",
			RootID:    fmt.Sprintf("r-%d", i),
			RootPath:  r,
			Extractor: ext,
		})
		testutil.FailErr(t, fmt.Sprintf("enumerate root %d", i), err)
		if len(res.Rows) != 1 {
			t.Fatalf("root %d rows = %d, want 1", i, len(res.Rows))
		}
	}

	if openCount := mgr.openDBCount.Load(); openCount > 2 {
		t.Fatalf("open declaration DBs = %d, want <= 2", openCount)
	}
	mgr.mu.Lock()
	regCount := len(mgr.stores)
	mgr.mu.Unlock()
	if regCount != 4 {
		t.Fatalf("registered stores = %d, want 4 (metadata retained across DB eviction)", regCount)
	}

	// Reopening the evicted oldest root must reuse its persisted on-disk DB without rescanning.
	res, err := mgr.Enumerate(t.Context(), "k-0", Query{
		ProjectID: "p",
		RootID:    "r-0",
		RootPath:  roots[0],
		Extractor: ext,
	})
	testutil.FailErr(t, "reopen evicted root 0", err)
	if len(res.Rows) != 1 || res.FilesReused != 1 || res.FilesScanned != 0 {
		t.Fatalf("reopen evicted root 0: rows=%d reused=%d scanned=%d, want 1/1/0", len(res.Rows), res.FilesReused, res.FilesScanned)
	}

	// Edit a file in evicted root 1 and invalidate while its DB handle is closed.
	// Reopening must observe the invalidation and pick up the edited declaration.
	testutil.FailErr(t, "edit root 1", os.WriteFile(filepath.Join(roots[1], "a.go"), []byte("DECL function G\n"), 0o600))
	mgr.Invalidate(func(storeRootPath string) ([]string, bool) {
		return nil, filepath.Clean(storeRootPath) == filepath.Clean(roots[1])
	})
	res1, err := mgr.Enumerate(t.Context(), "k-1", Query{
		ProjectID: "p",
		RootID:    "r-1",
		RootPath:  roots[1],
		Extractor: ext,
	})
	testutil.FailErr(t, "reopen invalidated evicted root 1", err)
	if len(res1.Rows) != 1 || res1.Rows[0].Name != "G" || res1.FilesScanned != 1 {
		t.Fatalf("invalidated evicted root 1: rows=%+v scanned=%d, want [G] scanned=1", res1.Rows, res1.FilesScanned)
	}

	// ReleaseRoot on an evicted root (roots[2] has its DB closed) must still unlink DB/WAL/SHM.
	s2, err := mgr.StoreFor(t.Context(), Tree{Key: "k-2", ProjectID: "p", RootID: "r-2", RootPath: roots[2]})
	testutil.FailErr(t, "store 2", err)
	s2File := s2.File()
	testutil.FailErr(t, "release evicted root 2", mgr.ReleaseRoot(t.Context(), roots[2]))
	for _, suffix := range []string{"", "-wal", "-shm"} {
		if _, statErr := os.Stat(s2File + suffix); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("expected %s to be unlinked after ReleaseRoot on evicted store, stat err=%v", s2File+suffix, statErr)
		}
	}

	// Drain must close idle DB handles cleanly without deleting on-disk state.
	testutil.FailErr(t, "drain", mgr.Drain(t.Context()))
	if openCount := mgr.openDBCount.Load(); openCount != 0 {
		t.Fatalf("openDBCount after Drain = %d, want 0", openCount)
	}
}

func TestManagerConcurrentForegroundOverflowConvergesOnRelease(t *testing.T) {
	storeDir := t.TempDir()
	mgr := NewManager(Host{
		DirPath:       func() (string, error) { return storeDir, nil },
		MaxOpenStores: 2,
	})
	t.Cleanup(func() { mgr.Clear(context.Background()) })

	releases := make([]func(), 4)
	for i := range 4 {
		r := t.TempDir()
		s, err := mgr.StoreFor(t.Context(), Tree{Key: fmt.Sprintf("ov-%d", i), ProjectID: "p", RootID: fmt.Sprintf("r-%d", i), RootPath: r})
		testutil.FailErr(t, "StoreFor", err)
		_, _, rel, err := s.acquireDB(t.Context(), "v1")
		testutil.FailErr(t, "acquireDB", err)
		releases[i] = rel
	}
	if got := mgr.openDBCount.Load(); got != 4 {
		t.Fatalf("concurrent foreground openDBCount = %d, want 4 while all held", got)
	}
	// Releasing all four without any further insertion must converge to <= MaxOpenStores.
	for _, rel := range releases {
		rel()
	}
	if got := mgr.openDBCount.Load(); got > 2 {
		t.Fatalf("openDBCount after release convergence = %d, want <= 2", got)
	}
}

func TestRecheckFileBeforePublishSameInodeReopenedChangePreventsPublication(t *testing.T) {
	root := t.TempDir()
	staleRel := "stale.go"
	staleAbs := filepath.Join(root, staleRel)
	validRel := "valid.go"
	validAbs := filepath.Join(root, validRel)

	origContent := []byte("DECL function StaleDecl\n")
	validContent := []byte("DECL function ValidDecl\n")
	testutil.FailErr(t, "write stale original", os.WriteFile(staleAbs, origContent, 0o600))
	testutil.FailErr(t, "write valid control", os.WriteFile(validAbs, validContent, 0o600))

	openedStale, err := os.Lstat(staleAbs)
	testutil.FailErr(t, "lstat stale original", err)
	openedValid, err := os.Lstat(validAbs)
	testutil.FailErr(t, "lstat valid control", err)

	mgr := NewManager(Host{})

	// Unchanged control passes with real *os.fileStat snapshots.
	if reason, valErr := validateRecheckedMetadata(openedStale, int64(len(origContent)), openedStale, openedStale, mgr.stampOf); reason != "" || valErr != nil {
		t.Fatalf("unchanged metadata = (%q, %v), want (\"\", nil)", reason, valErr)
	}

	osRoot, err := os.OpenRoot(root)
	testutil.FailErr(t, "OpenRoot", err)
	defer func() { _ = osRoot.Close() }()
	opener := newRootFileOpener(osRoot)
	defer func() { _ = opener.Close() }()

	stored := persistedRows{osRoot: osRoot, opener: opener, stampOf: mgr.stampOf, floorOf: mgr.changeFloor}
	staleUpdate := fileUpdate{
		path:        staleRel,
		revisionKey: "v1-stale",
		state:       DeclarationStateComplete,
		readBytes:   int64(len(origContent)),
		openedInfo:  openedStale,
		rows: []DeclarationRow{{
			Name:        "StaleDecl",
			FoldKey:     "staledecl",
			Kind:        "function",
			Path:        staleRel,
			Line:        1,
			Ordinal:     0,
			RevisionKey: "v1-stale",
		}},
	}
	validUpdate := fileUpdate{
		path:          validRel,
		revisionKey:   "v1-valid",
		contentSHA256: contentSHA256Hex([]byte(validContent)),
		state:         DeclarationStateComplete,
		readBytes:     int64(len(validContent)),
		openedInfo:    openedValid,
		rows: []DeclarationRow{{
			Name:        "ValidDecl",
			FoldKey:     "validdecl",
			Kind:        "function",
			Path:        validRel,
			Line:        1,
			Ordinal:     0,
			RevisionKey: "v1-valid",
		}},
	}

	// 1. Same-inode overwrite with differing size: capture real reopened f.Stat()
	//    and verify validateRecheckedMetadata catches the reopened change even when
	//    lstatInfo still holds the pre-edit snapshot, and recheckChunk keeps valid.go
	//    while excluding stale.go with concurrent_modification.
	f1, err := os.OpenFile(staleAbs, os.O_WRONLY|os.O_TRUNC, 0o600)
	testutil.FailErr(t, "open same-inode size overwrite", err)
	_, err = f1.WriteString("DECL function UpdatedLongerDecl\n")
	testutil.FailErr(t, "write same-inode size overwrite", err)
	testutil.FailErr(t, "close same-inode size overwrite", f1.Close())

	rf1, err := osRoot.Open(staleRel)
	testutil.FailErr(t, "reopen after size overwrite", err)
	diffSizeFInfo, err := rf1.Stat()
	_ = rf1.Close()
	testutil.FailErr(t, "stat reopened after size overwrite", err)
	if !os.SameFile(openedStale, diffSizeFInfo) {
		t.Fatalf("expected same-inode overwrite to preserve os.SameFile identity")
	}
	if reason, valErr := validateRecheckedMetadata(openedStale, int64(len(origContent)), openedStale, diffSizeFInfo, mgr.stampOf); reason != ReasonConcurrentModification || valErr == nil {
		t.Fatalf("differing reopened size = (%q, %v), want (concurrent_modification, non-nil)", reason, valErr)
	}
	verified, pubErrs, pubReasons := recheckChunk(t.Context(), stored, []fileUpdate{staleUpdate, validUpdate}, mgr.admission(Query{}), 1)
	if len(verified) != 1 || verified[0].path != validRel || len(pubErrs) != 1 || pubErrs[0].Path != staleRel || len(pubReasons) != 1 || pubReasons[0] != ReasonConcurrentModification {
		t.Fatalf("same-inode size edit recheck: verified=%+v errs=%+v reasons=%+v", verified, pubErrs, pubReasons)
	}

	// 2. Same-inode overwrite restoring exact original byte length with a deterministically
	//    advanced mtime via os.Chtimes: verify real identity, unchanged size, differing stamp.
	f2, err := os.OpenFile(staleAbs, os.O_WRONLY|os.O_TRUNC, 0o600)
	testutil.FailErr(t, "open same-size overwrite", err)
	_, err = f2.WriteString("DECL function FreshDecl\n")
	testutil.FailErr(t, "write same-size overwrite", err)
	testutil.FailErr(t, "close same-size overwrite", f2.Close())
	future := openedStale.ModTime().Add(2 * time.Second)
	testutil.FailErr(t, "chtimes", os.Chtimes(staleAbs, future, future))

	rf2, err := osRoot.Open(staleRel)
	testutil.FailErr(t, "reopen after stamp overwrite", err)
	diffStampFInfo, err := rf2.Stat()
	_ = rf2.Close()
	testutil.FailErr(t, "stat reopened after stamp overwrite", err)
	if !os.SameFile(openedStale, diffStampFInfo) {
		t.Fatalf("expected same-size overwrite to preserve os.SameFile identity")
	}
	if diffStampFInfo.Size() != openedStale.Size() {
		t.Fatalf("expected same size (%d == %d) for stamp-only check", diffStampFInfo.Size(), openedStale.Size())
	}
	if reason, valErr := validateRecheckedMetadata(openedStale, int64(len(origContent)), openedStale, diffStampFInfo, mgr.stampOf); reason != ReasonConcurrentModification || valErr == nil {
		t.Fatalf("differing reopened stamp = (%q, %v), want (concurrent_modification, non-nil)", reason, valErr)
	}
	verified2, pubErrs2, pubReasons2 := recheckChunk(t.Context(), stored, []fileUpdate{staleUpdate, validUpdate}, mgr.admission(Query{}), 1)
	if len(verified2) != 1 || verified2[0].path != validRel || len(pubErrs2) != 1 || pubErrs2[0].Path != staleRel || len(pubReasons2) != 1 || pubReasons2[0] != ReasonConcurrentModification {
		t.Fatalf("same-inode stamp edit recheck: verified=%+v errs=%+v reasons=%+v", verified2, pubErrs2, pubReasons2)
	}

	// 3. Exercise the real SQLite store with the mixed chunk: ValidDecl is published
	//    in decl_rows while the concurrently modified StaleDecl is excluded.
	db, err := openDB(t.Context(), filepath.Join(t.TempDir(), "decl.db"))
	testutil.FailErr(t, "openDB", err)
	t.Cleanup(func() { _ = db.Close() })
	_, _, err = ensureParserVersion(t.Context(), db, "v1")
	testutil.FailErr(t, "ensureParserVersion", err)
	_, _, err = applyUpdates(t.Context(), db, "v1", 1, verified2, nil, false, testScreen)
	testutil.FailErr(t, "applyUpdates", err)
	var validCount, staleCount int
	testutil.FailErr(t, "count valid declarations", db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM decl_rows WHERE path = ? AND name = ?`, validRel, "ValidDecl").Scan(&validCount))
	testutil.FailErr(t, "count stale declarations", db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM decl_rows WHERE path = ?`, staleRel).Scan(&staleCount))
	if validCount != 1 || staleCount != 0 {
		t.Fatalf("decl_rows after mixed recheck publish: validCount=%d staleCount=%d, want 1 and 0", validCount, staleCount)
	}
}

type parseErrorTestExtractor struct {
	base       *testVersionedExtractor
	brokenFile string
	parseCalls *atomic.Int32
}

func (e *parseErrorTestExtractor) ParserVersion() string                         { return e.base.ParserVersion() }
func (e *parseErrorTestExtractor) Provides(context.Context, string, []byte) bool { return true }

func (e *parseErrorTestExtractor) ExtractDeclarations(ctx context.Context, relPath string, content []byte) DeclarationExtraction {
	if relPath == e.brokenFile {
		e.parseCalls.Add(1)
		return DeclarationExtraction{Supported: true, Final: true, Err: errors.New("syntax error")}
	}
	return e.base.ExtractDeclarations(ctx, relPath, content)
}

// A transient read/open failure is not a property of the file's content: it
// must not be stored under the file's revision or mark the file covered. When the
// next query runs against the exact same unchanged file, it reads the file,
// returns its declarations, and is complete.
func TestTransientReadErrorNotPersistedAndRecoversWithoutFileChange(t *testing.T) {
	root := t.TempDir()
	storeDir := t.TempDir()
	testutil.FailErr(t, "write alpha.go", os.WriteFile(filepath.Join(root, "alpha.go"), []byte("DECL function Alpha\n"), 0o600))
	testutil.FailErr(t, "write broken.go", os.WriteFile(filepath.Join(root, "broken.go"), []byte("PARSE_ERROR\n"), 0o600))

	var failOpen atomic.Bool
	failOpen.Store(true)
	mgr := NewManager(Host{
		DirPath: func() (string, error) { return storeDir, nil },
	})
	mgr.beforeOpen = func(fsPath string) error {
		if filepath.ToSlash(fsPath) == "alpha.go" && failOpen.Load() {
			return errors.New("too many open files")
		}
		return nil
	}
	t.Cleanup(func() { mgr.Clear(context.Background()) })

	var parseCalls atomic.Int32
	baseExtractor := &testVersionedExtractor{version: "v1"}
	extractor := &parseErrorTestExtractor{base: baseExtractor, brokenFile: "broken.go", parseCalls: &parseCalls}

	watchState := func(context.Context) WatchProof {
		return WatchProof{WatchRoot: root, WatchEpoch: 1, BootID: "boot-1", Epoch: 1, Opened: 1, Valid: true}
	}

	// First query: alpha.go fails to open transiently; coverage is recorded with
	// alpha.go owed for re-read on the next query.
	first, err := mgr.Enumerate(t.Context(), "root-1", Query{
		ProjectID:  "p1",
		RootID:     "r1",
		RootPath:   root,
		Scope:      Scope{HumanAudience: true, IncludeHidden: true},
		Extractor:  extractor,
		WatchState: watchState,
	})
	testutil.FailErr(t, "first enumerate", err)
	if !first.Incomplete {
		t.Fatalf("first enumerate Incomplete = false, want true")
	}
	if len(first.Rows) != 0 {
		t.Fatalf("first enumerate Rows = %+v, want none while alpha.go failed to open", first.Rows)
	}
	if len(first.Errors) != 2 {
		t.Fatalf("first enumerate Errors = %+v, want alpha.go read error + broken.go parse error", first.Errors)
	}

	// Clear the transient open failure while leaving alpha.go and broken.go
	// completely untouched on disk.
	failOpen.Store(false)
	second, err := mgr.Enumerate(t.Context(), "root-1", Query{
		ProjectID:  "p1",
		RootID:     "r1",
		RootPath:   root,
		Scope:      Scope{HumanAudience: true, IncludeHidden: true},
		Extractor:  extractor,
		WatchState: watchState,
	})
	testutil.FailErr(t, "second enumerate", err)
	if second.TreeWalks != 0 {
		t.Fatalf("second enumerate TreeWalks = %d, want 0 (owed read only, no whole-tree walk)", second.TreeWalks)
	}
	if second.FilesScanned != 1 {
		t.Fatalf("second enumerate FilesScanned = %d, want 1 (only owed alpha.go)", second.FilesScanned)
	}
	if len(second.Rows) != 1 || second.Rows[0].Name != "Alpha" || second.Rows[0].Path != "alpha.go" {
		t.Fatalf("second enumerate Rows = %+v, want [Alpha in alpha.go]", second.Rows)
	}
	// Content parse error on unchanged broken.go stayed persisted (not re-parsed).
	if got := parseCalls.Load(); got != 1 {
		t.Fatalf("broken.go parse calls = %d, want 1 (content parse error kept under revision)", got)
	}

	// Permanently unreadable file + transient recovery:
	// - While beta.go stays unreadable, coverage is kept with beta.go recorded
	//   as owed so subsequent queries do NOT walk the tree and only re-read beta.go.
	// - Once beta.go's transient open error clears, the next query reads only the
	//   owed file(s) without walking the tree and becomes complete when none remain.
	root2 := t.TempDir()
	testutil.FailErr(t, "write good.go", os.WriteFile(filepath.Join(root2, "good.go"), []byte("DECL function Good\n"), 0o600))
	testutil.FailErr(t, "write beta.go", os.WriteFile(filepath.Join(root2, "beta.go"), []byte("DECL function Beta\n"), 0o600))
	failOpen.Store(true)
	mgr.beforeOpen = func(fsPath string) error {
		if filepath.ToSlash(fsPath) == "beta.go" && failOpen.Load() {
			return os.ErrPermission
		}
		return nil
	}
	q2 := Query{
		ProjectID: "p1",
		RootID:    "r2",
		RootPath:  root2,
		Scope:     Scope{HumanAudience: true, IncludeHidden: true},
		Extractor: baseExtractor,
		WatchState: func(context.Context) WatchProof {
			return WatchProof{WatchRoot: root2, WatchEpoch: 1, BootID: "boot-1", Epoch: 1, Opened: 1, Valid: true}
		},
	}
	r1, err := mgr.Enumerate(t.Context(), "root-2", q2)
	testutil.FailErr(t, "root2 first enumerate", err)
	if !r1.Incomplete || len(r1.Rows) != 1 || r1.Rows[0].Name != "Good" || len(r1.Errors) != 1 || r1.Errors[0].Path != "beta.go" {
		t.Fatalf("root2 first enumerate = incomplete:%v rows:%+v errs:%+v", r1.Incomplete, r1.Rows, r1.Errors)
	}
	// While beta.go remains unreadable, repeat query must NOT walk the tree; it
	// reads Good from the store and re-attempts only owed beta.go.
	rRepeat, err := mgr.Enumerate(t.Context(), "root-2", q2)
	testutil.FailErr(t, "root2 repeat unreadable enumerate", err)
	if rRepeat.TreeWalks != 0 {
		t.Fatalf("root2 repeat TreeWalks = %d, want 0 (must reuse coverage and re-read only owed files)", rRepeat.TreeWalks)
	}
	if rRepeat.FilesScanned != 1 {
		t.Fatalf("root2 repeat FilesScanned = %d, want 1 (only owed beta.go)", rRepeat.FilesScanned)
	}
	if !rRepeat.Incomplete || len(rRepeat.Rows) != 1 || rRepeat.Rows[0].Name != "Good" || len(rRepeat.Errors) != 1 || rRepeat.Errors[0].Path != "beta.go" {
		t.Fatalf("root2 repeat enumerate = incomplete:%v rows:%+v errs:%+v", rRepeat.Incomplete, rRepeat.Rows, rRepeat.Errors)
	}
	// Once beta.go becomes readable (unchanged on disk), next query reads only
	// beta.go (no tree walk), returns both declarations, and is complete.
	failOpen.Store(false)
	r2, err := mgr.Enumerate(t.Context(), "root-2", q2)
	testutil.FailErr(t, "root2 recovered enumerate", err)
	if r2.TreeWalks != 0 || r2.FilesScanned != 1 {
		t.Fatalf("root2 recovered TreeWalks=%d FilesScanned=%d, want 0 and 1", r2.TreeWalks, r2.FilesScanned)
	}
	if r2.Incomplete || len(r2.Errors) != 0 || len(r2.Rows) != 2 {
		t.Fatalf("root2 recovered = incomplete:%v errs:%+v rows:%+v, want complete with 2 rows", r2.Incomplete, r2.Errors, r2.Rows)
	}
	// Subsequent query hits pure zero-I/O coverage fast path (0 tree walks, 0 scans).
	r3, err := mgr.Enumerate(t.Context(), "root-2", q2)
	testutil.FailErr(t, "root2 clean fast-path enumerate", err)
	if r3.TreeWalks != 0 || r3.FilesScanned != 0 || r3.Incomplete || len(r3.Rows) != 2 {
		t.Fatalf("root2 clean fast-path = walks:%d scanned:%d incomplete:%v rows:%d, want 0, 0, false, 2", r3.TreeWalks, r3.FilesScanned, r3.Incomplete, len(r3.Rows))
	}
}

func TestCoveredOwedReadPropagatesReadMetaFailureAndNextQuerySucceeds(t *testing.T) {
	root := t.TempDir()
	storeDir := t.TempDir()
	testutil.FailErr(t, "write good.go", os.WriteFile(filepath.Join(root, "good.go"), []byte("DECL function Good\n"), 0o600))
	testutil.FailErr(t, "write beta.go", os.WriteFile(filepath.Join(root, "beta.go"), []byte("DECL function Beta\n"), 0o600))

	var failOpen atomic.Bool
	failOpen.Store(true)
	mgr := NewManager(Host{
		DirPath: func() (string, error) { return storeDir, nil },
	})
	mgr.beforeOpen = func(fsPath string) error {
		if filepath.ToSlash(fsPath) == "beta.go" && failOpen.Load() {
			return os.ErrPermission
		}
		return nil
	}
	t.Cleanup(func() { mgr.Clear(context.Background()) })

	q := Query{
		ProjectID: "p1",
		RootID:    "r1",
		RootPath:  root,
		Scope:     Scope{HumanAudience: true, IncludeHidden: true},
		Extractor: &testVersionedExtractor{version: "v1"},
		WatchState: func(context.Context) WatchProof {
			return WatchProof{WatchRoot: root, WatchEpoch: 1, BootID: "boot-1", Epoch: 1, Opened: 1, Valid: true}
		},
	}

	// First query records coverage with beta.go owed.
	r1, err := mgr.Enumerate(t.Context(), "root-1", q)
	testutil.FailErr(t, "first enumerate", err)
	if !r1.Incomplete || len(r1.Rows) != 1 || r1.Rows[0].Name != "Good" {
		t.Fatalf("first enumerate = incomplete:%v rows:%+v, want incomplete with [Good]", r1.Incomplete, r1.Rows)
	}

	// Second query publishes beta.go, then readMeta fails once; error must propagate.
	failOpen.Store(false)
	readMetaErr := errors.New("simulated readMeta failure")
	var failMetaOnce atomic.Bool
	failMetaOnce.Store(true)
	mgr.readMetaHook = func(ctx context.Context, db *sql.DB) (metaRecord, error) {
		if failMetaOnce.Swap(false) {
			return metaRecord{}, readMetaErr
		}
		return readMeta(ctx, db)
	}
	if _, err := mgr.Enumerate(t.Context(), "root-1", q); !errors.Is(err, readMetaErr) {
		t.Fatalf("second enumerate err = %v, want %v", err, readMetaErr)
	}

	// Third query succeeds with both declarations and complete coverage.
	r3, err := mgr.Enumerate(t.Context(), "root-1", q)
	testutil.FailErr(t, "third enumerate", err)
	if r3.Incomplete || len(r3.Errors) != 0 || len(r3.Rows) != 2 {
		t.Fatalf("third enumerate = incomplete:%v errs:%+v rows:%+v, want complete with 2 rows", r3.Incomplete, r3.Errors, r3.Rows)
	}
}

func TestEnumerateExcludesUnreadableFileStaleSymbols(t *testing.T) {
	root := t.TempDir()
	storeDir := t.TempDir()
	testutil.FailErr(t, "write alpha.go", os.WriteFile(filepath.Join(root, "alpha.go"), []byte("DECL function Alpha\n"), 0o644))
	testutil.FailErr(t, "write beta.go", os.WriteFile(filepath.Join(root, "beta.go"), []byte("DECL function Beta\n"), 0o644))

	var failBeta atomic.Bool
	mgr := NewManager(Host{
		DirPath: func() (string, error) { return storeDir, nil },
	})
	mgr.beforeOpen = func(fsPath string) error {
		if filepath.ToSlash(fsPath) == "beta.go" && failBeta.Load() {
			return os.ErrPermission
		}
		return nil
	}
	t.Cleanup(func() { mgr.Clear(context.Background()) })

	q := Query{
		ProjectID: "p1",
		RootID:    "r1",
		RootPath:  root,
		Scope:     Scope{HumanAudience: true, IncludeHidden: true},
		Extractor: &testVersionedExtractor{version: "v1"},
	}

	r1, err := mgr.Enumerate(t.Context(), "root-unreadable", q)
	testutil.FailErr(t, "initial enumerate", err)
	if len(r1.Rows) != 2 {
		t.Fatalf("initial rows = %+v, want 2", r1.Rows)
	}

	// Modify beta.go so it is stale, then make it unreadable; its old Beta symbol must not be shown as current.
	testutil.FailErr(t, "update beta.go", os.WriteFile(filepath.Join(root, "beta.go"), []byte("DECL function BetaUpdated\n"), 0o644))
	failBeta.Store(true)
	r2, err := mgr.Enumerate(t.Context(), "root-unreadable", q)
	testutil.FailErr(t, "enumerate with unreadable beta.go", err)
	if !r2.Incomplete || len(r2.Errors) == 0 {
		t.Fatalf("expected incomplete result with error for unreadable beta.go, got incomplete=%v errs=%+v", r2.Incomplete, r2.Errors)
	}
	for _, row := range r2.Rows {
		if row.Path == "beta.go" {
			t.Fatalf("stale symbol for unreadable beta.go was returned as current: %+v", row)
		}
	}
}

func TestEnumerateRescansWhenMaxFileBytesChanges(t *testing.T) {
	root := t.TempDir()
	storeDir := t.TempDir()
	content := []byte("DECL function LargeSym\n" + strings.Repeat("// padding\n", 10))
	testutil.FailErr(t, "write large.go", os.WriteFile(filepath.Join(root, "large.go"), content, 0o644))

	mgr := NewManager(Host{
		DirPath: func() (string, error) { return storeDir, nil },
	})
	t.Cleanup(func() { mgr.Clear(context.Background()) })

	base := Query{
		ProjectID: "p1",
		RootID:    "r1",
		RootPath:  root,
		Scope:     Scope{HumanAudience: true, IncludeHidden: true},
		Extractor: &testVersionedExtractor{version: "v1"},
	}

	small := base
	small.MaxFileBytes = 16
	r1, err := mgr.Enumerate(t.Context(), "root-limit", small)
	testutil.FailErr(t, "small limit enumerate", err)
	if len(r1.Rows) != 0 {
		t.Fatalf("small limit rows = %+v, want 0 (oversized)", r1.Rows)
	}

	large := base
	large.MaxFileBytes = int64(len(content) + 64)
	r2, err := mgr.Enumerate(t.Context(), "root-limit", large)
	testutil.FailErr(t, "larger limit enumerate", err)
	if len(r2.Rows) != 1 || r2.Rows[0].Name != "LargeSym" {
		t.Fatalf("larger limit rows = %+v, want [LargeSym] after re-reading under higher size limit", r2.Rows)
	}
}

func TestDeclarationStoreFailsClosedWithoutSecretMatcher(t *testing.T) {
	root := t.TempDir()
	testutil.FailErr(t, "write a.go", os.WriteFile(filepath.Join(root, "a.go"), []byte("DECL function Alpha\n"), 0o600))
	loadErr := errors.New("secret rules unavailable")
	mgr := NewManager(Host{
		DirPath:          func() (string, error) { return filepath.Join(t.TempDir(), "declarations-v2"), nil },
		SecretMatcherErr: loadErr,
	})
	t.Cleanup(func() { testutil.FailErr(t, "drain manager", mgr.Drain(context.Background())) })

	if _, err := mgr.Enumerate(t.Context(), "p1|r1", Query{
		ProjectID: "p1",
		RootID:    "r1",
		RootPath:  root,
		Extractor: &testVersionedExtractor{version: "v1"},
	}); !errors.Is(err, loadErr) {
		t.Fatalf("Enumerate err = %v, want %v", err, loadErr)
	}

	db, err := openDB(t.Context(), filepath.Join(t.TempDir(), "decl.db"))
	testutil.FailErr(t, "openDB", err)
	t.Cleanup(func() { _ = db.Close() })
	_, _, err = ensureParserVersion(t.Context(), db, "v1")
	testutil.FailErr(t, "ensureParserVersion", err)
	if _, _, err := applyUpdates(t.Context(), db, "v1", 1, []fileUpdate{{
		path:        "a.go",
		revisionKey: "rev-1",
		state:       DeclarationStateComplete,
		writeGen:    1,
	}}, nil, false, nil); !errors.Is(err, ErrSecretMatcherUnavailable) {
		t.Fatalf("applyUpdates(nil screen) err = %v, want ErrSecretMatcherUnavailable", err)
	}
}
