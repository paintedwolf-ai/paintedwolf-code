package sourcecatalog

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	catalogdb "github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/pagedview"
	"github.com/lycaon/lycaon/internal/sourcecatalog/declindex"
	"github.com/lycaon/lycaon/internal/testutil"
)

func inspectDeclDBState(t *testing.T, dbFile string) (map[string]struct{}, bool) {
	t.Helper()
	u := url.URL{Scheme: "file", Path: dbFile}
	db, err := catalogdb.OpenCatalog(u.String() + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)")
	testutil.FailErr(t, "open decl db for inspection", err)
	defer func() { _ = db.Close() }()

	rows, err := db.QueryContext(t.Context(), "SELECT path FROM decl_files")
	testutil.FailErr(t, "query decl_files", err)
	defer func() { _ = rows.Close() }()
	files := make(map[string]struct{})
	for rows.Next() {
		var p string
		testutil.FailErr(t, "scan decl_files path", rows.Scan(&p))
		files[p] = struct{}{}
	}
	testutil.FailErr(t, "rows.Err", rows.Err())

	var completeInt int
	testutil.FailErr(t, "query complete_snapshot", db.QueryRowContext(t.Context(), "SELECT complete_snapshot FROM decl_meta WHERE id=1").Scan(&completeInt))
	return files, completeInt != 0
}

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

	// Probe whether the OS enforces chmod 0000 on directory reads. On non-root
	// Unix this exercises kernel EACCES -> Incomplete + permission_denied; on
	// privileged (root) hosts or Windows where chmod 0000 is bypassed, exercise
	// the same non-tombstoning refusal and recovery path via AdmitsDir.
	if _, probeErr := os.ReadDir(lockedDir); errors.Is(probeErr, os.ErrPermission) {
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
		testutil.FailErr(t, "chmod 0755 locked", os.Chmod(lockedDir, 0o755))
	} else {
		testutil.FailErr(t, "chmod 0755 locked", os.Chmod(lockedDir, 0o755))
		degraded, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
			ProjectID: "p1",
			Root:      root,
			Extractor: ext,
			AdmitsDir: func(rel string) bool { return rel != "locked" },
		})
		testutil.FailErr(t, "degraded via AdmitsDir", err)
		if len(degraded.Rows) != 1 || degraded.Rows[0].Name != "Alpha" {
			t.Fatalf("degraded via AdmitsDir = %+v, want only Alpha", degraded.Rows)
		}
	}

	// Restore permissions/admission: coverage recovers cleanly and locked/b.go is still intact.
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
	setup := startWatch().Begin()
	setup.Write(t, "a.go", []byte("DECL function Alpha\nDECL function AlphaTwo\n"))
	setup.Write(t, "sub/b.go", []byte("DECL function Beta\n"))
	setup.Await(t)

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
	store.SetBeforePublish(func(paths []string) {
		if swapped.CompareAndSwap(false, true) {
			swapPath := filepath.Join(rootDir, "swap.go")
			_ = os.Remove(swapPath)
			_ = os.Symlink(outsideFile, swapPath)
		}
	})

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
	store.SetBeforePublish(func(paths []string) {
		if grew.CompareAndSwap(false, true) {
			_ = os.WriteFile(filepath.Join(rootDir, "grow.go"), []byte("DECL function Small\n"+strings.Repeat("x", 128)), 0o644)
		}
	})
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
	detachDone := make(chan error, 1)
	var detachStarted atomic.Bool
	store.SetBeforePublish(func(paths []string) {
		if detachStarted.CompareAndSwap(false, true) {
			go func() {
				detachDone <- cat.Trees.ReleaseTreeRoot(context.Background(), rootDir)
			}()
			testutil.WaitFor(t, "concurrent root detach marks declaration store retired", func() bool {
				return store.IsRetired()
			})
		}
	})

	_, err = cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p1", Root: root, Extractor: ext,
	})
	if !errors.Is(err, pagedview.ErrExpired) {
		t.Fatalf("err = %v, want pagedview.ErrExpired after root detach", err)
	}
	testutil.FailErr(t, "join concurrent root detach", <-detachDone)
	if _, statErr := os.Stat(store.File()); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected detached declaration DB file removed, statErr=%v", statErr)
	}
}

func TestDeclarationsRevokedAccessBeforePublishRefused(t *testing.T) {
	cat := newTestDeclCatalog(t)
	rootDir := t.TempDir()
	root := Root{ID: "r1", Path: rootDir}
	ext := &stubDeclExtractor{version: "test-v1"}
	ctx := context.Background()

	writeDeclFile(t, rootDir, "secret.go", "DECL function SecretSym\n")
	secretPath := filepath.Join(rootDir, "secret.go")
	t.Cleanup(func() { _ = os.Chmod(secretPath, 0o644) })

	// Probe whether chmod 0000 enforces kernel EACCES on file open.
	probePath := filepath.Join(t.TempDir(), "probe.go")
	testutil.FailErr(t, "write probe", os.WriteFile(probePath, []byte("x"), 0o600))
	testutil.FailErr(t, "chmod probe", os.Chmod(probePath, 0o000))
	t.Cleanup(func() { _ = os.Chmod(probePath, 0o600) })
	probeFile, probeErr := os.Open(probePath)
	if probeFile != nil {
		_ = probeFile.Close()
	}
	chmodEnforced := errors.Is(probeErr, os.ErrPermission)

	store, err := cat.Trees.declarationStoreFor("p1", root)
	testutil.FailErr(t, "store", err)
	var revoked atomic.Bool
	store.SetBeforePublish(func(paths []string) {
		if revoked.CompareAndSwap(false, true) && chmodEnforced {
			_ = os.Chmod(secretPath, 0o000)
		}
	})

	query := DeclarationQuery{
		ProjectID: "p1", Root: root, Extractor: ext,
	}
	wantReason := "permission_denied"
	if !chmodEnforced {
		query.Admits = func(rel string) bool {
			return !revoked.Load() || rel != "secret.go"
		}
		wantReason = "authority_revoked"
	}

	res, err := cat.Trees.EnumerateDeclarations(ctx, query)
	testutil.FailErr(t, "enumerate with revoked access", err)
	if !res.Incomplete || !slices.Contains(res.IncompleteReasons, wantReason) || len(res.Rows) != 0 {
		t.Fatalf("expected %s with 0 rows, got incomplete=%v reasons=%v rows=%+v",
			wantReason, res.Incomplete, res.IncompleteReasons, res.Rows)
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
	testutil.FailErr(t, "overwrite same size", os.WriteFile(target, []byte("DECL function BBBB\n"), 0o644))
	testutil.FailErr(t, "preserve mtime", os.Chtimes(target, origMod, origMod))

	r2, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{ProjectID: "p1", Root: root, Extractor: ext})
	testutil.FailErr(t, "after in-place same-size", err)
	if len(r2.Rows) != 1 || r2.Rows[0].Name != "BBBB" {
		t.Fatalf("after in-place replacement rows = %+v, want [BBBB]", r2.Rows)
	}

	// 2. Atomic rename replacement with same size and preserved mtime.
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
		extract: func(c context.Context, relPath string, content []byte) declindex.DeclarationExtraction {
			cancel()
			return declindex.DeclarationExtraction{Supported: true}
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

	// Exercise concurrent EnumerateDeclarations end-to-end with beforePublish barrier.
	var entered, release chan struct{}
	entered = make(chan struct{})
	release = make(chan struct{})
	var hooked atomic.Bool
	store.SetBeforePublish(func(paths []string) {
		if hooked.CompareAndSwap(false, true) {
			close(entered)
			<-release
		}
	})

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _ = cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{ProjectID: "p1", Root: root, Extractor: ext})
	}()

	<-entered
	writeDeclFile(t, rootDir, "race.go", "DECL function LiveLatest\n")
	future := time.Now().Add(2 * time.Second)
	testutil.FailErr(t, "advance race.go mtime", os.Chtimes(filepath.Join(rootDir, "race.go"), future, future))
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

func TestDeclarationsAttachedRootAutoWarmsAndReadtagsAdmitsEstablishesWarmSnapshot(t *testing.T) {
	// Part A: Attached root index completion automatically triggers coalesced
	// background declaration warming when a default extractor is configured.
	cat, root, startWatch := newTestCatalogWithWatch(t, "r-auto")
	setup := startWatch().Begin()
	setup.Write(t, "allowed/a.go", []byte("DECL function AllowedSym\n"))
	setup.Write(t, "denied/secret.go", []byte("DECL function DeniedSym\n"))
	setup.Await(t)

	ext := &stubDeclExtractor{version: "test-v1"}
	cat.Trees.SetDeclarationExtractor(ext)
	releaseAttach := cat.Trees.SetAttachments(func(_ context.Context, r string) (bool, error) {
		return r == root.Path, nil
	})
	t.Cleanup(releaseAttach)

	ctx := context.Background()
	// Trigger normal catalog index discovery (no manual WarmDeclarations call!).
	r, _, err := cat.Trees.OpenIndex(ctx, "p-auto", root, 5*time.Second)
	testutil.FailErr(t, "open index", err)
	if r != nil {
		_ = r.Close()
	}

	// Background warming triggered by publishFinal should make WarmOnly succeed!
	testutil.WaitFor(t, "attached root auto-warmed declarations", func() bool {
		res, wErr := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
			ProjectID: "p-auto",
			Root:      root,
			Name:      "AllowedSym",
			WarmOnly:  true,
		})
		return wErr == nil && !res.Incomplete && res.TreeWalks == 0 && res.FilesScanned == 0 && len(res.Rows) == 1
	})

	// Part B: A cold readtags-style caller with Admits != nil establishes the warm
	// snapshot on a fresh root without leaking unauthorized rows!
	cat2, root2, startWatch2 := newTestCatalogWithWatch(t, "r-admits")
	admitsSetup := startWatch2().Begin()
	admitsSetup.Write(t, "allowed/a.go", []byte("DECL function AllowedSym\n"))
	admitsSetup.Write(t, "denied/secret.go", []byte("DECL function DeniedSym\n"))
	admitsSetup.Await(t)

	testutil.WaitFor(t, "clean watched index for admits test", func() bool {
		idx, _, oErr := cat2.Trees.OpenIndex(ctx, "p-admits", root2, 2*time.Second)
		if oErr != nil || idx == nil {
			return false
		}
		proof, frontier, pErr := idx.ValidateScopeCoverage(ctx, ".")
		_ = idx.Close()
		return pErr == nil && proof.Clean() && len(frontier) == 0
	})

	ext2 := &stubDeclExtractor{version: "test-v1"}
	admits := func(rel string) bool { return strings.HasPrefix(rel, "allowed/") }

	// Cold readtags-style query with Admits != nil.
	cold, err := cat2.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p-admits",
		Root:      root2,
		Extractor: ext2,
		Admits:    admits,
	})
	testutil.FailErr(t, "cold admits enumerate", err)
	if cold.Incomplete || len(cold.Rows) != 1 || cold.Rows[0].Name != "AllowedSym" {
		t.Fatalf("cold admits = incomplete=%v rows=%+v, want only AllowedSym", cold.Incomplete, cold.Rows)
	}

	// Subsequent selective query with Admits != nil MUST take the zero-walk, zero-open fast path!
	callsBefore := ext2.calls.Load()
	warm, err := cat2.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p-admits",
		Root:      root2,
		Name:      "AllowedSym",
		Extractor: ext2,
		Admits:    admits,
	})
	testutil.FailErr(t, "warm admits selective", err)
	if warm.Incomplete || warm.TreeWalks != 0 || warm.FilesScanned != 0 || ext2.calls.Load() != callsBefore {
		t.Fatalf("warm admits = incomplete=%v walks=%d scanned=%d callsDelta=%d",
			warm.Incomplete, warm.TreeWalks, warm.FilesScanned, ext2.calls.Load()-callsBefore)
	}
	if len(warm.Rows) != 1 || warm.Rows[0].Name != "AllowedSym" {
		t.Fatalf("warm admits rows = %+v, want [AllowedSym]", warm.Rows)
	}
	// Denied symbol must never leak even though the shared root store holds it.
	denied, err := cat2.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p-admits",
		Root:      root2,
		Name:      "DeniedSym",
		Extractor: ext2,
		Admits:    admits,
	})
	testutil.FailErr(t, "warm denied lookup", err)
	if len(denied.Rows) != 0 || denied.TreeWalks != 0 || denied.FilesScanned != 0 {
		t.Fatalf("denied lookup leaked or walked: rows=%+v walks=%d scanned=%d", denied.Rows, denied.TreeWalks, denied.FilesScanned)
	}
}

type bulkDeclarationIndex struct {
	declindex.CleanIndex
	files []declindex.DiscoveredFile
}

func (idx *bulkDeclarationIndex) DiscoverFiles(context.Context, string) ([]declindex.DiscoveredFile, error) {
	return idx.files, nil
}

// Verify bounded exact and prefix queries on a clean, watched 100k inventory,
// including complete 250-hit delivery and isolation of session drafts.
func TestDeclarationsWarmSelective100kWork(t *testing.T) {
	cat, root, startWatch := newTestCatalogWithWatch(t, "r-100k")
	setup := startWatch().Begin()
	setup.Write(t, "seed.go", []byte("DECL function Seed\n"))
	setup.Await(t)

	ctx := context.Background()

	testutil.WaitFor(t, "clean watched index 100k", func() bool {
		idx, _, oErr := cat.Trees.OpenIndex(ctx, "p-100k", root, 2*time.Second)
		if oErr != nil || idx == nil {
			return false
		}
		p, frontier, pErr := idx.ValidateScopeCoverage(ctx, ".")
		_ = idx.Close()
		if pErr == nil && p.Clean() && len(frontier) == 0 {
			return true
		}
		return false
	})

	seedExt := &stubDeclExtractor{version: "scale-v1"}
	_, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p-100k",
		Root:      root,
		Scope:     FileScope{Audience: HumanAudience, IncludeHidden: true},
		Extractor: seedExt,
	})
	testutil.FailErr(t, "initialize schema via enumerate", err)
	store, err := cat.Trees.declarationStoreFor("p-100k", root)
	testutil.FailErr(t, "declarationStoreFor", err)
	dbFile := store.File()
	cat.Trees.clearDeclarationStores(ctx)

	ext := &stubDeclExtractor{version: "scale-v1"}

	u := url.URL{Scheme: "file", Path: dbFile}
	db, err := catalogdb.OpenCatalog(u.String() + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)")
	testutil.FailErr(t, "open bulk seed db", err)
	_, err = db.ExecContext(ctx, "DELETE FROM decl_rows; DELETE FROM decl_files;")
	testutil.FailErr(t, "clear seed tables", err)

	// Bulk-insert 100,000 files and 100,000 declarations in one SQLite transaction:
	// - 10 files with prefix "TargetTen_"
	// - 250 files with prefix "Prefix250_"
	// - 10 exact duplicate names and 10 longer names sharing their prefix
	// - 99,720 ordinary files with "OrdinarySym_XXXXXX"
	const totalFiles = 100_000
	tx, err := db.BeginTx(ctx, nil)
	testutil.FailErr(t, "begin bulk tx", err)
	rootInfo, err := os.Stat(root.Path)
	testutil.FailErr(t, "stat bulk seed root", err)
	settledStampNS := time.Now().Add(-2 * time.Hour).UnixNano()
	settledScanNS := time.Now().Add(-time.Hour).UnixNano()
	settledRev := declindex.FormatRevisionKey(rootInfo, declindex.FileStamp{Modified: settledStampNS, Changed: settledStampNS})
	insFile, err := tx.PrepareContext(ctx,
		`INSERT INTO decl_files(path, revision_key, parser_version, state, error_msg, verified_seq, write_gen, content_hash, scanned_at)
		 VALUES(?, ?, 'scale-v1', 'complete', '', 0, 1, 'settled-digest', ?)`)
	testutil.FailErr(t, "prepare insFile", err)
	defer func() { _ = insFile.Close() }()
	insRow, err := tx.PrepareContext(ctx,
		`INSERT INTO decl_rows(name, fold_key, kind, path, line, ordinal, revision_key)
		 VALUES(?, ?, 'function', ?, 3, 0, ?)`)
	testutil.FailErr(t, "prepare insRow", err)
	defer func() { _ = insRow.Close() }()

	files := make([]declindex.DiscoveredFile, 0, totalFiles)
	for i := range totalFiles {
		rel := fmt.Sprintf("d%03d/f%06d.go", i/100, i)
		files = append(files, declindex.DiscoveredFile{Path: rel, RevisionKey: settledRev})
		var name string
		switch {
		case i < 10:
			name = fmt.Sprintf("TargetTen_%02d", i)
		case i < 260:
			name = fmt.Sprintf("Prefix250_%03d", i-10)
		case i%10_000 == 9_999:
			name = "RepeatedTarget"
		case i%10_000 == 9_998:
			name = "RepeatedTargetSuffix"
		default:
			name = fmt.Sprintf("OrdinarySym_%06d", i)
		}
		if _, err := insFile.ExecContext(ctx, rel, settledRev, settledScanNS); err != nil {
			testutil.FailErr(t, "exec insFile", err)
		}
		if _, err := insRow.ExecContext(ctx, name, strings.ToLower(name), rel, settledRev); err != nil {
			testutil.FailErr(t, "exec insRow", err)
		}
	}
	_ = insFile.Close()
	_ = insRow.Close()
	_, err = tx.ExecContext(ctx,
		`UPDATE decl_meta SET revision=2, total_files=?, updated_at=? WHERE id=1`,
		totalFiles, time.Now().UnixNano(),
	)
	testutil.FailErr(t, "update decl_meta 100k", err)
	testutil.FailErr(t, "commit bulk 100k", tx.Commit())
	_ = db.Close()

	// Verify synthetic entries via the same reader binding used by ordinary
	// discovery. A SQL row cannot establish a live coverage proof.
	seed := cat.Trees.toDeclQuery(ctx, DeclarationQuery{ProjectID: "p-100k", Root: root, Extractor: ext, Prefix: "TargetTen_"}, root)
	open := seed.OpenCleanIndex
	seed.OpenCleanIndex = func(ctx context.Context) (declindex.CleanIndex, bool) {
		idx, ok := open(ctx)
		if !ok {
			t.Fatal("missing clean reader for bulk fixture")
		}
		return &bulkDeclarationIndex{idx, files}, true
	}
	verified, err := cat.Trees.declManager().Enumerate(ctx, rootKey("p-100k", root), seed)
	testutil.FailErr(t, "verify bulk seed", err)
	if verified.FilesReused != totalFiles || verified.FilesScanned != 0 || verified.FilesVerified != 0 || verified.Incomplete {
		t.Fatalf("seed reused %d scanned %d verified %d incomplete %v", verified.FilesReused, verified.FilesScanned, verified.FilesVerified, verified.Incomplete)
	}

	checkWarmDeclarationQueries(t, ctx, cat, root, ext)
}

func checkWarmDeclarationQueries(t *testing.T, ctx context.Context, cat *Catalog, root Root, ext *stubDeclExtractor) {
	t.Helper()
	// Repeated reads must reuse the same complete generation without opening files.
	for i := range 35 {
		res, qErr := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
			ProjectID: "p-100k",
			Root:      root,
			Prefix:    "TargetTen_",
			Extractor: ext,
		})
		testutil.FailErr(t, "warm 100k 10-hit", qErr)
		if res.Incomplete || res.TreeWalks != 0 || res.FilesScanned != 0 || res.FilesVerified != 0 || ext.calls.Load() != 0 {
			t.Fatalf("warm 100k opened files or walked (call %d): incomplete=%v walks=%d scanned=%d verified=%d extCalls=%d",
				i, res.Incomplete, res.TreeWalks, res.FilesScanned, res.FilesVerified, ext.calls.Load())
		}
		if len(res.Rows) != 10 || res.RowsExamined != 10 {
			t.Fatalf("10-hit query (call %d) returned %d rows (examined=%d), want 10 and 10", i, len(res.Rows), res.RowsExamined)
		}
	}

	// Verify exact-name lookup on 100k warm store examines exactly 1 row with zero walks/opens.
	resExact, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p-100k",
		Root:      root,
		Name:      "TargetTen_00",
		Extractor: ext,
	})
	testutil.FailErr(t, "warm 100k exact 1-hit", err)
	if resExact.Incomplete || len(resExact.Rows) != 1 || resExact.Rows[0].Name != "TargetTen_00" ||
		resExact.RowsExamined != 1 || resExact.TreeWalks != 0 || resExact.FilesScanned != 0 || ext.calls.Load() != 0 {
		t.Fatalf("exact 1-hit = rows=%+v examined=%d walks=%d scanned=%d extCalls=%d",
			resExact.Rows, resExact.RowsExamined, resExact.TreeWalks, resExact.FilesScanned, ext.calls.Load())
	}

	// Match a name shared by ten different directories. A prefix lookup would
	// also deliver the longer name planted next to each hit.
	repeated, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p-100k", Root: root, Name: "RepeatedTarget", Extractor: ext,
	})
	testutil.FailErr(t, "warm 100k duplicate exact name", err)
	if repeated.Incomplete || repeated.Limited || len(repeated.Errors) != 0 || repeated.FilesErrored != 0 ||
		len(repeated.Rows) != 10 || repeated.RowsExamined != 10 || repeated.FilesReused != 100_000 ||
		repeated.TreeWalks != 0 || repeated.FilesScanned != 0 || ext.calls.Load() != 0 || repeated.Revision != resExact.Revision {
		t.Fatalf("duplicate exact lookup = %+v, extractions = %d, prior revision = %d", repeated, ext.calls.Load(), resExact.Revision)
	}
	for i, row := range repeated.Rows {
		fileIndex := (i+1)*10_000 - 1
		want := fmt.Sprintf("d%03d/f%06d.go", fileIndex/100, fileIndex)
		if row.Name != "RepeatedTarget" || row.Path != want || row.Line != 3 || row.FromDraft {
			t.Fatalf("duplicate row %d = %+v, want RepeatedTarget in %s:3", i, row, want)
		}
	}

	// Verify 250-hit prefix query delivers ALL 250 rows with O(250) rows examined.
	res250, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p-100k",
		Root:      root,
		Prefix:    "Prefix250_",
		Extractor: ext,
	})
	testutil.FailErr(t, "warm 100k 250-hit", err)
	if len(res250.Rows) != 250 || res250.RowsExamined != 250 || res250.TreeWalks != 0 || res250.FilesScanned != 0 {
		t.Fatalf("250-hit = rows=%d examined=%d walks=%d scanned=%d",
			len(res250.Rows), res250.RowsExamined, res250.TreeWalks, res250.FilesScanned)
	}

	// Verify session draft overlay on top of 100k warm store without mutating it.
	draftRes, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p-100k",
		Root:      root,
		Prefix:    "TargetTen_",
		Extractor: ext,
		Drafts: declindex.DeclarationDraftOverlay{
			"d000/f000000.go": []byte("DECL function TargetTen_Drafted\n"),
		},
	})
	testutil.FailErr(t, "warm 100k draft overlay", err)
	if len(draftRes.Rows) != 10 || draftRes.TreeWalks != 0 || draftRes.FilesScanned != 0 {
		t.Fatalf("draft 100k = rows=%d walks=%d scanned=%d", len(draftRes.Rows), draftRes.TreeWalks, draftRes.FilesScanned)
	}
	foundDraft := false
	for _, r := range draftRes.Rows {
		if r.Name == "TargetTen_00" {
			t.Fatalf("disk row TargetTen_00 was not shadowed by draft")
		}
		if r.Name == "TargetTen_Drafted" && r.FromDraft {
			foundDraft = true
		}
	}
	if !foundDraft {
		t.Fatalf("TargetTen_Drafted missing from draft overlay result")
	}
}

type recordingDeclExtractor struct {
	inner declindex.DeclarationExtractor
	mu    sync.Mutex
	seen  []string
}

func (r *recordingDeclExtractor) ParserVersion() string { return r.inner.ParserVersion() }

func (r *recordingDeclExtractor) ExtractDeclarations(ctx context.Context, relPath string, content []byte) declindex.DeclarationExtraction {
	r.mu.Lock()
	r.seen = append(r.seen, relPath)
	r.mu.Unlock()
	return r.inner.ExtractDeclarations(ctx, relPath, content)
}

func (r *recordingDeclExtractor) reset() {
	r.mu.Lock()
	r.seen = nil
	r.mu.Unlock()
}

func (r *recordingDeclExtractor) snapshot() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, len(r.seen))
	copy(out, r.seen)
	return out
}

func TestDeclarationsRestrictedCommandAuthorityIsolationAndWarmFastPath(t *testing.T) {
	cat, root, startWatch := newTestCatalogWithWatch(t, "r-auth")
	rootDir := root.Path
	recExt := &recordingDeclExtractor{inner: &stubDeclExtractor{version: "test-v1"}}
	ctx := context.Background()

	// The watch is open before the first lookup; the restricted command still
	// runs before any catalog index exists.
	setup := startWatch().Begin()
	setup.Write(t, "allowed/pub.go", []byte("DECL function AllowedSym\n"))
	setup.Write(t, "secret/cred.go", []byte("DECL function SecretSym\n"))
	setup.Write(t, "denied_file.go", []byte("DECL function DeniedFileSym\n"))
	setup.Write(t, ".hidden/hid.go", []byte("DECL function HiddenSym\n"))
	setup.Await(t)

	admits := func(rel string) bool {
		return rel != "denied_file.go" && rel != "secret/cred.go" && !strings.HasPrefix(rel, "secret/")
	}
	admitsDir := func(rel string) bool {
		return rel != "secret" && !strings.HasPrefix(rel, "secret/")
	}
	restrictedScope := FileScope{Audience: AgentAudience, IncludeHidden: false}
	broadScope := FileScope{Audience: HumanAudience, IncludeHidden: true}

	// 1. Cold restricted command (no catalog index yet): must never touch, extract,
	// or persist any denied directory/file or hidden file, and must not certify a
	// broad complete snapshot.
	coldRes, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p-auth",
		Root:      root,
		Scope:     restrictedScope,
		Admits:    admits,
		AdmitsDir: admitsDir,
		Extractor: recExt,
	})
	testutil.FailErr(t, "cold restricted enumerate", err)
	if len(coldRes.Rows) != 1 || coldRes.Rows[0].Name != "AllowedSym" {
		t.Fatalf("cold restricted rows = %+v, want only AllowedSym", coldRes.Rows)
	}
	for _, p := range recExt.snapshot() {
		if p != "allowed/pub.go" {
			t.Fatalf("cold restricted command extracted denied path %q", p)
		}
	}

	store, err := cat.Trees.declarationStoreFor("p-auth", root)
	testutil.FailErr(t, "declarationStoreFor", err)
	storedFiles, completeSnapshot := inspectDeclDBState(t, store.File())
	if _, leaked := storedFiles["secret/cred.go"]; leaked {
		t.Fatalf("cold restricted command persisted denied secret/cred.go")
	}
	if _, leaked := storedFiles["denied_file.go"]; leaked {
		t.Fatalf("cold restricted command persisted denied_file.go")
	}
	if _, leaked := storedFiles[".hidden/hid.go"]; leaked {
		t.Fatalf("cold restricted command persisted .hidden/hid.go")
	}
	if completeSnapshot {
		t.Fatalf("cold restricted command must not certify complete_snapshot")
	}

	// Denied subtree start and denied-path draft overlays must not leak diagnostics,
	// invoke the extractor, or return rows.
	recExt.reset()
	deniedSubtreeRes, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID:     "p-auth",
		Root:          root,
		Scope:         restrictedScope,
		SubtreePrefix: "secret",
		Admits:        admits,
		AdmitsDir:     admitsDir,
		Drafts: declindex.DeclarationDraftOverlay{
			"secret/cred.go": []byte("DECL function DraftSecretSym\n"),
			"denied_file.go": []byte("DECL function DraftDeniedSym\n"),
		},
		Extractor: recExt,
	})
	testutil.FailErr(t, "denied subtree enumerate", err)
	if len(deniedSubtreeRes.Rows) != 0 || len(deniedSubtreeRes.Errors) != 0 || deniedSubtreeRes.Incomplete {
		t.Fatalf("denied subtree = rows=%+v errs=%+v incomplete=%v, want empty clean",
			deniedSubtreeRes.Rows, deniedSubtreeRes.Errors, deniedSubtreeRes.Incomplete)
	}
	if len(recExt.snapshot()) != 0 {
		t.Fatalf("denied subtree/drafts invoked extractor: %v", recExt.snapshot())
	}

	// 2. Wait for a clean watched catalog index, and perform an
	// independently authorized project-wide warm (broadScope, Admits=nil).
	testutil.WaitFor(t, "clean watched index auth", func() bool {
		idx, _, oErr := cat.Trees.OpenIndex(ctx, "p-auth", root, 2*time.Second)
		if oErr != nil || idx == nil {
			return false
		}
		p, frontier, pErr := idx.ValidateScopeCoverage(ctx, ".")
		_ = idx.Close()
		return pErr == nil && p.Clean() && len(frontier) == 0
	})

	recExt.reset()
	broadRes, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p-auth",
		Root:      root,
		Scope:     broadScope,
		Extractor: recExt,
	})
	testutil.FailErr(t, "independent broad warm", err)
	if len(broadRes.Rows) != 4 {
		t.Fatalf("independent broad warm rows = %d, want 4 (%+v)", len(broadRes.Rows), broadRes.Rows)
	}

	// 3. Valid independent generation exists: BOTH narrower (restricted command)
	// and broader warm lookups must hit the selective warm fast path with zero
	// tree walks and zero extractor calls.
	recExt.reset()
	warmNarrowAllowed, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p-auth",
		Root:      root,
		Scope:     restrictedScope,
		Admits:    admits,
		AdmitsDir: admitsDir,
		Name:      "AllowedSym",
		Extractor: recExt,
	})
	testutil.FailErr(t, "warm narrow allowed", err)
	if len(warmNarrowAllowed.Rows) != 1 || warmNarrowAllowed.FilesScanned != 0 || warmNarrowAllowed.TreeWalks != 0 {
		t.Fatalf("warm narrow allowed = rows=%d scanned=%d walks=%d",
			len(warmNarrowAllowed.Rows), warmNarrowAllowed.FilesScanned, warmNarrowAllowed.TreeWalks)
	}
	if len(recExt.snapshot()) != 0 {
		t.Fatalf("warm narrow lookup invoked extractor: %v", recExt.snapshot())
	}

	warmNarrowSecret, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p-auth",
		Root:      root,
		Scope:     restrictedScope,
		Admits:    admits,
		AdmitsDir: admitsDir,
		Name:      "SecretSym",
		Extractor: recExt,
	})
	testutil.FailErr(t, "warm narrow secret", err)
	if len(warmNarrowSecret.Rows) != 0 || warmNarrowSecret.FilesScanned != 0 || warmNarrowSecret.TreeWalks != 0 {
		t.Fatalf("warm narrow secret = rows=%+v scanned=%d walks=%d",
			warmNarrowSecret.Rows, warmNarrowSecret.FilesScanned, warmNarrowSecret.TreeWalks)
	}

	warmBroadSecret, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p-auth",
		Root:      root,
		Scope:     broadScope,
		Name:      "SecretSym",
		Extractor: recExt,
	})
	testutil.FailErr(t, "warm broad secret", err)
	if len(warmBroadSecret.Rows) != 1 || warmBroadSecret.FilesScanned != 0 || warmBroadSecret.TreeWalks != 0 {
		t.Fatalf("warm broad secret = rows=%+v scanned=%d walks=%d",
			warmBroadSecret.Rows, warmBroadSecret.FilesScanned, warmBroadSecret.TreeWalks)
	}

	// 4. Excluded file changes on disk: restricted command must neither extract
	// the changed excluded file, nor delete its previously stored shared rows,
	// nor re-certify the broad snapshot; a subsequent broader lookup must see
	// the updated declaration.
	verifyExcludedMutationBehavior(t, ctx, cat, store, root, rootDir, restrictedScope, broadScope, admits, admitsDir, recExt)
}

func verifyExcludedMutationBehavior(
	t *testing.T,
	ctx context.Context,
	cat *Catalog,
	store *declindex.Store,
	root Root,
	rootDir string,
	restrictedScope FileScope,
	broadScope FileScope,
	admits func(string) bool,
	admitsDir func(string) bool,
	recExt *recordingDeclExtractor,
) {
	t.Helper()
	writeDeclFile(t, rootDir, "secret/cred.go", "DECL function SecretSymV2\n")
	cat.Trees.invalidateDeclarations(rootDir, []string{"secret/cred.go"})

	recExt.reset()
	afterMutRestricted, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p-auth",
		Root:      root,
		Scope:     restrictedScope,
		Admits:    admits,
		AdmitsDir: admitsDir,
		Extractor: recExt,
	})
	testutil.FailErr(t, "restricted after excluded mutation", err)
	if len(afterMutRestricted.Rows) != 1 || afterMutRestricted.Rows[0].Name != "AllowedSym" {
		t.Fatalf("restricted after excluded mutation rows = %+v, want AllowedSym", afterMutRestricted.Rows)
	}
	for _, p := range recExt.snapshot() {
		if p == "secret/cred.go" || p == "denied_file.go" || p == ".hidden/hid.go" {
			t.Fatalf("restricted command extracted excluded file %q after mutation", p)
		}
	}

	// Confirm previously valid shared row for secret/cred.go was NOT tombstoned.
	storedAfterRestricted, _ := inspectDeclDBState(t, store.File())
	if _, ok := storedAfterRestricted["secret/cred.go"]; !ok {
		t.Fatalf("restricted command tombstoned previously valid shared row for secret/cred.go")
	}

	// Broader lookup must now re-extract secret/cred.go and serve SecretSymV2.
	recExt.reset()
	afterMutBroad, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p-auth",
		Root:      root,
		Scope:     broadScope,
		Name:      "SecretSymV2",
		Extractor: recExt,
	})
	testutil.FailErr(t, "broad after excluded mutation", err)
	if len(afterMutBroad.Rows) != 1 || afterMutBroad.Rows[0].Name != "SecretSymV2" {
		t.Fatalf("broad after excluded mutation rows = %+v, want SecretSymV2", afterMutBroad.Rows)
	}
	if !slices.Contains(recExt.snapshot(), "secret/cred.go") {
		t.Fatalf("expected broad lookup to extract updated secret/cred.go, saw %v", recExt.snapshot())
	}
}

type statefulNonConcurrentExtractor struct {
	calls map[string]int
	total int
	inner *stubDeclExtractor
}

func (e *statefulNonConcurrentExtractor) ParserVersion() string { return "stateful-seq-v1" }

func (e *statefulNonConcurrentExtractor) ExtractDeclarations(ctx context.Context, relPath string, content []byte) declindex.DeclarationExtraction {
	e.total++
	e.calls[relPath]++
	return e.inner.ExtractDeclarations(ctx, relPath, content)
}

type concurrentSafeStubExtractor struct {
	inner   *stubDeclExtractor
	inFly   atomic.Int32
	maxFly  atomic.Int32
	onEnter func(relPath string)
}

func (e *concurrentSafeStubExtractor) ParserVersion() string { return "concurrent-safe-v1" }
func (e *concurrentSafeStubExtractor) ConcurrentSafe() bool  { return true }

func (e *concurrentSafeStubExtractor) ExtractDeclarations(ctx context.Context, relPath string, content []byte) declindex.DeclarationExtraction {
	cur := e.inFly.Add(1)
	for {
		prev := e.maxFly.Load()
		if cur <= prev || e.maxFly.CompareAndSwap(prev, cur) {
			break
		}
	}
	if e.onEnter != nil {
		e.onEnter(relPath)
	}
	defer e.inFly.Add(-1)
	return e.inner.ExtractDeclarations(ctx, relPath, content)
}

func TestDeclarationForegroundParallelSafetyAndStatefulCallbacks(t *testing.T) {
	ctx := context.Background()
	cat := newTestDeclCatalog(t)
	rootDir := t.TempDir()
	root := Root{ID: "r-par", Path: rootDir}
	scope := FileScope{Audience: HumanAudience, IncludeHidden: true}

	for i := range 32 {
		writeDeclFile(t, rootDir, fmt.Sprintf("pkg/f_%02d.go", i), fmt.Sprintf("DECL function Sym_%02d\n", i))
	}

	// 1. Custom non-concurrent extractor + stateful Admits/AdmitsDir must never
	//    be invoked concurrently (verified by unsynchronized map writes under -race).
	nonConc := &statefulNonConcurrentExtractor{
		calls: make(map[string]int),
		inner: &stubDeclExtractor{version: "stateful-seq-v1"},
	}
	admitsSeen := make(map[string]int)
	admitsDirSeen := make(map[string]int)
	res1, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p-par-seq",
		Root:      root,
		Scope:     scope,
		Extractor: nonConc,
		Admits: func(relPath string) bool {
			admitsSeen[relPath]++
			return true
		},
		AdmitsDir: func(relPath string) bool {
			admitsDirSeen[relPath]++
			return true
		},
	})
	testutil.FailErr(t, "stateful non-concurrent query", err)
	if len(res1.Rows) != 32 || nonConc.total != 32 {
		t.Fatalf("stateful non-concurrent rows=%d calls=%d, want 32/32", len(res1.Rows), nonConc.total)
	}

	// 2. ConcurrentSafe extractor may run across goroutines, while stateful
	//    Admits/AdmitsDir MUST still be invoked sequentially on the caller goroutine.
	concExt := &concurrentSafeStubExtractor{inner: &stubDeclExtractor{version: "concurrent-safe-v1"}}
	admitsSeen2 := make(map[string]int)
	admitsDirSeen2 := make(map[string]int)
	res2, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p-par-conc",
		Root:      root,
		Scope:     scope,
		Extractor: concExt,
		Admits: func(relPath string) bool {
			admitsSeen2[relPath]++
			return true
		},
		AdmitsDir: func(relPath string) bool {
			admitsDirSeen2[relPath]++
			return true
		},
	})
	testutil.FailErr(t, "concurrent extractor with stateful admits", err)
	if len(res2.Rows) != 32 || res2.Incomplete {
		t.Fatalf("concurrent extractor rows=%d incomplete=%v, want 32/false", len(res2.Rows), res2.Incomplete)
	}

	// 3. Cancellation + overlapping queries + oversized ceiling enforcement.
	writeDeclFile(t, rootDir, "pkg/big.go", strings.Repeat("a", 2048))
	cancelCtx, cancel := context.WithCancel(ctx)
	var cancelCount atomic.Int32
	cancelExt := &concurrentSafeStubExtractor{
		inner: &stubDeclExtractor{version: "concurrent-cancel-v1"},
		onEnter: func(string) {
			if cancelCount.Add(1) >= 4 {
				cancel()
			}
		},
	}
	_, cancelErr := cat.Trees.EnumerateDeclarations(cancelCtx, DeclarationQuery{
		ProjectID:    "p-par-cancel",
		Root:         root,
		Scope:        scope,
		Extractor:    cancelExt,
		MaxFileBytes: 1024,
	})
	if !errors.Is(cancelErr, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", cancelErr)
	}

	// Two simultaneous queries with tight MaxFileBytes must both observe oversized
	// file as incomplete and return identical deterministic rows.
	var wg sync.WaitGroup
	results := make([]declindex.DeclarationResult, 2)
	errs := make([]error, 2)
	for i := range 2 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			results[idx], errs[idx] = cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
				ProjectID:    "p-par-cancel",
				Root:         root,
				Scope:        scope,
				Extractor:    &concurrentSafeStubExtractor{inner: &stubDeclExtractor{version: "concurrent-cancel-v1"}},
				MaxFileBytes: 1024,
			})
		}(i)
	}
	wg.Wait()
	for i := range 2 {
		testutil.FailErr(t, fmt.Sprintf("simultaneous bounded query %d", i), errs[i])
		if len(results[i].Rows) != 32 || !results[i].Incomplete || !slices.Contains(results[i].IncompleteReasons, "file_oversized") {
			t.Fatalf("query %d rows=%d incomplete=%v reasons=%v", i, len(results[i].Rows), results[i].Incomplete, results[i].IncompleteReasons)
		}
	}
}

func TestDeclarationDirectoryAdmissionOrderingAndSiblingRevocation(t *testing.T) {
	ctx := context.Background()
	cat := newTestDeclCatalog(t)
	rootDir := t.TempDir()
	root := Root{ID: "r-dir-ord", Path: rootDir}
	scope := FileScope{Audience: HumanAudience, IncludeHidden: true}

	writeDeclFile(t, rootDir, "denied_dir/secret.go", "DECL function DeniedSym\n")
	writeDeclFile(t, rootDir, "ok_dir/a.go", "DECL function SiblingA\n")
	writeDeclFile(t, rootDir, "ok_dir/b.go", "DECL function SiblingB\n")
	writeDeclFile(t, rootDir, "ok_dir/c.go", "DECL function SiblingC\n")

	// Mid-recheck sibling revocation during EnumerateDeclarations blocks later siblings.
	store, err := cat.Trees.declarationStoreFor("p-dir-ord", root)
	testutil.FailErr(t, "declarationStoreFor", err)
	inRecheck := false
	recheckDirCalls := 0
	store.SetBeforePublish(func([]string) {
		inRecheck = true
	})
	res, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p-dir-ord",
		Root:      root,
		Scope:     scope,
		Extractor: &stubDeclExtractor{version: "dir-ord-v1"},
		AdmitsDir: func(dir string) bool {
			if dir == "denied_dir" {
				return false
			}
			if inRecheck && dir == "ok_dir" {
				recheckDirCalls++
				return recheckDirCalls <= 1
			}
			return true
		},
		Admits: func(rel string) bool {
			if strings.HasPrefix(rel, "denied_dir/") {
				t.Errorf("Admits called for child of denied_dir: %s", rel)
			}
			return true
		},
	})
	testutil.FailErr(t, "EnumerateDeclarations sibling revocation", err)
	if !res.Incomplete || !slices.Contains(res.IncompleteReasons, "authority_revoked") {
		t.Fatalf("expected authority_revoked incomplete result, got incomplete=%v reasons=%v rows=%+v", res.Incomplete, res.IncompleteReasons, res.Rows)
	}
	if len(res.Rows) != 0 {
		t.Fatalf("expected 0 returned rows after ok_dir revocation (no post-revocation leakage), got %+v", res.Rows)
	}
	storedFiles, _ := inspectDeclDBState(t, store.File())
	if _, ok := storedFiles["ok_dir/a.go"]; !ok || len(storedFiles) != 1 {
		t.Fatalf("expected only ok_dir/a.go published before revocation, stored=%v", storedFiles)
	}
}

func (c *TreeStores) declarationStoreFor(projectID string, root Root) (*declindex.Store, error) {
	cleaned, err := cleanRoots([]Root{root})
	if err != nil {
		return nil, err
	}
	root = cleaned[0]
	return c.declManager().StoreFor(rootKey(projectID, root), projectID, root.ID, root.Path)
}
