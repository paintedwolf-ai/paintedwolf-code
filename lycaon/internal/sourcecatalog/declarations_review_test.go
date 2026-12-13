package sourcecatalog

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/pagedview"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestDeclarationsAlternatingHumanAgentScopesNeverTombstone(t *testing.T) {
	cat := newTestDeclCatalog(t)
	rootDir := t.TempDir()
	root := Root{ID: "r1", Path: rootDir}
	ext := &stubDeclExtractor{version: "test-v1"}
	ctx := context.Background()

	writeDeclFile(t, rootDir, "pub.go", "DECL function PublicSym\n")
	writeDeclFile(t, rootDir, ".hidden.go", "DECL function HiddenSym\n")
	writeDeclFile(t, rootDir, ".paintedwolf/meta.go", "DECL function MetaSym\n")

	humanScope := FileScope{Audience: HumanAudience, IncludeHidden: true}
	agentScope := FileScope{Audience: AgentAudience, IncludeHidden: false}

	// 1. Human+hidden scan populates all 3 files in the shared store.
	h1, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p1", Root: root, Scope: humanScope, Extractor: ext,
	})
	testutil.FailErr(t, "human scan 1", err)
	if h1.Incomplete || len(h1.Rows) != 3 {
		t.Fatalf("human scan 1 = %d rows incomplete=%v, want 3 complete", len(h1.Rows), h1.Incomplete)
	}

	// 2. Agent visible scan must return ONLY pub.go and NEVER tombstone hidden/meta files.
	a1, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p1", Root: root, Scope: agentScope, Extractor: ext,
	})
	testutil.FailErr(t, "agent scan", err)
	if a1.Incomplete || len(a1.Rows) != 1 || a1.Rows[0].Name != "PublicSym" {
		t.Fatalf("agent scan = %+v, want only PublicSym", a1.Rows)
	}

	// 3. Subsequent human+hidden scan must still find all 3 files with ZERO re-scans
	// (proving agent scope did not tombstone hidden/meta rows).
	callsBefore := ext.calls.Load()
	h2, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p1", Root: root, Scope: humanScope, Extractor: ext,
	})
	testutil.FailErr(t, "human scan 2", err)
	if h2.Incomplete || len(h2.Rows) != 3 || h2.FilesScanned != 0 || ext.calls.Load() != callsBefore {
		t.Fatalf("human scan 2 = rows=%d scanned=%d callsDelta=%d, want 3 rows with 0 re-scans",
			len(h2.Rows), h2.FilesScanned, ext.calls.Load()-callsBefore)
	}
}

func TestDeclarationsPermissionLossAndRecoveryPreservesCoverage(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("POSIX chmod 0000 permission test requires non-root unix")
	}
	cat := newTestDeclCatalog(t)
	rootDir := t.TempDir()
	root := Root{ID: "r1", Path: rootDir}
	ext := &stubDeclExtractor{version: "test-v1"}
	ctx := context.Background()

	writeDeclFile(t, rootDir, "a.go", "DECL function Alpha\n")
	writeDeclFile(t, rootDir, "locked/b.go", "DECL function Beta\n")

	initial, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p1", Root: root, Extractor: ext,
	})
	testutil.FailErr(t, "initial", err)
	if initial.Incomplete || len(initial.Rows) != 2 {
		t.Fatalf("initial = %+v, want 2 complete", initial)
	}

	lockedDir := filepath.Join(rootDir, "locked")
	testutil.FailErr(t, "chmod 0000 locked", os.Chmod(lockedDir, 0o000))
	t.Cleanup(func() { _ = os.Chmod(lockedDir, 0o755) })

	// With locked/ unreadable, enumeration MUST report Incomplete + permission_denied
	// and MUST NOT silently drop or tombstone locked/b.go as deleted.
	degraded, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p1", Root: root, Extractor: ext,
	})
	testutil.FailErr(t, "degraded", err)
	if !degraded.Incomplete || !slices.Contains(degraded.IncompleteReasons, "permission_denied") || len(degraded.Errors) == 0 {
		t.Fatalf("expected incomplete permission_denied, got incomplete=%v reasons=%v errors=%+v",
			degraded.Incomplete, degraded.IncompleteReasons, degraded.Errors)
	}

	// Restore permissions: coverage recovers cleanly and locked/b.go is still intact.
	testutil.FailErr(t, "chmod 0755 locked", os.Chmod(lockedDir, 0o755))
	recovered, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p1", Root: root, Extractor: ext,
	})
	testutil.FailErr(t, "recovered", err)
	if recovered.Incomplete || len(recovered.Rows) != 2 {
		t.Fatalf("recovered = %+v, want 2 complete rows", recovered)
	}
}

func TestDeclarationsWarmSelectiveLookupAvoidsWholeTreeWalk(t *testing.T) {
	cat, root, startWatch := newTestCatalogWithWatch(t, "r1")
	writeDeclFile(t, root.Path, "a.go", "DECL function Alpha\nDECL function AlphaTwo\n")
	writeDeclFile(t, root.Path, "sub/b.go", "DECL function Beta\n")
	startWatch()

	ctx := context.Background()
	// Warm the path index until it has a clean, watched, complete generation.
	var reader *IndexReader
	testutil.WaitFor(t, "clean watched index", func() bool {
		r, _, err := cat.Trees.OpenIndex(ctx, "p1", root, 2*time.Second)
		if err != nil || r == nil {
			return false
		}
		proof, frontier, pErr := r.ValidateScopeCoverage(ctx, ".")
		if pErr == nil && proof.Clean() && len(frontier) == 0 {
			reader = r
			return true
		}
		_ = r.Close()
		return false
	})
	defer func() { _ = reader.Close() }()

	ext := &stubDeclExtractor{version: "test-v1"}
	// Cold declaration sync uses the pinned clean catalog (0 tree walks!).
	cold, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p1", Root: root, Extractor: ext,
	})
	testutil.FailErr(t, "cold catalog-backed scan", err)
	if cold.Incomplete || cold.TreeWalks != 0 || cold.FilesScanned != 2 {
		t.Fatalf("cold = incomplete=%v walks=%d scanned=%d, want 0 walks, 2 scanned",
			cold.Incomplete, cold.TreeWalks, cold.FilesScanned)
	}

	// Warm selective exact & prefix lookups take the zero-walk, zero-open fast path!
	callsBefore := ext.calls.Load()
	warmExact, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p1", Root: root, Name: "Alpha", Extractor: ext,
	})
	testutil.FailErr(t, "warm exact", err)
	if warmExact.Incomplete || warmExact.TreeWalks != 0 || warmExact.FilesScanned != 0 || ext.calls.Load() != callsBefore {
		t.Fatalf("warm exact = incomplete=%v walks=%d scanned=%d callsDelta=%d",
			warmExact.Incomplete, warmExact.TreeWalks, warmExact.FilesScanned, ext.calls.Load()-callsBefore)
	}
	if len(warmExact.Rows) != 1 || warmExact.Rows[0].Name != "Alpha" {
		t.Fatalf("warm exact rows = %+v, want [Alpha]", warmExact.Rows)
	}
}

func TestDeclarationsSymlinkReplacementBeforePublishRefused(t *testing.T) {
	cat := newTestDeclCatalog(t)
	rootDir := t.TempDir()
	outsideDir := t.TempDir()
	root := Root{ID: "r1", Path: rootDir}
	ext := &stubDeclExtractor{version: "test-v1"}
	ctx := context.Background()

	writeDeclFile(t, rootDir, "swap.go", "DECL function RealSym\n")
	outsideFile := filepath.Join(outsideDir, "outside.go")
	testutil.FailErr(t, "write outside", os.WriteFile(outsideFile, []byte("DECL function EscapedSym\n"), 0o644))

	store, err := cat.Trees.declarationStoreFor("p1", root)
	testutil.FailErr(t, "store", err)
	var swapped atomic.Bool
	store.beforePublish = func(paths []string) {
		if swapped.CompareAndSwap(false, true) {
			swapPath := filepath.Join(rootDir, "swap.go")
			_ = os.Remove(swapPath)
			_ = os.Symlink(outsideFile, swapPath)
		}
	}

	res, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p1", Root: root, Extractor: ext,
	})
	testutil.FailErr(t, "enumerate with symlink swap", err)
	if !res.Incomplete || !slices.Contains(res.IncompleteReasons, "symlink_or_nonregular") {
		t.Fatalf("expected symlink_or_nonregular incomplete, got incomplete=%v reasons=%v", res.Incomplete, res.IncompleteReasons)
	}
	if len(res.Rows) != 0 {
		t.Fatalf("expected 0 published rows after symlink swap, got %+v", res.Rows)
	}
}

func TestDeclarationsOversizedAndGrowthPastCeilingNotCertifiedEmpty(t *testing.T) {
	cat := newTestDeclCatalog(t)
	rootDir := t.TempDir()
	root := Root{ID: "r1", Path: rootDir}
	ext := &stubDeclExtractor{version: "test-v1"}
	ctx := context.Background()

	// File exceeding MaxFileBytes must record oversized (NOT empty) and mark Incomplete.
	writeDeclFile(t, rootDir, "big.go", "DECL function BigSym\n"+strings.Repeat("// padding line\n", 10))
	res, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID:    "p1",
		Root:         root,
		Extractor:    ext,
		MaxFileBytes: 64,
	})
	testutil.FailErr(t, "oversized enumerate", err)
	if !res.Incomplete || !slices.Contains(res.IncompleteReasons, "file_oversized") || res.FilesErrored != 1 {
		t.Fatalf("expected file_oversized incomplete, got incomplete=%v reasons=%v errored=%d",
			res.Incomplete, res.IncompleteReasons, res.FilesErrored)
	}
	if len(res.Rows) != 0 {
		t.Fatalf("oversized file should not certify rows, got %+v", res.Rows)
	}

	// File growing between read and publication must be rejected at pre-publish recheck.
	testutil.FailErr(t, "remove big.go", os.Remove(filepath.Join(rootDir, "big.go")))
	writeDeclFile(t, rootDir, "grow.go", "DECL function Small\n")
	store, err := cat.Trees.declarationStoreFor("p1", root)
	testutil.FailErr(t, "store", err)
	var grew atomic.Bool
	store.beforePublish = func(paths []string) {
		if grew.CompareAndSwap(false, true) {
			_ = os.WriteFile(filepath.Join(rootDir, "grow.go"), []byte("DECL function Small\n"+strings.Repeat("x", 128)), 0o644)
		}
	}
	res2, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID:    "p1",
		Root:         root,
		Extractor:    ext,
		MaxFileBytes: 64,
	})
	testutil.FailErr(t, "growth enumerate", err)
	if !res2.Incomplete || !slices.Contains(res2.IncompleteReasons, "concurrent_modification") {
		t.Fatalf("expected concurrent_modification after growth, got incomplete=%v reasons=%v",
			res2.Incomplete, res2.IncompleteReasons)
	}
}

func TestDeclarationsRootDetachBeforePublishAbortsPublication(t *testing.T) {
	cat := newTestDeclCatalog(t)
	rootDir := t.TempDir()
	root := Root{ID: "r1", Path: rootDir}
	ext := &stubDeclExtractor{version: "test-v1"}
	ctx := context.Background()

	writeDeclFile(t, rootDir, "detach.go", "DECL function DetachedSym\n")
	store, err := cat.Trees.declarationStoreFor("p1", root)
	testutil.FailErr(t, "store", err)
	store.beforePublish = func(paths []string) {
		_ = cat.Trees.ReleaseTreeRoot(context.Background(), rootDir)
	}

	_, err = cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p1", Root: root, Extractor: ext,
	})
	if !errors.Is(err, pagedview.ErrExpired) {
		t.Fatalf("err = %v, want pagedview.ErrExpired after root detach", err)
	}
}

func TestDeclarationsRevokedAccessBeforePublishRefused(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("POSIX chmod 0000 permission test requires non-root unix")
	}
	cat := newTestDeclCatalog(t)
	rootDir := t.TempDir()
	root := Root{ID: "r1", Path: rootDir}
	ext := &stubDeclExtractor{version: "test-v1"}
	ctx := context.Background()

	writeDeclFile(t, rootDir, "secret.go", "DECL function SecretSym\n")
	secretPath := filepath.Join(rootDir, "secret.go")
	t.Cleanup(func() { _ = os.Chmod(secretPath, 0o644) })

	store, err := cat.Trees.declarationStoreFor("p1", root)
	testutil.FailErr(t, "store", err)
	var revoked atomic.Bool
	store.beforePublish = func(paths []string) {
		if revoked.CompareAndSwap(false, true) {
			_ = os.Chmod(secretPath, 0o000)
		}
	}

	res, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p1", Root: root, Extractor: ext,
	})
	testutil.FailErr(t, "enumerate with revoked access", err)
	if !res.Incomplete || !slices.Contains(res.IncompleteReasons, "permission_denied") || len(res.Rows) != 0 {
		t.Fatalf("expected permission_denied with 0 rows, got incomplete=%v reasons=%v rows=%+v",
			res.Incomplete, res.IncompleteReasons, res.Rows)
	}
}

func TestDeclarationsSameSizePreservedMtimeReplacementDetected(t *testing.T) {
	cat := newTestDeclCatalog(t)
	rootDir := t.TempDir()
	root := Root{ID: "r1", Path: rootDir}
	ext := &stubDeclExtractor{version: "test-v1"}
	ctx := context.Background()

	target := filepath.Join(rootDir, "same.go")
	writeDeclFile(t, rootDir, "same.go", "DECL function AAAA\n")
	origInfo, err := os.Stat(target)
	testutil.FailErr(t, "stat orig", err)
	origMod := origInfo.ModTime()

	r1, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{ProjectID: "p1", Root: root, Extractor: ext})
	testutil.FailErr(t, "initial", err)
	if len(r1.Rows) != 1 || r1.Rows[0].Name != "AAAA" {
		t.Fatalf("initial rows = %+v, want [AAAA]", r1.Rows)
	}

	// 1. In-place same-size overwrite with preserved mtime (ctime advances on POSIX).
	time.Sleep(15 * time.Millisecond)
	testutil.FailErr(t, "overwrite same size", os.WriteFile(target, []byte("DECL function BBBB\n"), 0o644))
	testutil.FailErr(t, "preserve mtime", os.Chtimes(target, origMod, origMod))

	r2, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{ProjectID: "p1", Root: root, Extractor: ext})
	testutil.FailErr(t, "after in-place same-size", err)
	if len(r2.Rows) != 1 || r2.Rows[0].Name != "BBBB" {
		t.Fatalf("after in-place replacement rows = %+v, want [BBBB]", r2.Rows)
	}

	// 2. Atomic rename replacement with same size and preserved mtime.
	time.Sleep(15 * time.Millisecond)
	tmp := filepath.Join(rootDir, ".tmp_same")
	testutil.FailErr(t, "write tmp", os.WriteFile(tmp, []byte("DECL function CCCC\n"), 0o644))
	testutil.FailErr(t, "chtimes tmp", os.Chtimes(tmp, origMod, origMod))
	testutil.FailErr(t, "rename tmp", os.Rename(tmp, target))

	r3, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{ProjectID: "p1", Root: root, Extractor: ext})
	testutil.FailErr(t, "after rename same-size", err)
	if len(r3.Rows) != 1 || r3.Rows[0].Name != "CCCC" {
		t.Fatalf("after rename replacement rows = %+v, want [CCCC]", r3.Rows)
	}
}

func TestDeclarationsCancellationAfterInvalidationPreservesDirtyState(t *testing.T) {
	cat := newTestDeclCatalog(t)
	rootDir := t.TempDir()
	root := Root{ID: "r1", Path: rootDir}
	ext := &stubDeclExtractor{version: "test-v1"}
	ctx := context.Background()

	writeDeclFile(t, rootDir, "f1.go", "DECL function F1\n")
	writeDeclFile(t, rootDir, "f2.go", "DECL function F2\n")

	_, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{ProjectID: "p1", Root: root, Extractor: ext})
	testutil.FailErr(t, "initial warm", err)

	// Explicitly invalidate both paths.
	cat.InvalidateRoot(rootDir, "f1.go", "f2.go")

	// Start a scan that cancels before scanning anything.
	cancelCtx, cancel := context.WithCancel(ctx)
	cancelExt := &stubDeclExtractor{
		version: "test-v1",
		extract: func(c context.Context, relPath string, content []byte) DeclarationExtraction {
			cancel()
			return DeclarationExtraction{Supported: true}
		},
	}
	_, err = cat.Trees.EnumerateDeclarations(cancelCtx, DeclarationQuery{
		ProjectID: "p1", Root: root, Extractor: cancelExt,
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}

	// Next scan MUST still see the invalidation and re-scan BOTH files!
	callsBefore := ext.calls.Load()
	res, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{ProjectID: "p1", Root: root, Extractor: ext})
	testutil.FailErr(t, "after cancelled invalidation", err)
	if res.FilesScanned != 2 || ext.calls.Load()-callsBefore != 2 {
		t.Fatalf("expected 2 re-scanned files after cancelled invalidation, got scanned=%d callsDelta=%d",
			res.FilesScanned, ext.calls.Load()-callsBefore)
	}
}

func TestDeclarationsNarrowerQueryDoesNotConsumeBroaderInvalidation(t *testing.T) {
	cat := newTestDeclCatalog(t)
	rootDir := t.TempDir()
	root := Root{ID: "r1", Path: rootDir}
	ext := &stubDeclExtractor{version: "test-v1"}
	ctx := context.Background()

	writeDeclFile(t, rootDir, "sub/a.go", "DECL function SubA\n")
	writeDeclFile(t, rootDir, "other/b.go", "DECL function OtherB\n")

	_, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{ProjectID: "p1", Root: root, Extractor: ext})
	testutil.FailErr(t, "initial warm", err)

	// Whole-root invalidation affects both sub/a.go and other/b.go.
	cat.InvalidateRoot(rootDir)

	// Narrower query only refreshes sub/a.go; it MUST NOT consume the invalidation for other/b.go.
	narrow, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p1", Root: root, SubtreePrefix: "sub", Extractor: ext,
	})
	testutil.FailErr(t, "narrow query", err)
	if narrow.FilesScanned != 1 || len(narrow.Rows) != 1 {
		t.Fatalf("narrow = scanned=%d rows=%d, want 1, 1", narrow.FilesScanned, len(narrow.Rows))
	}

	// Broad query MUST still see other/b.go as invalidated and re-scan it!
	broad, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p1", Root: root, Extractor: ext,
	})
	testutil.FailErr(t, "broad query", err)
	if broad.FilesScanned != 1 || broad.FilesReused != 1 || len(broad.Rows) != 2 {
		t.Fatalf("broad = scanned=%d reused=%d rows=%d, want 1 scanned (other/b.go), 1 reused (sub/a.go), 2 rows",
			broad.FilesScanned, broad.FilesReused, len(broad.Rows))
	}
}

func TestDeclarationsOlderScanFinishingLastCannotOverwriteNewerGeneration(t *testing.T) {
	cat := newTestDeclCatalog(t)
	rootDir := t.TempDir()
	root := Root{ID: "r1", Path: rootDir}
	ext := &stubDeclExtractor{version: "test-v1"}
	ctx := context.Background()

	writeDeclFile(t, rootDir, "race.go", "DECL function OldGen\n")

	store, err := cat.Trees.declarationStoreFor("p1", root)
	testutil.FailErr(t, "store", err)

	// Open DB and simulate an older scan (gen=1) racing against a newer scan (gen=2)
	// that finishes first and publishes NewGen.
	db, err := openDeclarationDB(ctx, store.file)
	testutil.FailErr(t, "open db", err)
	defer func() { _ = db.Close() }()
	_, _, err = ensureDeclarationParserVersion(ctx, db, "test-v1")
	testutil.FailErr(t, "ensure meta", err)

	gen1 := store.nextGeneration()
	gen2 := store.nextGeneration()

	// Newer scan (gen2) publishes first.
	_, _, err = applyDeclUpdates(ctx, db, "test-v1", gen2, []declFileUpdate{{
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

	// Older scan (gen1) finishes last and attempts to publish OldGen.
	_, published, err := applyDeclUpdates(ctx, db, "test-v1", gen1, []declFileUpdate{{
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

	// Verify SQLite still holds NewGen and NOT OldGen.
	rows, _, err := queryPersistedDeclarations(ctx, db, DeclarationQuery{}, nil, ".", walkPolicy{})
	testutil.FailErr(t, "query after race", err)
	if len(rows) != 1 || rows[0].Name != "NewGen" {
		t.Fatalf("rows = %+v, want [NewGen] preserved against older scan", rows)
	}

	// Also exercise concurrent EnumerateDeclarations end-to-end with beforePublish barrier.
	var entered, release chan struct{}
	entered = make(chan struct{})
	release = make(chan struct{})
	var hooked atomic.Bool
	store.beforePublish = func(paths []string) {
		if hooked.CompareAndSwap(false, true) {
			close(entered)
			<-release
		}
	}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _ = cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{ProjectID: "p1", Root: root, Extractor: ext})
	}()

	<-entered
	time.Sleep(15 * time.Millisecond)
	writeDeclFile(t, rootDir, "race.go", "DECL function LiveLatest\n")
	newer, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{ProjectID: "p1", Root: root, Extractor: ext})
	testutil.FailErr(t, "newer concurrent scan", err)
	close(release)
	wg.Wait()

	if len(newer.Rows) != 1 || newer.Rows[0].Name != "LiveLatest" {
		t.Fatalf("newer rows = %+v, want [LiveLatest]", newer.Rows)
	}
	finalRes, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{ProjectID: "p1", Root: root, Extractor: ext})
	testutil.FailErr(t, "final after older finishes", err)
	if len(finalRes.Rows) != 1 || finalRes.Rows[0].Name != "LiveLatest" {
		t.Fatalf("final rows = %+v, want [LiveLatest] (older scan must never overwrite)", finalRes.Rows)
	}
}
