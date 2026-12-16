package sourcecatalog

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/sourcecatalog/declindex"
	"github.com/lycaon/lycaon/internal/testutil"
)

func waitCatalogComplete(t *testing.T, cat *Catalog, projectID string, root Root) {
	t.Helper()
	var last TreeStatus
	testutil.WaitFor(t, "ready and complete declaration catalog", func() bool {
		reader, status, err := cat.Trees.OpenIndex(t.Context(), projectID, root, 0)
		if status != last {
			t.Logf("warm catalog state: %+v", status)
			last = status
		}
		testutil.FailErr(t, "open warm catalog", err)
		if reader != nil {
			testutil.FailErr(t, "close warm reader", reader.Close())
		}
		if status.State == StateFailed || (!status.Refreshing && status.Error != "") {
			t.Fatalf("warm catalog failed: %+v", status)
		}
		return status.State == StateReady && status.Complete && !status.Refreshing
	})
}

func queryWarmSummaryForTest(
	t *testing.T,
	cat *Catalog,
	root Root,
	ext declindex.DeclarationExtractor,
	admits func(string) bool,
	cacheKey string,
) (declindex.WarmDeclarationPrefixResult, bool) {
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
