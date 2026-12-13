package sourcecatalog

import (
	"context"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/testutil"
)

func waitCatalogComplete(t *testing.T, cat *Catalog, projectID string, root Root) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		reader, status, err := cat.Trees.OpenIndex(t.Context(), projectID, root, 2*time.Second)
		testutil.FailErr(t, "open warm catalog", err)
		if reader != nil {
			testutil.FailErr(t, "close warm reader", reader.Close())
		}
		if status.State == StateReady && status.Complete && !status.Refreshing {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("catalog did not settle: %+v", status)
		}
	}
}

func queryWarmSummaryForTest(
	t *testing.T,
	cat *Catalog,
	root Root,
	ext DeclarationExtractor,
	admits func(string) bool,
	cacheKey string,
) (WarmDeclarationPrefixResult, bool) {
	t.Helper()
	allowAll := func(string) bool { return true }
	res, ok, err := cat.Trees.QueryWarmDeclarationsWithSummary(context.Background(), DeclarationQuery{
		ProjectID:      "p1",
		Root:           root,
		Scope:          FileScope{IncludeHidden: true},
		Extractor:      ext,
		Prefix:         "Search",
		Admits:         admits,
		AdmitsDir:      allowAll,
		AdmitsCacheKey: cacheKey,
	}, true, true)
	testutil.FailErr(t, "warm summary "+cacheKey, err)
	if ok {
		res.Close()
	}
	return res, ok
}

func TestWarmDeclarationSummaryCacheIsolationAndPostEditInvalidation(t *testing.T) {
	cat := newTestDeclCatalog(t)
	rootDir := t.TempDir()
	root := Root{ID: "r1", Path: rootDir}

	writeDeclFile(t, rootDir, "pkg/a.go", "DECL function SearchOne\nDECL function HelperA\n")
	writeDeclFile(t, rootDir, "pkg/b.go", "DECL function SearchTwo\nDECL function HelperB\n")

	repochangetest.Acquire(t)
	repochangetest.Watch(t, rootDir)
	waitCatalogComplete(t, cat, "p1", root)

	ext := &stubDeclExtractor{version: "test-v1"}
	warm, err := cat.Trees.EnumerateDeclarations(context.Background(), DeclarationQuery{
		ProjectID: "p1",
		Root:      root,
		Scope:     FileScope{IncludeHidden: true},
		Extractor: ext,
	})
	testutil.FailErr(t, "warm declarations", err)
	if warm.Incomplete || len(warm.Rows) != 4 {
		t.Fatalf("warm declarations = %+v, want complete with 4 rows", warm)
	}

	allowAll := func(string) bool { return true }
	denyB := func(rel string) bool { return rel != "pkg/b.go" }

	// 1. First warm summary populates the snapshot-keyed cache.
	res1, ok1 := queryWarmSummaryForTest(t, cat, root, ext, allowAll, "allow-all")
	if !ok1 || res1.TotalRows != 4 || len(res1.Rows) != 2 {
		t.Fatalf("allow-all summary = (ok=%t total=%d rows=%d), want (true, 4, 2)", ok1, res1.TotalRows, len(res1.Rows))
	}

	// 2. Changed admission on the identical unchanged snapshot must not reuse
	// the cached allow-all admission proof (distinct key or empty key).
	if _, ok := queryWarmSummaryForTest(t, cat, root, ext, denyB, "deny-b"); ok {
		t.Fatalf("expected warm summary to decline when Admits denies pkg/b.go (distinct key)")
	}
	if _, ok := queryWarmSummaryForTest(t, cat, root, ext, denyB, ""); ok {
		t.Fatalf("expected warm summary to decline when Admits denies pkg/b.go (empty key)")
	}

	// 3. Repeated allow-all query on the unchanged snapshot matches exactly.
	res2, ok2 := queryWarmSummaryForTest(t, cat, root, ext, allowAll, "allow-all")
	if !ok2 || res2.TotalRows != res1.TotalRows || res2.LogicalBytes != res1.LogicalBytes {
		t.Fatalf("repeat summary mismatch: got (ok=%t %d,%d) want (true %d,%d)", ok2, res2.TotalRows, res2.LogicalBytes, res1.TotalRows, res1.LogicalBytes)
	}

	// 4. Edit pkg/a.go, invalidate, verify stale cache rejection, then let the
	// OS watcher observe the edit and settle the catalog before rewarming so
	// delayed FSEvents delivery cannot bump RepoEpoch after rewarm.
	beforeEditEpoch := repochange.CurrentEpoch(rootDir)
	writeDeclFile(t, rootDir, "pkg/a.go", "DECL function SearchOne\nDECL function SearchThreeAdded\nDECL function HelperA\n")
	cat.InvalidateRoot(rootDir, "pkg/a.go")

	if _, ok := queryWarmSummaryForTest(t, cat, root, ext, allowAll, "allow-all"); ok {
		t.Fatalf("expected stale summary cache to be rejected after edit/invalidation")
	}

	testutil.WaitFor(t, "watcher observed pkg/a.go edit", func() bool {
		return repochange.CurrentEpoch(rootDir).Value > beforeEditEpoch.Value
	})
	waitCatalogComplete(t, cat, "p1", root)
	rewarm, err := cat.Trees.EnumerateDeclarations(context.Background(), DeclarationQuery{
		ProjectID: "p1",
		Root:      root,
		Scope:     FileScope{IncludeHidden: true},
		Extractor: ext,
	})
	testutil.FailErr(t, "rewarm declarations after edit", err)
	if rewarm.Incomplete || len(rewarm.Rows) != 5 {
		t.Fatalf("rewarm declarations = %+v, want complete with 5 rows", rewarm)
	}

	resAfter1, okAfter1 := queryWarmSummaryForTest(t, cat, root, ext, allowAll, "allow-all")
	if !okAfter1 || resAfter1.TotalRows != 5 || len(resAfter1.Rows) != 3 || resAfter1.LogicalBytes <= res1.LogicalBytes {
		t.Fatalf("post-edit summary #1 = (ok=%t total=%d rows=%d bytes=%d), want (true, 5, 3, >%d)",
			okAfter1, resAfter1.TotalRows, len(resAfter1.Rows), resAfter1.LogicalBytes, res1.LogicalBytes)
	}

	resAfter2, okAfter2 := queryWarmSummaryForTest(t, cat, root, ext, allowAll, "allow-all")
	if !okAfter2 || resAfter2.TotalRows != resAfter1.TotalRows || resAfter2.LogicalBytes != resAfter1.LogicalBytes || len(resAfter2.Rows) != 3 {
		t.Fatalf("post-edit summary #2 mismatch: got (ok=%t %d,%d,%d) want (true %d,%d,3)",
			okAfter2, resAfter2.TotalRows, resAfter2.LogicalBytes, len(resAfter2.Rows), resAfter1.TotalRows, resAfter1.LogicalBytes)
	}
}

func TestWarmDeclarationSummaryLeaseBlocksParserSwitchAndRetirement(t *testing.T) {
	ctx := context.Background()
	cat := newTestDeclCatalog(t)
	rootDir := t.TempDir()
	root := Root{ID: "r1", Path: rootDir}
	writeDeclFile(t, rootDir, "a.go", "DECL function Alpha\n")

	repochangetest.Acquire(t)
	repochangetest.Watch(t, rootDir)
	testutil.WaitFor(t, "catalog ready", func() bool {
		r, st, err := cat.Trees.OpenIndex(ctx, "p1", root, 2*time.Second)
		if r != nil {
			_ = r.Close()
		}
		return err == nil && st.State == StateReady && st.Complete && !st.Refreshing
	})

	extV1 := &versionedDeclExtractor{version: "v1", suffix: "_V1"}
	// Warm-only summary before any declaration warm must miss without creating a DB.
	if _, ok, err := cat.Trees.QueryWarmDeclarationsWithSummary(ctx, DeclarationQuery{
		ProjectID: "p1", Root: root, Extractor: extV1, Prefix: "Alpha",
		Scope: FileScope{Audience: HumanAudience, IncludeHidden: true},
	}, true, true); err != nil || ok {
		t.Fatalf("cold warm-only summary = (ok=%t err=%v), want (false, nil)", ok, err)
	}

	_, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p1", Root: root, Extractor: extV1,
		Scope: FileScope{Audience: HumanAudience, IncludeHidden: true},
	})
	testutil.FailErr(t, "warm v1 declarations", err)

	// Acquire pinned summary result (holds pooled DB lease until Close).
	res, ok, err := cat.Trees.QueryWarmDeclarationsWithSummary(ctx, DeclarationQuery{
		ProjectID: "p1", Root: root, Extractor: extV1, Prefix: "Alpha",
		Scope: FileScope{Audience: HumanAudience, IncludeHidden: true},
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

	store, err := cat.Trees.declarationStoreFor("p1", root)
	testutil.FailErr(t, "declarationStoreFor", err)

	// Parser switch v1 -> v2 must wait until res.Close() releases the lease.
	extV2 := &versionedDeclExtractor{version: "v2", suffix: "_V2"}
	v2Done := make(chan DeclarationResult, 1)
	v2ErrCh := make(chan error, 1)
	go func() {
		r, e := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
			ProjectID: "p1", Root: root, Extractor: extV2,
			Scope: FileScope{Audience: HumanAudience, IncludeHidden: true},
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

	// Pin v2 summary and verify ReleaseTreeRoot waits until Close before unlinking.
	res2, ok2, err := cat.Trees.QueryWarmDeclarationsWithSummary(ctx, DeclarationQuery{
		ProjectID: "p1", Root: root, Extractor: extV2, Prefix: "Alpha",
		Scope: FileScope{Audience: HumanAudience, IncludeHidden: true},
	}, true, true)
	testutil.FailErr(t, "pinned v2 warm summary", err)
	if !ok2 || len(res2.Rows) != 1 || res2.Rows[0].Name != "Alpha_V2" {
		t.Fatalf("unexpected pinned v2 summary: ok=%t rows=%+v", ok2, res2.Rows)
	}
	releaseDone := make(chan error, 1)
	go func() {
		releaseDone <- cat.Trees.ReleaseTreeRoot(ctx, rootDir)
	}()
	testutil.WaitFor(t, "ReleaseTreeRoot waiting on pinned v2 summary lease", func() bool {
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
	testutil.FailErr(t, "join ReleaseTreeRoot after summary close", <-releaseDone)
}

func TestWarmDeclarationSummaryPersistedMismatchIsNonDestructive(t *testing.T) {
	ctx := context.Background()
	treeDir := t.TempDir()
	rootDir := t.TempDir()
	root := Root{ID: "r1", Path: rootDir}
	writeDeclFile(t, rootDir, "a.go", "DECL function Alpha\n")

	repochangetest.Acquire(t)
	repochangetest.Watch(t, rootDir)

	cat1 := New()
	cat1.Trees.treeDir = treeDir
	t.Cleanup(func() { _ = cat1.Drain(context.Background()) })

	testutil.WaitFor(t, "cat1 ready", func() bool {
		r, st, err := cat1.Trees.OpenIndex(ctx, "p1", root, 2*time.Second)
		if r != nil {
			_ = r.Close()
		}
		return err == nil && st.State == StateReady && st.Complete && !st.Refreshing
	})

	extV1 := &versionedDeclExtractor{version: "v1", suffix: "_V1"}
	_, err := cat1.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p1", Root: root, Extractor: extV1,
		Scope: FileScope{Audience: HumanAudience, IncludeHidden: true},
	})
	testutil.FailErr(t, "warm persisted v1 store", err)

	// Close the pooled handle while leaving the persisted SQLite file on disk
	// so the next warm probe must reopen the persisted store from disk.
	store1, err := cat1.Trees.declarationStoreFor("p1", root)
	testutil.FailErr(t, "store1", err)
	store1.drainAndCloseDB()

	// Mismatched parser warm probe on the reopened persisted store must return
	// (false, nil) without mutating or resetting the persisted v1 DB.
	extV2 := &versionedDeclExtractor{version: "v2", suffix: "_V2"}
	if _, ok, err := cat1.Trees.QueryWarmDeclarationsWithSummary(ctx, DeclarationQuery{
		ProjectID: "p1", Root: root, Extractor: extV2, Prefix: "Alpha",
		Scope: FileScope{Audience: HumanAudience, IncludeHidden: true},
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
	res, ok, err := cat1.Trees.QueryWarmDeclarationsWithSummary(ctx, DeclarationQuery{
		ProjectID: "p1", Root: root, Extractor: extV1, Prefix: "Alpha",
		Scope: FileScope{Audience: HumanAudience, IncludeHidden: true},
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
