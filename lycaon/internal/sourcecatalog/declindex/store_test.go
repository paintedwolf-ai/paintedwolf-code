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

	"github.com/lycaon/lycaon/internal/enginepaths"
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
	return NewManager(Host{
		DirPath: func() (string, error) { return dir, nil },
	})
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

	store, err := mgr.StoreFor("p1|r1", "p1", "r1", rootDir)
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

	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	retireDone := make(chan struct{})
	go func() {
		mgr.ReleaseRoot(canceledCtx, rootDir)
		close(retireDone)
	}()

	testutil.WaitFor(t, "retirement waiting for active foreground reader", func() bool {
		store.dbMu.Lock()
		waiting := store.IsRetired() && store.isRetiring() && store.dbIdle != nil
		store.dbMu.Unlock()
		return waiting
	})
	if _, fenceErr := mgr.Enumerate(ctx, "p1|r1", Query{
		ProjectID: "p1", RootID: "r1", RootPath: rootDir, Extractor: extV2,
	}); !errors.Is(fenceErr, pagedview.ErrExpired) {
		releaseReader()
		t.Fatalf("expected pagedview.ErrExpired for concurrent same-key lookup during retirement, got %v", fenceErr)
	}
	if _, statErr := os.Stat(store.file); statErr != nil {
		releaseReader()
		t.Fatalf("expected DB file to remain present while foreground reader holds lease, statErr=%v", statErr)
	}
	releaseReader()
	<-retireDone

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

	store2, err := mgr.StoreFor("p1|r1", "p1", "r1", rootDir)
	testutil.FailErr(t, "StoreFor", err)
	_, _, releaseLease2, err := store2.acquireDB(ctx, "v2")
	testutil.FailErr(t, "acquire lease2", err)

	suspendDone := make(chan struct{})
	go func() {
		mgr.SuspendProject("p1")
		close(suspendDone)
	}()
	testutil.WaitFor(t, "suspend waiting on lease2", func() bool {
		store2.dbMu.Lock()
		waiting := store2.isRetiring() && store2.dbIdle != nil
		store2.dbMu.Unlock()
		return waiting
	})

	releaseDone := make(chan struct{})
	go func() {
		mgr.ReleaseRoot(ctx, rootDir)
		close(releaseDone)
	}()
	testutil.WaitFor(t, "release escalated retireUnlink", func() bool {
		store2.mu.Lock()
		escalated := store2.retireUnlink
		store2.mu.Unlock()
		return escalated
	})
	releaseLease2()
	<-suspendDone
	<-releaseDone
	if _, statErr := os.Stat(store2.file); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected DB file unlinked after suspend->release overlap, statErr=%v", statErr)
	}
}

func TestApplyUpdatesOlderGenerationCannotOverwriteNewer(t *testing.T) {
	ctx := context.Background()
	mgr := newTestManager(t)
	rootDir := t.TempDir()
	store, err := mgr.StoreFor("p1|r1", "p1", "r1", rootDir)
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
	}}, nil, false)
	testutil.FailErr(t, "publish gen2", err)

	_, published, err := applyUpdates(ctx, db, "test-v1", gen1, []fileUpdate{{
		path:        "race.go",
		revisionKey: "rev-1",
		state:       DeclarationStateComplete,
		writeGen:    gen1,
		rows: []DeclarationRow{{
			Name: "OldGen", FoldKey: "oldgen", Kind: "function", Path: "race.go", Line: 1, Ordinal: 0, RevisionKey: "rev-1",
		}},
	}}, nil, false)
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

func TestAdmissionAsksTheCallerEveryTimeAndThePolicyOnce(t *testing.T) {
	mgr := newTestManager(t)
	asked := map[string]int{}
	leaves := map[string]int{}
	admit := mgr.admission(Query{
		Boundary: func(dir string) string {
			asked[dir]++
			if dir == "vendor" {
				return "boundary"
			}
			return ""
		},
		Admits: func(rel string) bool { leaves[rel]++; return true },
		// "ok" is allowed once and then revoked; "denied" never is.
		AdmitsDir: func(dir string) bool { return dir != "denied" && leaves["ok/a.go"] == 0 },
	})
	paths := []string{"vendor/v.go", "denied/s.go", "ok/a.go", "ok/b.go"}
	for i, want := range []bool{false, false, true, false} {
		if got := admit.file(paths[i]); got != want {
			t.Fatalf("file(%s) = %t, want %t", paths[i], got, want)
		}
	}
	if len(leaves) != 1 {
		t.Fatalf("files below a denied directory reached the caller: %v", leaves)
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
	store, err := mgr.StoreFor("k", "p", "r", rootDir)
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
	_, published, err := applyUpdates(ctx, db, "test-v1", gen, updates, nil, true)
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
		store, err := mgr.StoreFor("k", "p", "r", t.TempDir())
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
	_, pub1, err := applyUpdates(ctx, db1, "test-v1", g1, []fileUpdate{makeUpdate("a.go", "rev-1", "OldSym", g1)}, nil, true)
	testutil.FailErr(t, "order1 gen1", err)
	if len(pub1) != 1 {
		t.Fatalf("order1 gen1 published = %d, want 1", len(pub1))
	}
	_, pub2, err := applyUpdates(ctx, db1, "test-v1", g2, []fileUpdate{makeUpdate("a.go", "rev-2", "NewSym", g2)}, nil, true)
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
	_, _, err = applyUpdates(ctx, db2, "test-v1", h2, []fileUpdate{makeUpdate("a.go", "rev-2", "NewSym", h2)}, nil, true)
	testutil.FailErr(t, "order2 gen2", err)
	_, pubOld, err := applyUpdates(ctx, db2, "test-v1", h1, []fileUpdate{makeUpdate("a.go", "rev-1", "OldSym", h1)}, nil, true)
	testutil.FailErr(t, "order2 gen1 rejected", err)
	if len(pubOld) != 0 {
		t.Fatalf("order2 older gen1 published = %v, want empty", pubOld)
	}
	rows2, _, _, err := queryPersisted(ctx, db2, Query{}, everyFile)
	testutil.FailErr(t, "order2 query", err)
	if len(rows2) != 1 || rows2[0].Name != "NewSym" {
		t.Fatalf("order2 rows = %+v, want single [NewSym]", rows2)
	}

	// Cancellation mid-transaction must roll back cleanly without leaving partial rows.
	store3, db3 := makeStore()
	cGen := store3.nextGeneration()
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	_, _, cancelErr := applyUpdates(cancelCtx, db3, "test-v1", cGen, []fileUpdate{makeUpdate("c.go", "rev-c", "CancelSym", cGen)}, nil, true)
	if cancelErr == nil {
		t.Fatal("expected error for canceled context")
	}
	rows3, _, _, err := queryPersisted(ctx, db3, Query{}, everyFile)
	testutil.FailErr(t, "cancel query", err)
	if len(rows3) != 0 {
		t.Fatalf("canceled scan left rows = %+v, want empty", rows3)
	}
}

func TestFinalizeResultReportsUncoveredOnConcurrentRemovalAndExtraDrafts(t *testing.T) {
	ctx := t.Context()
	rootDir := t.TempDir()
	testutil.FailErr(t, "write a.go", os.WriteFile(filepath.Join(rootDir, "a.go"), []byte("DECL Alpha\n"), 0o644))
	testutil.FailErr(t, "write b.go", os.WriteFile(filepath.Join(rootDir, "b.go"), []byte("DECL Beta\n"), 0o644))

	mgr := newTestManager(t)
	store, err := mgr.StoreFor("k-cov", "p", "r", rootDir)
	testutil.FailErr(t, "StoreFor", err)
	db, err := openDB(ctx, store.file)
	testutil.FailErr(t, "openDB", err)
	defer func() { _ = db.Close() }()
	_, _, err = ensureParserVersion(ctx, db, "v1")
	testutil.FailErr(t, "ensureParserVersion", err)

	// Publish only a.go; simulate b.go missing due to concurrent tombstone/removal.
	// Also pass two extra drafts outside admittedSet so len(draftPaths) cannot mask missing b.go.
	gen := store.nextGeneration()
	rev, _, err := applyUpdates(ctx, db, "v1", gen, []fileUpdate{{
		path:        "a.go",
		revisionKey: "rev-a",
		state:       DeclarationStateComplete,
		writeGen:    gen,
		rows: []DeclarationRow{{
			Name: "Alpha", FoldKey: "alpha", Kind: "function", Path: "a.go", Line: 1, Ordinal: 0, RevisionKey: "rev-a",
		}},
	}}, nil, false)
	testutil.FailErr(t, "publish a.go", err)

	admittedSet := map[string]struct{}{"a.go": {}, "b.go": {}}
	extraDrafts := map[string][]byte{
		"outside/d1.go": []byte("DECL D1\n"),
		"outside/d2.go": []byte("DECL D2\n"),
	}
	draftPaths := map[string]struct{}{
		"outside/d1.go": {},
		"outside/d2.go": {},
	}
	res, err := finalizeResult(
		ctx, db, store,
		Query{Extractor: &testVersionedExtractor{version: "v1"}},
		&testVersionedExtractor{version: "v1"},
		"v1", reconciled{revision: rev, scanned: 1}, 2, ".", extraDrafts, draftPaths, admittedSet,
		nil, false, mgr.admission(Query{}),
	)
	testutil.FailErr(t, "finalizeResult", err)
	if !res.Incomplete {
		t.Fatalf("expected Incomplete=true when b.go is missing from decl_files despite extra drafts outside admittedSet, got %+v", res)
	}
	foundUncovered := false
	for _, reason := range res.IncompleteReasons {
		if reason == "uncovered_file" {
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
	store, err := mgr.StoreFor("k-disjoint", "p", "r", rootDir)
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
	_, pub1, err := applyUpdates(ctx, db, "v1", g1, batch1, nil, true)
	testutil.FailErr(t, "batch1", err)
	if len(pub1) != 300 {
		t.Fatalf("batch1 published = %d, want 300", len(pub1))
	}

	// Concurrent higher-gen scan commits b2/f010.go before g1's Batch 2 arrives.
	_, _, err = applyUpdates(ctx, db, "v1", g2, []fileUpdate{makeUpd("b2/f010.go", "NewerG2Sym", g2)}, nil, true)
	testutil.FailErr(t, "g2 overlap", err)

	// Batch 2 (g1, fastInsert=true) spans disjoint paths PLUS overlapping b2/f010.go:
	// batchPathsDisjoint must detect the overlap inside tx and fall back to write_gen guards,
	// publishing the 299 disjoint paths without overwriting NewerG2Sym.
	batch2 := make([]fileUpdate, 300)
	for i := range batch2 {
		batch2[i] = makeUpd(fmt.Sprintf("b2/f%03d.go", i), fmt.Sprintf("B2OldSym%03d", i), g1)
	}
	_, pub2, err := applyUpdates(ctx, db, "v1", g1, batch2, nil, true)
	testutil.FailErr(t, "batch2 overlap", err)
	if len(pub2) != 299 {
		t.Fatalf("batch2 published = %d, want 299 (b2/f010.go guarded by g2)", len(pub2))
	}

	rows, _, _, err := queryPersisted(ctx, db, Query{Name: "NewerG2Sym"}, everyFile)
	testutil.FailErr(t, "query NewerG2Sym", err)
	if len(rows) != 1 || rows[0].Path != "b2/f010.go" {
		t.Fatalf("NewerG2Sym rows = %+v, want single row for b2/f010.go", rows)
	}
	staleRows, _, _, err := queryPersisted(ctx, db, Query{Name: "B2OldSym010"}, everyFile)
	testutil.FailErr(t, "query stale", err)
	if len(staleRows) != 0 {
		t.Fatalf("stale B2OldSym010 overwrote g2: %+v", staleRows)
	}
}

func TestScanBatchesPipelinedCancellationPreservesCompletedWork(t *testing.T) {
	rootDir := t.TempDir()
	const totalFiles = 20
	for i := range totalFiles {
		name := fmt.Sprintf("f%02d.go", i)
		testutil.FailErr(t, "write "+name, os.WriteFile(filepath.Join(rootDir, name), []byte(fmt.Sprintf("DECL function PipeSym%02d\n", i)), 0o644))
	}

	mgr := newTestManager(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var seen atomic.Int32
	ext := &testCancelExtractor{
		version: "v1",
		onExtract: func(path string) {
			if seen.Add(1) == 8 {
				cancel()
			}
		},
	}

	// MaxFilesPerBatch=4 with 20 files exercises the 1-deep pipelined path
	// (beforePublish == nil, !backgroundWarm, len(stale) > batchSize).
	_, err := mgr.Enumerate(ctx, "k-pipe-cancel", Query{
		ProjectID:        "p",
		RootID:           "r",
		RootPath:         rootDir,
		Extractor:        ext,
		MaxFilesPerBatch: 4,
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Enumerate err = %v, want context.Canceled", err)
	}

	// Follow-up Enumerate on a fresh context must reuse completed persisted files.
	res, err := mgr.Enumerate(t.Context(), "k-pipe-cancel", Query{
		ProjectID:        "p",
		RootID:           "r",
		RootPath:         rootDir,
		Extractor:        &testVersionedExtractor{version: "v1"},
		MaxFilesPerBatch: 4,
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
	mgr.Invalidate(func(storeRootPath string) bool {
		return filepath.Clean(storeRootPath) == filepath.Clean(roots[1])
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

	// ReleaseRoot on an evicted root (roots[2] has its DB closed) must still
	// unlink the database and every SQLite sidecar, including a rollback
	// journal left by a crash.
	s2, err := mgr.StoreFor("k-2", "p", "r-2", roots[2])
	testutil.FailErr(t, "store 2", err)
	s2File := s2.File()
	sidecars := enginepaths.SQLiteSidecarSuffixes()
	for _, suffix := range sidecars {
		testutil.FailErr(t, "plant sidecar", os.WriteFile(s2File+suffix, nil, 0o600))
	}
	mgr.ReleaseRoot(t.Context(), roots[2])
	for _, suffix := range append([]string{""}, sidecars...) {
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
		s, err := mgr.StoreFor(fmt.Sprintf("ov-%d", i), "p", fmt.Sprintf("r-%d", i), r)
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

	stored := persistedRows{osRoot: osRoot, opener: opener, stampOf: mgr.stampOf, floorOf: mgr.changeFloor, maxBytes: maxDeclarationFileBytes}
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
	if reason, valErr := validateRecheckedMetadata(openedStale, int64(len(origContent)), openedStale, diffSizeFInfo, mgr.stampOf); reason != "concurrent_modification" || valErr == nil {
		t.Fatalf("differing reopened size = (%q, %v), want (concurrent_modification, non-nil)", reason, valErr)
	}
	verified, pubErrs, pubReasons := recheckChunk(t.Context(), stored, []fileUpdate{staleUpdate, validUpdate}, mgr.admission(Query{}), 1)
	if len(verified) != 1 || verified[0].path != validRel || len(pubErrs) != 1 || pubErrs[0].Path != staleRel || len(pubReasons) != 1 || pubReasons[0] != "concurrent_modification" {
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
	if reason, valErr := validateRecheckedMetadata(openedStale, int64(len(origContent)), openedStale, diffStampFInfo, mgr.stampOf); reason != "concurrent_modification" || valErr == nil {
		t.Fatalf("differing reopened stamp = (%q, %v), want (concurrent_modification, non-nil)", reason, valErr)
	}
	verified2, pubErrs2, pubReasons2 := recheckChunk(t.Context(), stored, []fileUpdate{staleUpdate, validUpdate}, mgr.admission(Query{}), 1)
	if len(verified2) != 1 || verified2[0].path != validRel || len(pubErrs2) != 1 || pubErrs2[0].Path != staleRel || len(pubReasons2) != 1 || pubReasons2[0] != "concurrent_modification" {
		t.Fatalf("same-inode stamp edit recheck: verified=%+v errs=%+v reasons=%+v", verified2, pubErrs2, pubReasons2)
	}

	// 3. Exercise the real SQLite store with the mixed chunk: ValidDecl is published
	//    in decl_rows while the concurrently modified StaleDecl is excluded.
	db, err := openDB(t.Context(), filepath.Join(t.TempDir(), "decl.db"))
	testutil.FailErr(t, "openDB", err)
	t.Cleanup(func() { _ = db.Close() })
	_, _, err = ensureParserVersion(t.Context(), db, "v1")
	testutil.FailErr(t, "ensureParserVersion", err)
	_, _, err = applyUpdates(t.Context(), db, "v1", 1, verified2, nil, false)
	testutil.FailErr(t, "applyUpdates", err)
	var validCount, staleCount int
	testutil.FailErr(t, "count valid declarations", db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM decl_rows WHERE path = ? AND name = ?`, validRel, "ValidDecl").Scan(&validCount))
	testutil.FailErr(t, "count stale declarations", db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM decl_rows WHERE path = ?`, staleRel).Scan(&staleCount))
	if validCount != 1 || staleCount != 0 {
		t.Fatalf("decl_rows after mixed recheck publish: validCount=%d staleCount=%d, want 1 and 0", validCount, staleCount)
	}
}

type scriptedExtractor struct {
	base  *testVersionedExtractor
	calls func(relPath string)
	fail  func(relPath string) (DeclarationExtraction, bool)
}

func (e *scriptedExtractor) ParserVersion() string { return e.base.ParserVersion() }

func (e *scriptedExtractor) Provides(ctx context.Context, relPath string, content []byte) bool {
	return e.base.Provides(ctx, relPath, content)
}

func (e *scriptedExtractor) ExtractDeclarations(ctx context.Context, relPath string, content []byte) DeclarationExtraction {
	if e.calls != nil {
		e.calls(relPath)
	}
	if e.fail != nil {
		if res, handled := e.fail(relPath); handled {
			return res
		}
	}
	return e.base.ExtractDeclarations(ctx, relPath, content)
}

func TestTransientExtractorFailureRetriesUnderValidCoverage(t *testing.T) {
	root := t.TempDir()
	storeDir := t.TempDir()
	testutil.FailErr(t, "write healthy.go", os.WriteFile(filepath.Join(root, "healthy.go"), []byte("DECL function Healthy\n"), 0o600))
	testutil.FailErr(t, "write flaky.go", os.WriteFile(filepath.Join(root, "flaky.go"), []byte("DECL function Flaky\n"), 0o600))

	mgr := NewManager(Host{
		DirPath: func() (string, error) { return storeDir, nil },
	})
	t.Cleanup(func() { mgr.Clear(context.Background()) })

	var failFlaky atomic.Bool
	failFlaky.Store(true)
	var healthyCalls, flakyCalls atomic.Int32
	extractor := &scriptedExtractor{
		base: &testVersionedExtractor{version: "v1"},
		calls: func(relPath string) {
			switch relPath {
			case "healthy.go":
				healthyCalls.Add(1)
			case "flaky.go":
				flakyCalls.Add(1)
			}
		},
		fail: func(relPath string) (DeclarationExtraction, bool) {
			if relPath == "flaky.go" && failFlaky.Load() {
				return DeclarationExtraction{Supported: true, Err: errors.New("parser timeout")}, true
			}
			return DeclarationExtraction{}, false
		},
	}

	q := Query{
		ProjectID: "p1",
		RootID:    "r1",
		RootPath:  root,
		Scope:     Scope{HumanAudience: true, IncludeHidden: true},
		Extractor: extractor,
		WatchState: func(context.Context) WatchProof {
			return WatchProof{WatchRoot: root, WatchEpoch: 1, BootID: "boot-1", Epoch: 1, Opened: 1, Valid: true}
		},
	}

	first, err := mgr.Enumerate(t.Context(), "root-1", q)
	testutil.FailErr(t, "first enumerate", err)
	if !first.Incomplete || len(first.Errors) != 1 || first.Errors[0].Path != "flaky.go" || first.Errors[0].State != DeclarationStateError {
		t.Fatalf("first enumerate = incomplete:%v errs:%+v, want flaky.go error", first.Incomplete, first.Errors)
	}
	if len(first.Rows) != 1 || first.Rows[0].Name != "Healthy" {
		t.Fatalf("first enumerate Rows = %+v, want [Healthy]", first.Rows)
	}

	// Clear the transient parser failure without changing any file or watch proof.
	failFlaky.Store(false)
	second, err := mgr.Enumerate(t.Context(), "root-1", q)
	testutil.FailErr(t, "second enumerate", err)
	if second.TreeWalks != 0 || second.FilesScanned != 1 {
		t.Fatalf("second enumerate TreeWalks=%d FilesScanned=%d, want 0 and 1", second.TreeWalks, second.FilesScanned)
	}
	if second.Incomplete || len(second.Errors) != 0 || len(second.Rows) != 2 {
		t.Fatalf("second enumerate = incomplete:%v errs:%+v rows:%+v, want complete with 2 rows", second.Incomplete, second.Errors, second.Rows)
	}
	if healthyCalls.Load() != 1 || flakyCalls.Load() != 2 {
		t.Fatalf("extract calls after recovery = healthy:%d flaky:%d, want 1 and 2", healthyCalls.Load(), flakyCalls.Load())
	}

	// Third query hits the pure coverage fast path with zero reads.
	third, err := mgr.Enumerate(t.Context(), "root-1", q)
	testutil.FailErr(t, "third enumerate", err)
	if third.TreeWalks != 0 || third.FilesScanned != 0 || third.Incomplete || len(third.Rows) != 2 {
		t.Fatalf("third enumerate = walks:%d scanned:%d incomplete:%v rows:%d, want 0, 0, false, 2", third.TreeWalks, third.FilesScanned, third.Incomplete, len(third.Rows))
	}
	if healthyCalls.Load() != 1 || flakyCalls.Load() != 2 {
		t.Fatalf("extract calls after fast path = healthy:%d flaky:%d, want 1 and 2", healthyCalls.Load(), flakyCalls.Load())
	}
}

func TestPerpetualExtractorFailureDoesNotRereadHealthyFiles(t *testing.T) {
	root := t.TempDir()
	storeDir := t.TempDir()
	testutil.FailErr(t, "write healthy.go", os.WriteFile(filepath.Join(root, "healthy.go"), []byte("DECL function Healthy\n"), 0o600))
	testutil.FailErr(t, "write syntax.go", os.WriteFile(filepath.Join(root, "syntax.go"), []byte("SYNTAX_BROKEN\n"), 0o600))
	testutil.FailErr(t, "write failing.go", os.WriteFile(filepath.Join(root, "failing.go"), []byte("DECL function NeverParsed\n"), 0o600))

	mgr := NewManager(Host{
		DirPath: func() (string, error) { return storeDir, nil },
	})
	t.Cleanup(func() { mgr.Clear(context.Background()) })

	var healthyCalls, syntaxCalls, failingCalls atomic.Int32
	extractor := &scriptedExtractor{
		base: &testVersionedExtractor{version: "v1"},
		calls: func(relPath string) {
			switch relPath {
			case "healthy.go":
				healthyCalls.Add(1)
			case "syntax.go":
				syntaxCalls.Add(1)
			case "failing.go":
				failingCalls.Add(1)
			}
		},
		fail: func(relPath string) (DeclarationExtraction, bool) {
			switch relPath {
			case "syntax.go":
				return DeclarationExtraction{Supported: true, SyntaxError: true, Err: errors.New("unexpected token")}, true
			case "failing.go":
				return DeclarationExtraction{Supported: true, Err: errors.New("parser timeout")}, true
			default:
				return DeclarationExtraction{}, false
			}
		},
	}

	q := Query{
		ProjectID: "p1",
		RootID:    "r1",
		RootPath:  root,
		Scope:     Scope{HumanAudience: true, IncludeHidden: true},
		Extractor: extractor,
		WatchState: func(context.Context) WatchProof {
			return WatchProof{WatchRoot: root, WatchEpoch: 1, BootID: "boot-1", Epoch: 1, Opened: 1, Valid: true}
		},
	}

	r1, err := mgr.Enumerate(t.Context(), "root-1", q)
	testutil.FailErr(t, "first enumerate", err)
	if !r1.Incomplete || len(r1.Rows) != 1 || r1.Rows[0].Name != "Healthy" || len(r1.Errors) != 2 {
		t.Fatalf("first enumerate = incomplete:%v rows:%+v errs:%+v", r1.Incomplete, r1.Rows, r1.Errors)
	}

	for attempt := 2; attempt <= 3; attempt++ {
		r, err := mgr.Enumerate(t.Context(), "root-1", q)
		testutil.FailErr(t, fmt.Sprintf("enumerate attempt %d", attempt), err)
		if r.TreeWalks != 0 || r.FilesScanned != 1 {
			t.Fatalf("attempt %d TreeWalks=%d FilesScanned=%d, want 0 and 1", attempt, r.TreeWalks, r.FilesScanned)
		}
		if !r.Incomplete || len(r.Rows) != 1 || r.Rows[0].Name != "Healthy" || len(r.Errors) != 2 {
			t.Fatalf("attempt %d = incomplete:%v rows:%+v errs:%+v", attempt, r.Incomplete, r.Rows, r.Errors)
		}
		if healthyCalls.Load() != 1 {
			t.Fatalf("attempt %d healthyCalls = %d, want 1 (healthy file must not be re-read)", attempt, healthyCalls.Load())
		}
		if syntaxCalls.Load() != 1 {
			t.Fatalf("attempt %d syntaxCalls = %d, want 1 (syntax error is final and stays persisted)", attempt, syntaxCalls.Load())
		}
		if failingCalls.Load() != int32(attempt) {
			t.Fatalf("attempt %d failingCalls = %d, want %d", attempt, failingCalls.Load(), attempt)
		}
	}
}
