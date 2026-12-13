package declindex

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/pagedview"
	"github.com/lycaon/lycaon/internal/testutil"
)

type testVersionedExtractor struct {
	version string
	suffix  string
}

func (e *testVersionedExtractor) ParserVersion() string { return e.version }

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
		verifiedSeq: 2,
		writeGen:    gen2,
		rows: []DeclarationRow{{
			Name: "NewGen", FoldKey: "newgen", Kind: "function", Path: "race.go", Line: 1, Ordinal: 0, RevisionKey: "rev-2",
		}},
	}}, nil)
	testutil.FailErr(t, "publish gen2", err)

	_, published, err := applyUpdates(ctx, db, "test-v1", gen1, []fileUpdate{{
		path:        "race.go",
		revisionKey: "rev-1",
		state:       DeclarationStateComplete,
		verifiedSeq: 1,
		writeGen:    gen1,
		rows: []DeclarationRow{{
			Name: "OldGen", FoldKey: "oldgen", Kind: "function", Path: "race.go", Line: 1, Ordinal: 0, RevisionKey: "rev-1",
		}},
	}}, nil)
	testutil.FailErr(t, "publish gen1", err)
	if len(published) != 0 {
		t.Fatalf("older scan gen=%d should not have published over gen=%d, published=%v", gen1, gen2, published)
	}

	rows, _, err := queryPersisted(ctx, db, Query{}, nil, ".", nil)
	testutil.FailErr(t, "query after race", err)
	if len(rows) != 1 || rows[0].Name != "NewGen" {
		t.Fatalf("rows = %+v, want [NewGen] preserved against older scan", rows)
	}
}

func TestCallerAdmitsFileBoundaryCacheOrderingAndSiblingRevocation(t *testing.T) {
	scope := Scope{HumanAudience: true, IncludeHidden: true}
	boundaryCache := make(map[string]bool)

	// 1. Denied ancestor must never expose child paths to Admits.
	exposed := false
	gotCached := callerAdmitsFileWithBoundaryCache(
		"denied_dir/secret.go", scope, nil,
		func(rel string) bool {
			exposed = true
			return true
		},
		func(dir string) bool { return dir != "denied_dir" },
		nil,
		boundaryCache,
	)
	if gotCached || exposed {
		t.Fatalf("denied ancestor exposed child to Admits: gotCached=%v exposed=%v", gotCached, exposed)
	}

	// 2. Stateful AdmitsDir revoking between siblings must match uncached behavior.
	okDirChecksCached := 0
	okDirChecksUncached := 0
	for _, rel := range []string{"ok_dir/a.go", "ok_dir/b.go", "ok_dir/c.go"} {
		cRes := callerAdmitsFileWithBoundaryCache(rel, scope, nil,
			func(string) bool { return true },
			func(dir string) bool {
				if dir == "ok_dir" {
					okDirChecksCached++
					return okDirChecksCached <= 1
				}
				return true
			},
			nil,
			boundaryCache,
		)
		uRes := callerAdmitsFile(rel, scope, nil,
			func(string) bool { return true },
			func(dir string) bool {
				if dir == "ok_dir" {
					okDirChecksUncached++
					return okDirChecksUncached <= 1
				}
				return true
			},
			nil,
		)
		if cRes != uRes {
			t.Fatalf("sibling %s mismatch: cached=%v uncached=%v", rel, cRes, uRes)
		}
	}
}
