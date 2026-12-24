package declindex

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

type stubCleanIndex struct {
	instance uint64
	revision uint64
	files    []DiscoveredFile
}

func (s *stubCleanIndex) Instance() uint64 { return s.instance }
func (s *stubCleanIndex) Revision() uint64 { return s.revision }
func (s *stubCleanIndex) ValidateCoverage(ctx context.Context) (uint64, uint64, bool) {
	if ctx.Err() != nil {
		return 0, 0, false
	}
	return s.instance, s.revision, true
}
func (s *stubCleanIndex) DiscoverFiles(_ context.Context, _ string) ([]DiscoveredFile, error) {
	return append([]DiscoveredFile(nil), s.files...), nil
}
func (s *stubCleanIndex) Close() error { return nil }

func TestWarmSummaryLeaseBlocksParserSwitchAndRetirement(t *testing.T) {
	ctx := context.Background()
	mgr := newTestManager(t)
	rootDir := t.TempDir()
	aPath := filepath.Join(rootDir, "a.go")
	testutil.FailErr(t, "write a.go", os.WriteFile(aPath, []byte("DECL function Alpha\n"), 0o644))
	fi, err := os.Stat(aPath)
	testutil.FailErr(t, "stat a.go", err)

	openClean := func(context.Context) (CleanIndex, bool) {
		return &stubCleanIndex{
			instance: 1,
			revision: 1,
			files: []DiscoveredFile{{
				Path:            "a.go",
				RevisionKey:     CatalogMetaPrefix(fi.Size(), fi.ModTime()),
				CatalogMetaOnly: true,
				Size:            fi.Size(),
			}},
		}, true
	}

	extV1 := &testVersionedExtractor{version: "v1", suffix: "_V1"}
	scope := Scope{HumanAudience: true, IncludeHidden: true}

	// Warm-only summary before any declaration warm must miss without creating a DB.
	if _, ok, err := mgr.QueryWarmWithSummary(ctx, "p1|r1", Query{
		ProjectID: "p1", RootID: "r1", RootPath: rootDir, Scope: scope,
		Extractor: extV1, Prefix: "Alpha", OpenCleanIndex: openClean,
	}, true, true); err != nil || ok {
		t.Fatalf("cold warm-only summary = (ok=%t err=%v), want (false, nil)", ok, err)
	}

	_, err = mgr.Enumerate(ctx, "p1|r1", Query{
		ProjectID: "p1", RootID: "r1", RootPath: rootDir, Scope: scope,
		Extractor: extV1, OpenCleanIndex: openClean,
	})
	testutil.FailErr(t, "warm v1 declarations", err)

	res, ok, err := mgr.QueryWarmWithSummary(ctx, "p1|r1", Query{
		ProjectID: "p1", RootID: "r1", RootPath: rootDir, Scope: scope,
		Extractor: extV1, Prefix: "Alpha", OpenCleanIndex: openClean,
	}, true, true)
	testutil.FailErr(t, "pinned warm summary", err)
	if !ok || len(res.Rows) != 1 || res.Rows[0].Name != "Alpha_V1" {
		t.Fatalf("unexpected pinned summary: ok=%t rows=%+v", ok, res.Rows)
	}
	if !res.Revalidate(ctx) {
		res.Close()
		t.Fatal("expected Revalidate=true while lease held and store clean")
	}
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if res.Revalidate(canceledCtx) {
		res.Close()
		t.Fatal("expected Revalidate=false on canceled ctx")
	}

	store, err := mgr.StoreFor("p1|r1", "p1", "r1", rootDir)
	testutil.FailErr(t, "StoreFor", err)

	// Parser switch v1 -> v2 must wait until res.Close() releases the lease.
	extV2 := &testVersionedExtractor{version: "v2", suffix: "_V2"}
	v2Done := make(chan DeclarationResult, 1)
	v2ErrCh := make(chan error, 1)
	go func() {
		r, e := mgr.Enumerate(ctx, "p1|r1", Query{
			ProjectID: "p1", RootID: "r1", RootPath: rootDir, Scope: scope,
			Extractor: extV2, OpenCleanIndex: openClean,
		})
		v2ErrCh <- e
		v2Done <- r
	}()
	testutil.WaitFor(t, "v2 parser switch waiting on pinned summary lease", func() bool {
		store.dbMu.Lock()
		waiting := store.dbIdle != nil
		store.dbMu.Unlock()
		return waiting
	})
	if !res.Revalidate(ctx) {
		res.Close()
		t.Fatal("expected Revalidate=true while v2 switch is blocked by pinned lease")
	}
	res.Close()
	res.Close() // idempotent Close

	testutil.FailErr(t, "v2 after summary close", <-v2ErrCh)
	resV2 := <-v2Done
	if resV2.ParserVersion != "v2" || len(resV2.Rows) != 1 || resV2.Rows[0].Name != "Alpha_V2" {
		t.Fatalf("unexpected v2 result: %+v", resV2)
	}

	// Pin v2 summary and verify ReleaseRoot waits until Close before unlinking.
	res2, ok2, err := mgr.QueryWarmWithSummary(ctx, "p1|r1", Query{
		ProjectID: "p1", RootID: "r1", RootPath: rootDir, Scope: scope,
		Extractor: extV2, Prefix: "Alpha", OpenCleanIndex: openClean,
	}, true, true)
	testutil.FailErr(t, "pinned v2 warm summary", err)
	if !ok2 || len(res2.Rows) != 1 || res2.Rows[0].Name != "Alpha_V2" {
		t.Fatalf("unexpected pinned v2 summary: ok=%t rows=%+v", ok2, res2.Rows)
	}
	releaseDone := make(chan struct{})
	go func() {
		mgr.ReleaseRoot(ctx, rootDir)
		close(releaseDone)
	}()
	testutil.WaitFor(t, "ReleaseRoot waiting on pinned v2 summary lease", func() bool {
		store.dbMu.Lock()
		waiting := store.isRetiring() && store.dbIdle != nil
		store.dbMu.Unlock()
		return waiting
	})
	if res2.Revalidate(ctx) {
		res2.Close()
		t.Fatal("expected Revalidate=false once store is retired")
	}
	res2.Close()
	<-releaseDone
}

func TestWarmSummaryPersistedMismatchIsNonDestructive(t *testing.T) {
	ctx := context.Background()
	mgr := newTestManager(t)
	rootDir := t.TempDir()
	aPath := filepath.Join(rootDir, "a.go")
	testutil.FailErr(t, "write a.go", os.WriteFile(aPath, []byte("DECL function Alpha\n"), 0o644))
	fi, err := os.Stat(aPath)
	testutil.FailErr(t, "stat a.go", err)

	openClean := func(context.Context) (CleanIndex, bool) {
		return &stubCleanIndex{
			instance: 1,
			revision: 1,
			files: []DiscoveredFile{{
				Path:            "a.go",
				RevisionKey:     CatalogMetaPrefix(fi.Size(), fi.ModTime()),
				CatalogMetaOnly: true,
				Size:            fi.Size(),
			}},
		}, true
	}

	scope := Scope{HumanAudience: true, IncludeHidden: true}
	extV1 := &testVersionedExtractor{version: "v1", suffix: "_V1"}
	_, err = mgr.Enumerate(ctx, "p1|r1", Query{
		ProjectID: "p1", RootID: "r1", RootPath: rootDir, Scope: scope,
		Extractor: extV1, OpenCleanIndex: openClean,
	})
	testutil.FailErr(t, "warm persisted v1 store", err)

	// Close the pooled handle while leaving the persisted SQLite file on disk
	// so the next warm probe must reopen the persisted store from disk.
	store1, err := mgr.StoreFor("p1|r1", "p1", "r1", rootDir)
	testutil.FailErr(t, "store1", err)
	store1.drainAndCloseDB()

	// Mismatched parser warm probe on the reopened persisted store must return
	// (false, nil) without mutating or resetting the persisted v1 DB.
	extV2 := &testVersionedExtractor{version: "v2", suffix: "_V2"}
	if _, ok, err := mgr.QueryWarmWithSummary(ctx, "p1|r1", Query{
		ProjectID: "p1", RootID: "r1", RootPath: rootDir, Scope: scope,
		Extractor: extV2, Prefix: "Alpha", OpenCleanIndex: openClean,
	}, true, true); err != nil || ok {
		t.Fatalf("mismatched persisted warm probe = (ok=%t err=%v), want (false, nil)", ok, err)
	}

	store1.dbMu.Lock()
	leftOpen := store1.db != nil || store1.dbSwitching || store1.dbClosing || store1.dbUsers != 0
	store1.dbMu.Unlock()
	if leftOpen {
		t.Fatal("mismatched warm probe left pooled DB or transition flags active")
	}

	// Matching v1 warm probe must still succeed from the untouched persisted store.
	res, ok, err := mgr.QueryWarmWithSummary(ctx, "p1|r1", Query{
		ProjectID: "p1", RootID: "r1", RootPath: rootDir, Scope: scope,
		Extractor: extV1, Prefix: "Alpha", OpenCleanIndex: openClean,
	}, true, true)
	testutil.FailErr(t, "v1 warm probe after mismatched probe", err)
	if !ok || len(res.Rows) != 1 || res.Rows[0].Name != "Alpha_V1" {
		if res.Close != nil {
			res.Close()
		}
		t.Fatalf("unexpected v1 result after mismatched probe: ok=%t rows=%+v", ok, res.Rows)
	}
	res.Close()
}
