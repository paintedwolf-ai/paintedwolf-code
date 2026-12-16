package sourcecatalog

import (
	"context"
	"errors"
	"math"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/pagedview"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/sourcescope"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workcount"
)

// passiveWatchWait delegates deadlock protection to the test harness. A
// successful wait still requires actual delivery or index readiness. With
// -timeout=0 the caller's context controls cancellation.
func passiveWatchWait(t *testing.T) time.Duration {
	if deadline, ok := t.Deadline(); ok {
		return time.Until(deadline)
	}
	return time.Duration(math.MaxInt64)
}

func indexStoreCount(cat *Catalog) int {
	cat.Trees.mu.Lock()
	defer cat.Trees.mu.Unlock()
	return len(cat.Trees.trees)
}

func TestPassiveOpenReadyIndexFreshAttachedRootColdToWarmWithoutTreeIndex(t *testing.T) {
	cat, root, startWatch := newTestCatalogWithWatch(t, "r-passive-fresh")
	var watchAttachCalls atomic.Int64
	cat.Trees.watch = func(context.Context, string) {
		watchAttachCalls.Add(1)
	}
	writeDeclFile(t, root.Path, "allowed/a.go", "DECL function AlphaOne\nDECL function AlphaTwo\n")
	writeDeclFile(t, root.Path, "allowed/b.go", "DECL type BetaType\n")
	writeDeclFile(t, root.Path, "denied/secret.go", "DECL function SecretSym\n")
	startWatch()

	ctx := context.Background()
	if r, ok := cat.Trees.openReadyIndex(ctx, "p-fresh", root); ok || r != nil {
		if r != nil {
			_ = r.Close()
		}
		t.Fatal("openReadyIndex returned reader on fresh root with no index store")
	}
	if got := indexStoreCount(cat); got != 0 {
		t.Fatalf("openReadyIndex created %d tree stores, want 0", got)
	}

	walksCompletedBefore := workcount.For("catalog_walks_completed").Count(root.ID)
	walksFullBefore := workcount.For("catalog_walks_full").Count(root.ID)
	writeAdmitsBefore := workcount.For("catalog_write_admissions").Count("acquired")

	ext := &stubDeclExtractor{version: "passive-v1"}
	admits := func(rel string) bool { return strings.HasPrefix(rel, "allowed/") }
	admitsDir := func(rel string) bool { return rel == "allowed" || strings.HasPrefix(rel, "allowed/") }

	// 1. Cold lookup with readtags-style Admits + AdmitsCacheKey scans cold without starting a tree index.
	cold, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID:      "p-fresh",
		Root:           root,
		Scope:          FileScope{IncludeHidden: true},
		Extractor:      ext,
		Admits:         admits,
		AdmitsDir:      admitsDir,
		AdmitsCacheKey: "readtags-allowed-only",
	})
	testutil.FailErr(t, "cold enumerate", err)
	if cold.Incomplete || cold.TreeWalks != 1 || cold.FilesScanned != 2 || len(cold.Rows) != 3 {
		t.Fatalf("cold enumerate = incomplete=%v walks=%d scanned=%d rows=%d",
			cold.Incomplete, cold.TreeWalks, cold.FilesScanned, len(cold.Rows))
	}
	if got := indexStoreCount(cat); got != 0 {
		t.Fatalf("cold enumerate created %d tree stores, want 0", got)
	}
	if got := watchAttachCalls.Load(); got != 0 {
		t.Fatalf("cold enumerate attached %d tree watches, want 0", got)
	}
	if got := workcount.For("catalog_walks_completed").Count(root.ID) - walksCompletedBefore; got != 0 {
		t.Fatalf("tree-index walks completed delta = %d, want 0", got)
	}
	if got := workcount.For("catalog_walks_full").Count(root.ID) - walksFullBefore; got != 0 {
		t.Fatalf("tree-index full walks delta = %d, want 0", got)
	}
	if got := workcount.For("catalog_write_admissions").Count("acquired") - writeAdmitsBefore; got != 0 {
		t.Fatalf("tree-index catalog_write_admissions delta = %d, want 0", got)
	}

	// 2. Repeated lookup with same AdmitsCacheKey hits the zero-walk, zero-scan warm fast path without OpenIndex.
	callsBefore := ext.calls.Load()
	warm, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID:      "p-fresh",
		Root:           root,
		Scope:          FileScope{IncludeHidden: true},
		Prefix:         "Alpha",
		Extractor:      ext,
		Admits:         admits,
		AdmitsDir:      admitsDir,
		AdmitsCacheKey: "readtags-allowed-only",
	})
	testutil.FailErr(t, "warm enumerate", err)
	if warm.Incomplete || warm.TreeWalks != 0 || warm.FilesScanned != 0 || ext.calls.Load() != callsBefore {
		t.Fatalf("warm enumerate = incomplete=%v walks=%d scanned=%d callsDelta=%d",
			warm.Incomplete, warm.TreeWalks, warm.FilesScanned, ext.calls.Load()-callsBefore)
	}
	if len(warm.Rows) != 2 {
		t.Fatalf("warm enumerate rows = %+v, want 2 Alpha* rows", warm.Rows)
	}

	// 3. QueryWarmDeclarationsWithSummary also hits the warm fast path without OpenIndex.
	snap, warmOK, err := cat.Trees.QueryWarmDeclarationsWithSummary(ctx, DeclarationQuery{
		ProjectID:      "p-fresh",
		Root:           root,
		Scope:          FileScope{IncludeHidden: true},
		Prefix:         "Alpha",
		Extractor:      ext,
		Admits:         admits,
		AdmitsDir:      admitsDir,
		AdmitsCacheKey: "readtags-allowed-only",
	}, true, false)
	testutil.FailErr(t, "warm summary without OpenIndex", err)
	if !warmOK {
		t.Fatal("QueryWarmDeclarationsWithSummary returned warmOK=false, want true without OpenIndex")
	}
	defer snap.Close()
	if snap.TotalRows != 3 || len(snap.Rows) != 2 || !snap.Revalidate(ctx) {
		t.Fatalf("warm summary = total=%d rows=%d revalidate=%v", snap.TotalRows, len(snap.Rows), snap.Revalidate(ctx))
	}
	if got := indexStoreCount(cat); got != 0 {
		t.Fatalf("warm lookups created %d tree stores, want 0", got)
	}
	if got := workcount.For("catalog_write_admissions").Count("acquired") - writeAdmitsBefore; got != 0 {
		t.Fatalf("tree-index catalog_write_admissions delta after warm lookups = %d, want 0", got)
	}
}

func TestPassiveOpenReadyIndexReopenedPersistedRootWarmWithoutTreeIndex(t *testing.T) {
	cat1, root, startWatch := newTestCatalogWithWatch(t, "r-passive-reopen")
	treeDir := cat1.Trees.treeDir
	writeDeclFile(t, root.Path, "a.go", "DECL function ReopenAlpha\n")
	writeDeclFile(t, root.Path, "b.go", "DECL function ReopenBeta\n")
	startWatch()

	ctx := context.Background()
	ext1 := &stubDeclExtractor{version: "passive-v1"}

	// Session 1: populate persisted declaration DB without calling OpenIndex.
	cold, err := cat1.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p-reopen",
		Root:      root,
		Scope:     FileScope{IncludeHidden: true},
		Extractor: ext1,
	})
	testutil.FailErr(t, "session1 cold enumerate", err)
	if cold.Incomplete || cold.FilesScanned != 2 {
		t.Fatalf("session1 cold = %+v", cold)
	}
	testutil.FailErr(t, "drain session1", cat1.Drain(ctx))

	// Session 2: fresh Catalog pointing at the same persisted treeDir and watched root.
	cat2 := New()
	cat2.Trees.treeDir = treeDir
	t.Cleanup(func() { testutil.FailErr(t, "drain session2", cat2.Drain(context.Background())) })

	walksBefore := workcount.For("catalog_walks_completed").Count(root.ID)
	writeAdmitsBefore := workcount.For("catalog_write_admissions").Count("acquired")
	ext2 := &stubDeclExtractor{version: "passive-v1"}

	// First lookup after reopen verifies persisted rows (0 files scanned) and establishes watched snapshot.
	reopen1, err := cat2.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p-reopen",
		Root:      root,
		Scope:     FileScope{IncludeHidden: true},
		Extractor: ext2,
	})
	testutil.FailErr(t, "session2 first enumerate", err)
	if reopen1.Incomplete || reopen1.TreeWalks != 1 || reopen1.FilesScanned != 0 || reopen1.FilesReused != 2 || ext2.calls.Load() != 0 {
		t.Fatalf("session2 first = incomplete=%v walks=%d scanned=%d reused=%d calls=%d",
			reopen1.Incomplete, reopen1.TreeWalks, reopen1.FilesScanned, reopen1.FilesReused, ext2.calls.Load())
	}

	// Second lookup after reopen hits the zero-walk, zero-scan warm fast path without OpenIndex.
	reopen2, err := cat2.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p-reopen",
		Root:      root,
		Scope:     FileScope{IncludeHidden: true},
		Name:      "ReopenAlpha",
		Extractor: ext2,
	})
	testutil.FailErr(t, "session2 second enumerate", err)
	if reopen2.Incomplete || reopen2.TreeWalks != 0 || reopen2.FilesScanned != 0 || ext2.calls.Load() != 0 || len(reopen2.Rows) != 1 {
		t.Fatalf("session2 second = incomplete=%v walks=%d scanned=%d calls=%d rows=%+v",
			reopen2.Incomplete, reopen2.TreeWalks, reopen2.FilesScanned, ext2.calls.Load(), reopen2.Rows)
	}

	// QueryWarmDeclarationsWithSummary also succeeds without OpenIndex.
	snap, warmOK, err := cat2.Trees.QueryWarmDeclarationsWithSummary(ctx, DeclarationQuery{
		ProjectID: "p-reopen",
		Root:      root,
		Scope:     FileScope{IncludeHidden: true},
		Prefix:    "Reopen",
		Extractor: ext2,
	}, false, false)
	testutil.FailErr(t, "session2 warm summary", err)
	if !warmOK {
		t.Fatal("session2 QueryWarmDeclarationsWithSummary returned warmOK=false, want true")
	}
	defer snap.Close()
	if snap.TotalRows != 2 || len(snap.Rows) != 2 || !snap.Revalidate(ctx) {
		t.Fatalf("session2 warm summary = total=%d rows=%d revalidate=%v", snap.TotalRows, len(snap.Rows), snap.Revalidate(ctx))
	}
	if got := indexStoreCount(cat2); got != 0 {
		t.Fatalf("reopened root created %d tree stores, want 0", got)
	}
	if got := workcount.For("catalog_walks_completed").Count(root.ID) - walksBefore; got != 0 {
		t.Fatalf("reopened root tree-index walks delta = %d, want 0", got)
	}
	if got := workcount.For("catalog_write_admissions").Count("acquired") - writeAdmitsBefore; got != 0 {
		t.Fatalf("reopened root catalog_write_admissions delta = %d, want 0", got)
	}
}

func TestPassiveOpenReadyIndexDirtyEditRevokedAuthorityDetachedAndReplacedRoot(t *testing.T) {
	t.Run("dirty edit invalidates watched warm snapshot", checkPassiveDirtyEdit)
	t.Run("revoked authority never leaks cached declarations", checkPassiveRevokedAuthority)
	t.Run("detached and replaced root never leaks or starts background work on replacement", checkPassiveReplacement)
}

func checkPassiveDirtyEdit(t *testing.T) {
	ctx := context.Background()
	cat, root, startWatch := newTestCatalogWithWatch(t, "r-passive-dirty")
	writeDeclFile(t, root.Path, "a.go", "DECL function OldName\n")
	startWatch()

	ext := &stubDeclExtractor{version: "passive-v1"}
	_, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p-dirty",
		Root:      root,
		Scope:     FileScope{IncludeHidden: true},
		Extractor: ext,
	})
	testutil.FailErr(t, "initial enumerate", err)

	snap, warmOK, err := cat.Trees.QueryWarmDeclarationsWithSummary(ctx, DeclarationQuery{
		ProjectID: "p-dirty",
		Root:      root,
		Scope:     FileScope{IncludeHidden: true},
		Prefix:    "Old",
		Extractor: ext,
	}, false, false)
	testutil.FailErr(t, "warm summary before edit", err)
	if !warmOK {
		t.Fatal("expected warm summary before edit")
	}
	defer snap.Close()

	// Mutate file and signal invalidation deterministically.
	writeDeclFile(t, root.Path, "a.go", "DECL function NewName\n")
	// Drain the real edit before signaling the explicit invalidation. A
	// delayed observer would correctly revoke the rebuilt warm result.
	if status := repochange.SettleRootStatus(t.Context(), root.Path, passiveWatchWait(t)); status != repochange.SettleQuiet {
		t.Fatalf("settle dirty edit watcher delivery: %v", status)
	}
	repochange.Advance(root.Path)
	cat.InvalidateRoot(root.Path, "a.go")

	if snap.Revalidate(ctx) {
		t.Fatal("warm summary Revalidate returned true after dirty edit")
	}

	after, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p-dirty",
		Root:      root,
		Scope:     FileScope{IncludeHidden: true},
		Extractor: ext,
	})
	testutil.FailErr(t, "enumerate after dirty edit", err)
	if len(after.Rows) != 1 || after.Rows[0].Name != "NewName" {
		t.Fatalf("after dirty edit rows = %+v, want [NewName]", after.Rows)
	}
	if got := indexStoreCount(cat); got != 0 {
		t.Fatalf("dirty edit recovery created %d tree stores, want 0", got)
	}

	// Subsequent lookup re-enters warm fast path.
	callsBefore := ext.calls.Load()
	rewarmed, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p-dirty",
		Root:      root,
		Scope:     FileScope{IncludeHidden: true},
		Name:      "NewName",
		Extractor: ext,
	})
	testutil.FailErr(t, "rewarmed enumerate", err)
	if rewarmed.TreeWalks != 0 || rewarmed.FilesScanned != 0 || ext.calls.Load() != callsBefore || len(rewarmed.Rows) != 1 {
		t.Fatalf("rewarmed = walks=%d scanned=%d callsDelta=%d rows=%+v",
			rewarmed.TreeWalks, rewarmed.FilesScanned, ext.calls.Load()-callsBefore, rewarmed.Rows)
	}
}

func checkPassiveRevokedAuthority(t *testing.T) {
	ctx := context.Background()
	cat, root, startWatch := newTestCatalogWithWatch(t, "r-passive-revoke")
	writeDeclFile(t, root.Path, "public/a.go", "DECL function PublicSym\n")
	writeDeclFile(t, root.Path, "secret/b.go", "DECL function SecretSym\n")
	startWatch()

	ext := &stubDeclExtractor{version: "passive-v1"}
	allowAll := func(string) bool { return true }
	_, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID:      "p-revoke",
		Root:           root,
		Scope:          FileScope{IncludeHidden: true},
		Extractor:      ext,
		Admits:         allowAll,
		AdmitsCacheKey: "scope-all",
	})
	testutil.FailErr(t, "warm broad enumerate", err)

	// Revoke secret/b.go.
	allowPublicOnly := func(rel string) bool { return strings.HasPrefix(rel, "public/") }
	res, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID:      "p-revoke",
		Root:           root,
		Scope:          FileScope{IncludeHidden: true},
		Extractor:      ext,
		Admits:         allowPublicOnly,
		AdmitsCacheKey: "scope-public",
	})
	testutil.FailErr(t, "revoked enumerate", err)
	if len(res.Rows) != 1 || res.Rows[0].Name != "PublicSym" {
		t.Fatalf("revoked enumerate leaked rows: %+v", res.Rows)
	}

	// QueryWarmDeclarationsWithSummary must decline when decl_files contains an unadmitted file.
	snap, warmOK, err := cat.Trees.QueryWarmDeclarationsWithSummary(ctx, DeclarationQuery{
		ProjectID:      "p-revoke",
		Root:           root,
		Scope:          FileScope{IncludeHidden: true},
		Prefix:         "Secret",
		Extractor:      ext,
		Admits:         allowPublicOnly,
		AdmitsCacheKey: "scope-public",
	}, false, false)
	testutil.FailErr(t, "revoked warm summary", err)
	if warmOK {
		snap.Close()
		t.Fatal("QueryWarmDeclarationsWithSummary succeeded despite unadmitted file in store")
	}
}

func checkPassiveReplacement(t *testing.T) {
	ctx := t.Context()
	cat, root, startWatch := newTestCatalogWithWatch(t, "r-passive-detach")
	writeDeclFile(t, root.Path, "a.go", "DECL function DetachedSym\n")
	startWatch()

	// Build a ready tree-index store first.
	testutil.WaitFor(t, "ready watched index before detach", func() bool {
		r, _, oErr := cat.Trees.OpenIndex(ctx, "p-detach", root, passiveWatchWait(t))
		if oErr != nil || r == nil {
			return false
		}
		p, frontier, pErr := r.ValidateScopeCoverage(ctx, ".")
		_ = r.Close()
		return pErr == nil && p.Clean() && len(frontier) == 0
	})

	// Passive openReadyIndex succeeds while store is live and complete.
	r, ok := cat.Trees.openReadyIndex(ctx, "p-detach", root)
	if !ok || r == nil {
		t.Fatal("openReadyIndex failed on ready live store")
	}
	_ = r.Close()

	// Fence the root binding: openReadyIndex must return false and EnumerateDeclarations must fail expired.
	releaseFence, err := cat.Trees.FenceBindings(ctx, "p-detach", []string{root.Path})
	testutil.FailErr(t, "fence bindings", err)
	if r2, ok2 := cat.Trees.openReadyIndex(ctx, "p-detach", root); ok2 || r2 != nil {
		if r2 != nil {
			_ = r2.Close()
		}
		t.Fatal("openReadyIndex succeeded on fenced root")
	}
	ext := &stubDeclExtractor{version: "passive-v1"}
	if _, enumErr := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p-detach",
		Root:      root,
		Extractor: ext,
	}); !errors.Is(enumErr, pagedview.ErrExpired) {
		t.Fatalf("EnumerateDeclarations on fenced root err = %v, want ErrExpired", enumErr)
	}
	releaseFence()

	// Detach the root completely.
	testutil.FailErr(t, "release tree root", cat.Trees.ReleaseTreeRoot(ctx, root.Path))
	if r3, ok3 := cat.Trees.openReadyIndex(ctx, "p-detach", root); ok3 || r3 != nil {
		if r3 != nil {
			_ = r3.Close()
		}
		t.Fatal("openReadyIndex succeeded after ReleaseTreeRoot")
	}

	// Install a fresh, unstarted replacement indexStore under the same canonical key.
	cleaned, err := cleanRoots([]Root{root})
	testutil.FailErr(t, "clean root", err)
	key := indexStoreKey("p-detach", cleaned[0])
	replacement := &indexStore{
		stores: cat.Trees,
		storeCore: storeCore{
			instance:  pageCacheSerial.Add(1),
			projectID: "p-detach",
			root:      cleaned[0],
			full:      true,
			lastUsed:  time.Now(),
		},
	}
	cat.Trees.mu.Lock()
	cat.Trees.trees[key] = replacement
	cat.Trees.mu.Unlock()

	walksBefore := workcount.For("catalog_walks_completed").Count(root.ID)
	writeAdmitsBefore := workcount.For("catalog_write_admissions").Count("acquired")

	// Passive openReadyIndex and EnumerateDeclarations must NOT start background work on replacement.
	if r4, ok4 := cat.Trees.openReadyIndex(ctx, "p-detach", root); ok4 || r4 != nil {
		if r4 != nil {
			_ = r4.Close()
		}
		t.Fatal("openReadyIndex succeeded on unstarted replacement store")
	}
	res, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p-detach",
		Root:      root,
		Scope:     FileScope{IncludeHidden: true},
		Extractor: ext,
	})
	testutil.FailErr(t, "enumerate with unstarted replacement store", err)
	if res.Incomplete || len(res.Rows) != 1 || res.Rows[0].Name != "DetachedSym" {
		t.Fatalf("enumerate with replacement store = %+v", res)
	}

	replacement.mu.Lock()
	started := replacement.building || replacement.status.State != ""
	replacement.mu.Unlock()
	if started {
		t.Fatal("passive openReadyIndex started background work on replacement indexStore")
	}
	if got := workcount.For("catalog_walks_completed").Count(root.ID) - walksBefore; got != 0 {
		t.Fatalf("replacement store tree-index walks delta = %d, want 0", got)
	}
	if got := workcount.For("catalog_write_admissions").Count("acquired") - writeAdmitsBefore; got != 0 {
		t.Fatalf("replacement store catalog_write_admissions delta = %d, want 0", got)
	}
}

func TestPassiveOpenReadyIndexIndependentCatalogDiscoveryBeforeAndAfter(t *testing.T) {
	ctx := t.Context()

	t.Run("declaration lookups before OpenIndex and OpenPathCandidates", func(t *testing.T) {
		cat, root, startWatch := newTestCatalogWithWatch(t, "r-passive-before")
		writeDeclFile(t, root.Path, "pkg/alpha.go", "DECL function Alpha\n")
		writeDeclFile(t, root.Path, "pkg/beta.go", "DECL function Beta\n")
		startWatch()

		ext := &stubDeclExtractor{version: "passive-v1"}
		cold, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
			ProjectID: "p-before",
			Root:      root,
			Scope:     FileScope{IncludeHidden: true},
			Extractor: ext,
		})
		testutil.FailErr(t, "cold enumerate before OpenIndex", err)
		if cold.Incomplete || len(cold.Rows) != 2 || indexStoreCount(cat) != 0 {
			t.Fatalf("cold before OpenIndex = incomplete=%v rows=%d stores=%d",
				cold.Incomplete, len(cold.Rows), indexStoreCount(cat))
		}

		// Independent catalog discovery starts and completes normally afterward.
		testutil.WaitFor(t, "OpenIndex completes after declaration lookups", func() bool {
			r, _, oErr := cat.Trees.OpenIndex(ctx, "p-before", root, passiveWatchWait(t))
			if oErr != nil || r == nil {
				return false
			}
			p, frontier, pErr := r.ValidateScopeCoverage(ctx, ".")
			_ = r.Close()
			return pErr == nil && p.Clean() && len(frontier) == 0
		})

		it, _, err := cat.Trees.OpenPathCandidates(ctx, "p-before", root, passiveWatchWait(t), PathCandidateQuery{
			Scope: FileScope{IncludeHidden: true},
			Kinds: []EntryKind{EntryKindRegular},
		})
		testutil.FailErr(t, "OpenPathCandidates after declaration lookups", err)
		defer func() { _ = it.Close() }()
		candidates := collectAllCandidates(t, ctx, it)
		if len(candidates) != 2 {
			t.Fatalf("OpenPathCandidates count = %d, want 2 (%+v)", len(candidates), candidates)
		}

		// Passive openReadyIndex now sees the ready store.
		r, ok := cat.Trees.openReadyIndex(ctx, "p-before", root)
		if !ok || r == nil {
			t.Fatal("openReadyIndex returned false after OpenIndex completed")
		}
		_ = r.Close()

		// Subsequent declaration lookup reuses persisted rows with zero tree walks and zero file scans.
		callsBefore := ext.calls.Load()
		warm, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
			ProjectID: "p-before",
			Root:      root,
			Scope:     FileScope{IncludeHidden: true},
			Name:      "Alpha",
			Extractor: ext,
		})
		testutil.FailErr(t, "warm enumerate after OpenIndex", err)
		if warm.Incomplete || warm.TreeWalks != 0 || warm.FilesScanned != 0 || ext.calls.Load() != callsBefore || len(warm.Rows) != 1 {
			t.Fatalf("warm after OpenIndex = incomplete=%v walks=%d scanned=%d callsDelta=%d rows=%+v",
				warm.Incomplete, warm.TreeWalks, warm.FilesScanned, ext.calls.Load()-callsBefore, warm.Rows)
		}
	})

	t.Run("OpenIndex before declaration lookups", func(t *testing.T) {
		cat, root, startWatch := newTestCatalogWithWatch(t, "r-passive-after")
		writeDeclFile(t, root.Path, "pkg/gamma.go", "DECL function Gamma\n")
		startWatch()

		testutil.WaitFor(t, "OpenIndex completes before declaration lookups", func() bool {
			r, _, oErr := cat.Trees.OpenIndex(ctx, "p-after", root, passiveWatchWait(t))
			if oErr != nil || r == nil {
				return false
			}
			p, frontier, pErr := r.ValidateScopeCoverage(ctx, ".")
			_ = r.Close()
			return pErr == nil && p.Clean() && len(frontier) == 0
		})

		ext := &stubDeclExtractor{version: "passive-v1"}
		cold, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
			ProjectID: "p-after",
			Root:      root,
			Scope:     FileScope{IncludeHidden: true},
			Extractor: ext,
		})
		testutil.FailErr(t, "cold enumerate with ready index", err)
		if cold.Incomplete || cold.TreeWalks != 0 || cold.FilesScanned != 1 || len(cold.Rows) != 1 {
			t.Fatalf("cold with ready index = incomplete=%v walks=%d scanned=%d rows=%+v",
				cold.Incomplete, cold.TreeWalks, cold.FilesScanned, cold.Rows)
		}

		it, _, err := cat.Trees.OpenPathCandidates(ctx, "p-after", root, passiveWatchWait(t), PathCandidateQuery{
			Scope: FileScope{IncludeHidden: true},
			Kinds: []EntryKind{EntryKindRegular},
		})
		testutil.FailErr(t, "OpenPathCandidates after ready declaration lookup", err)
		defer func() { _ = it.Close() }()
		candidates := collectAllCandidates(t, ctx, it)
		if len(candidates) != 1 || candidates[0].Path != "pkg/gamma.go" {
			t.Fatalf("OpenPathCandidates = %+v, want [pkg/gamma.go]", candidates)
		}
	})
}

type staticScopeProvider struct {
	scope *sourcescope.Scope
}

func (p staticScopeProvider) Catalog(context.Context, string) *sourcescope.Scope { return p.scope }

func TestPassiveOpenReadyIndexInvalidationRacingPublicationNeverResurrectsProof(t *testing.T) {
	cat, root, startWatch := newTestCatalogWithWatch(t, "r-passive-race-pub")
	writeDeclFile(t, root.Path, "a.go", "DECL function InitialSym\n")
	startWatch()

	ctx := context.Background()
	store, err := cat.Trees.declarationStoreFor("p-race-pub", root)
	testutil.FailErr(t, "declarationStoreFor", err)

	// Race a real edit and explicit invalidation against publication. The
	// declindex store test separately isolates the guard at a fixed epoch.
	var fired atomic.Bool
	store.SetBeforeRecordWatched(func() {
		if fired.CompareAndSwap(false, true) {
			writeDeclFile(t, root.Path, "a.go", "DECL function RacedSym\n")
			cat.InvalidateRoot(root.Path, "a.go")
		}
	})
	t.Cleanup(func() { store.SetBeforeRecordWatched(nil) })

	ext := &stubDeclExtractor{version: "passive-v1"}
	first, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p-race-pub",
		Root:      root,
		Scope:     FileScope{IncludeHidden: true},
		Extractor: ext,
	})
	testutil.FailErr(t, "first enumerate with racing invalidation", err)
	if !fired.Load() {
		t.Fatal("beforeRecordWatched hook did not fire")
	}
	if first.Incomplete || len(first.Rows) != 1 || first.Rows[0].Name != "InitialSym" {
		t.Fatalf("first enumerate = %+v, want [InitialSym]", first)
	}

	// Because invalidation raced publication, no watched snapshot was stored.
	if snap, warmOK, wErr := cat.Trees.QueryWarmDeclarationsWithSummary(ctx, DeclarationQuery{
		ProjectID: "p-race-pub",
		Root:      root,
		Scope:     FileScope{IncludeHidden: true},
		Prefix:    "Initial",
		Extractor: ext,
	}, false, false); wErr != nil {
		testutil.FailErr(t, "warm summary after racing invalidation", wErr)
	} else if warmOK {
		snap.Close()
		t.Fatal("QueryWarmDeclarationsWithSummary succeeded despite invalidation racing publication")
	}

	// Only after rejection, let the real observer finish its own invalidation
	// before rebuilding. A later observer would correctly revoke recovery.
	if status := repochange.SettleRootStatus(t.Context(), root.Path, passiveWatchWait(t)); status != repochange.SettleQuiet {
		t.Fatalf("settle publication race edit: %v", status)
	}
	// Next EnumerateDeclarations must NOT hit the fast warm path; it re-walks and sees RacedSym.
	second, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p-race-pub",
		Root:      root,
		Scope:     FileScope{IncludeHidden: true},
		Extractor: ext,
	})
	testutil.FailErr(t, "second enumerate after racing invalidation", err)
	if second.TreeWalks != 1 || len(second.Rows) != 1 || second.Rows[0].Name != "RacedSym" {
		t.Fatalf("second enumerate = walks=%d rows=%+v, want walks=1 [RacedSym]", second.TreeWalks, second.Rows)
	}

	// Now warm summary succeeds, and a subsequent InvalidateRoot WITHOUT epoch advance
	// must atomically fail Revalidate under s.mu.
	snap, warmOK, err := cat.Trees.QueryWarmDeclarationsWithSummary(ctx, DeclarationQuery{
		ProjectID: "p-race-pub",
		Root:      root,
		Scope:     FileScope{IncludeHidden: true},
		Prefix:    "Raced",
		Extractor: ext,
	}, false, false)
	testutil.FailErr(t, "warm summary after recovery", err)
	if !warmOK {
		t.Fatal("expected warm summary after recovery")
	}
	defer snap.Close()
	if !snap.Revalidate(ctx) {
		t.Fatal("expected Revalidate=true before invalidation")
	}
	cat.InvalidateRoot(root.Path, "a.go")
	if snap.Revalidate(ctx) {
		t.Fatal("Revalidate returned true after racing InvalidateRoot without epoch advance")
	}
}

func TestPassiveOpenReadyIndexIgnoreAndBoundaryChangesWithoutSourceEdits(t *testing.T) {
	ctx := context.Background()

	t.Run("gitignore edit invalidates watched snapshot without source edits", func(t *testing.T) {
		cat, root, startWatch := newTestCatalogWithWatch(t, "r-passive-gitignore")
		writeDeclFile(t, root.Path, "a.go", "DECL function KeepSym\n")
		writeDeclFile(t, root.Path, "gen/b.go", "DECL function GenSym\n")
		startWatch()

		ext := &stubDeclExtractor{version: "passive-v1"}
		_, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
			ProjectID: "p-gitignore",
			Root:      root,
			Scope:     FileScope{IncludeHidden: true},
			Extractor: ext,
		})
		testutil.FailErr(t, "initial enumerate", err)

		snap, warmOK, err := cat.Trees.QueryWarmDeclarationsWithSummary(ctx, DeclarationQuery{
			ProjectID: "p-gitignore",
			Root:      root,
			Scope:     FileScope{IncludeHidden: true},
			Prefix:    "Keep",
			Extractor: ext,
		}, false, false)
		testutil.FailErr(t, "warm summary before gitignore edit", err)
		if !warmOK {
			t.Fatal("expected warm summary before .gitignore edit")
		}
		defer snap.Close()

		// Edit .gitignore ONLY — do not touch a.go or gen/b.go.
		writeDeclFile(t, root.Path, ".gitignore", "gen/\n")
		cat.InvalidateRoot(root.Path, ".gitignore")

		if snap.Revalidate(ctx) {
			t.Fatal("Revalidate returned true after .gitignore edit")
		}
		after, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
			ProjectID: "p-gitignore",
			Root:      root,
			Scope:     FileScope{IncludeHidden: true},
			Extractor: ext,
		})
		testutil.FailErr(t, "enumerate after gitignore edit", err)
		if after.TreeWalks != 1 {
			t.Fatalf("after .gitignore edit TreeWalks = %d, want 1", after.TreeWalks)
		}
		if got := indexStoreCount(cat); got != 0 {
			t.Fatalf("gitignore invalidation created %d tree stores, want 0", got)
		}
	})

	t.Run("boundary policy change invalidates watched snapshot without filesystem edits", func(t *testing.T) {
		cat, root, startWatch := newTestCatalogWithWatch(t, "r-passive-boundary")
		writeDeclFile(t, root.Path, "a.go", "DECL function KeepSym\n")
		writeDeclFile(t, root.Path, "gen/b.go", "DECL function GenSym\n")
		startWatch()

		cfg, err := sourcescope.DefaultConfig()
		testutil.FailErr(t, "default sourcescope config", err)
		scopeAll := sourcescope.New(root.Path, sourcescope.Options{Plane: cfg.Catalog})
		drainAll := cat.SetScopes(staticScopeProvider{scope: scopeAll})
		t.Cleanup(func() { _ = drainAll(context.Background()) })

		ext := &stubDeclExtractor{version: "passive-v1"}
		first, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
			ProjectID: "p-boundary",
			Root:      root,
			Scope:     FileScope{IncludeHidden: true},
			Extractor: ext,
		})
		testutil.FailErr(t, "enumerate under broad boundary", err)
		if len(first.Rows) != 2 {
			t.Fatalf("broad boundary rows = %+v, want 2", first.Rows)
		}

		snap, warmOK, err := cat.Trees.QueryWarmDeclarationsWithSummary(ctx, DeclarationQuery{
			ProjectID: "p-boundary",
			Root:      root,
			Scope:     FileScope{IncludeHidden: true},
			Prefix:    "Gen",
			Extractor: ext,
		}, false, false)
		testutil.FailErr(t, "warm summary before boundary change", err)
		if !warmOK {
			t.Fatal("expected warm summary before boundary change")
		}
		defer snap.Close()

		// Change boundary policy in-memory to exclude gen/ with ZERO filesystem edits.
		planeOmitGen := cfg.Catalog
		planeOmitGen.BoundaryDirectories = append(append([]string(nil), cfg.Catalog.BoundaryDirectories...), "gen")
		scopeOmitGen := sourcescope.New(root.Path, sourcescope.Options{
			Plane: planeOmitGen,
		})
		drainOmit := cat.SetScopes(staticScopeProvider{scope: scopeOmitGen})
		t.Cleanup(func() { _ = drainOmit(context.Background()) })

		if snap.Revalidate(ctx) {
			t.Fatal("Revalidate returned true after boundary policy change")
		}

		after, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
			ProjectID: "p-boundary",
			Root:      root,
			Scope:     FileScope{IncludeHidden: true},
			Extractor: ext,
		})
		testutil.FailErr(t, "enumerate after boundary change", err)
		if after.TreeWalks != 1 || len(after.Rows) != 1 || after.Rows[0].Name != "KeepSym" {
			t.Fatalf("after boundary change = walks=%d rows=%+v, want walks=1 [KeepSym]", after.TreeWalks, after.Rows)
		}
	})
}

func TestPassiveOpenReadyIndexInterleavedNarrowerAndBroaderAuthority(t *testing.T) {
	cat, root, startWatch := newTestCatalogWithWatch(t, "r-passive-interleave")
	writeDeclFile(t, root.Path, "public/a.go", "DECL function PublicSym\n")
	writeDeclFile(t, root.Path, "secret/b.go", "DECL function SecretSym\n")
	startWatch()

	ctx := context.Background()
	ext := &stubDeclExtractor{version: "passive-v1"}
	narrowAdmits := func(rel string) bool { return strings.HasPrefix(rel, "public/") }
	narrowAdmitsDir := func(rel string) bool { return rel == "public" || strings.HasPrefix(rel, "public/") }

	// 1. Cold narrower lookup skips secret/b.go -> records scoped watched snapshot (completeRoot=false).
	narrow1, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID:      "p-interleave",
		Root:           root,
		Scope:          FileScope{IncludeHidden: true},
		Extractor:      ext,
		Admits:         narrowAdmits,
		AdmitsDir:      narrowAdmitsDir,
		AdmitsCacheKey: "narrow",
	})
	testutil.FailErr(t, "narrow cold", err)
	if narrow1.TreeWalks != 1 || len(narrow1.Rows) != 1 || narrow1.Rows[0].Name != "PublicSym" {
		t.Fatalf("narrow1 = walks=%d rows=%+v", narrow1.TreeWalks, narrow1.Rows)
	}

	// 2. Repeated narrower lookup hits warm fast path (TreeWalks=0, FilesScanned=0).
	narrow2, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID:      "p-interleave",
		Root:           root,
		Scope:          FileScope{IncludeHidden: true},
		Name:           "PublicSym",
		Extractor:      ext,
		Admits:         narrowAdmits,
		AdmitsDir:      narrowAdmitsDir,
		AdmitsCacheKey: "narrow",
	})
	testutil.FailErr(t, "narrow warm", err)
	if narrow2.TreeWalks != 0 || narrow2.FilesScanned != 0 || len(narrow2.Rows) != 1 {
		t.Fatalf("narrow2 = walks=%d scanned=%d rows=%+v", narrow2.TreeWalks, narrow2.FilesScanned, narrow2.Rows)
	}

	// 3. Interleaved broader lookup (Admits=nil) MUST NOT reuse the narrow snapshot:
	//    it walks, scans secret/b.go, returns both symbols, and upgrades to completeRoot=true.
	broad1, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p-interleave",
		Root:      root,
		Scope:     FileScope{IncludeHidden: true},
		Extractor: ext,
	})
	testutil.FailErr(t, "broad interleaved", err)
	if broad1.TreeWalks != 1 || broad1.FilesScanned != 1 || len(broad1.Rows) != 2 {
		t.Fatalf("broad1 = walks=%d scanned=%d rows=%+v, want walks=1 scanned=1 rows=2",
			broad1.TreeWalks, broad1.FilesScanned, broad1.Rows)
	}

	// 4. Subsequent broader lookup AND narrower lookup BOTH hit the warm fast path
	//    with zero walks, zero scans, and zero leakage of SecretSym to narrow caller.
	callsBefore := ext.calls.Load()
	broad2, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p-interleave",
		Root:      root,
		Scope:     FileScope{IncludeHidden: true},
		Name:      "SecretSym",
		Extractor: ext,
	})
	testutil.FailErr(t, "broad warm", err)
	if broad2.TreeWalks != 0 || broad2.FilesScanned != 0 || ext.calls.Load() != callsBefore || len(broad2.Rows) != 1 {
		t.Fatalf("broad2 = walks=%d scanned=%d rows=%+v", broad2.TreeWalks, broad2.FilesScanned, broad2.Rows)
	}

	narrow3, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID:      "p-interleave",
		Root:           root,
		Scope:          FileScope{IncludeHidden: true},
		Extractor:      ext,
		Admits:         narrowAdmits,
		AdmitsDir:      narrowAdmitsDir,
		AdmitsCacheKey: "narrow",
	})
	testutil.FailErr(t, "narrow warm after broad", err)
	if narrow3.TreeWalks != 0 || narrow3.FilesScanned != 0 || ext.calls.Load() != callsBefore {
		t.Fatalf("narrow3 = walks=%d scanned=%d callsDelta=%d",
			narrow3.TreeWalks, narrow3.FilesScanned, ext.calls.Load()-callsBefore)
	}
	if len(narrow3.Rows) != 1 || narrow3.Rows[0].Name != "PublicSym" {
		t.Fatalf("narrow3 leaked secret symbol: %+v", narrow3.Rows)
	}
	if got := indexStoreCount(cat); got != 0 {
		t.Fatalf("interleaved authority lookups created %d tree stores, want 0", got)
	}
}

type sequenceScopeProvider struct {
	calls  atomic.Int64
	first  *sourcescope.Scope
	others *sourcescope.Scope
}

func (p *sequenceScopeProvider) Catalog(context.Context, string) *sourcescope.Scope {
	if p.calls.Add(1) == 1 {
		return p.first
	}
	return p.others
}

func TestPassiveOpenReadyIndexPolicyExpansionBetweenToDeclQueryAndWatchState(t *testing.T) {
	cat, root, startWatch := newTestCatalogWithWatch(t, "r-passive-policy-race")
	writeDeclFile(t, root.Path, "a.go", "DECL function KeepSym\n")
	writeDeclFile(t, root.Path, "gen/b.go", "DECL function GenSym\n")
	startWatch()

	cfg, err := sourcescope.DefaultConfig()
	testutil.FailErr(t, "default sourcescope config", err)
	planeOmitGen := cfg.Catalog
	planeOmitGen.BoundaryDirectories = append(append([]string(nil), cfg.Catalog.BoundaryDirectories...), "gen")
	scopeOmitGen := sourcescope.New(root.Path, sourcescope.Options{
		Plane: planeOmitGen,
	})
	scopeAll := sourcescope.New(root.Path, sourcescope.Options{Plane: cfg.Catalog})

	// 1st Catalog() call (inside toDeclQuery) returns restrictive scopeOmitGen;
	// 2nd+ calls (inside WatchState and subsequent queries) return expanded scopeAll.
	provider := &sequenceScopeProvider{first: scopeOmitGen, others: scopeAll}
	drain := cat.SetScopes(provider)
	t.Cleanup(func() { _ = drain(context.Background()) })

	ctx := context.Background()
	ext := &stubDeclExtractor{version: "passive-v1"}

	// First call walks with restrictive Boundary (omitting gen/), while WatchState
	// observes expanded scopeAll -> WatchState must return Valid=false and MUST NOT
	// certify the incomplete walk under scopeAll.
	first, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p-policy-race",
		Root:      root,
		Scope:     FileScope{IncludeHidden: true},
		Extractor: ext,
	})
	testutil.FailErr(t, "first enumerate across policy expansion", err)
	if first.TreeWalks != 1 || len(first.Rows) != 1 || first.Rows[0].Name != "KeepSym" {
		t.Fatalf("first enumerate = walks=%d rows=%+v, want walks=1 [KeepSym]", first.TreeWalks, first.Rows)
	}

	// Fresh caller under expanded scopeAll must NOT reuse the incomplete snapshot;
	// it must walk, scan gen/b.go, and return both KeepSym and GenSym.
	second, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p-policy-race",
		Root:      root,
		Scope:     FileScope{IncludeHidden: true},
		Extractor: ext,
	})
	testutil.FailErr(t, "second enumerate under expanded policy", err)
	if second.TreeWalks != 1 || second.FilesScanned != 1 || len(second.Rows) != 2 {
		t.Fatalf("second enumerate = walks=%d scanned=%d rows=%+v, want walks=1 scanned=1 rows=2",
			second.TreeWalks, second.FilesScanned, second.Rows)
	}

	// Now that the expanded policy walk completed cleanly, the next lookup hits warm.
	callsBefore := ext.calls.Load()
	third, err := cat.Trees.EnumerateDeclarations(ctx, DeclarationQuery{
		ProjectID: "p-policy-race",
		Root:      root,
		Scope:     FileScope{IncludeHidden: true},
		Name:      "GenSym",
		Extractor: ext,
	})
	testutil.FailErr(t, "third warm enumerate under expanded policy", err)
	if third.TreeWalks != 0 || third.FilesScanned != 0 || ext.calls.Load() != callsBefore || len(third.Rows) != 1 {
		t.Fatalf("third enumerate = walks=%d scanned=%d callsDelta=%d rows=%+v",
			third.TreeWalks, third.FilesScanned, ext.calls.Load()-callsBefore, third.Rows)
	}
}

func TestPassiveNestedDeclarationProofTracksBothEpochs(t *testing.T) {
	t.Run("passive", func(t *testing.T) { checkNestedDeclarationProof(t, false) })
	t.Run("existing_catalog", func(t *testing.T) { checkNestedDeclarationProof(t, true) })
}

func checkNestedDeclarationProof(t *testing.T, existing bool) {
	cat, root, start := newTestCatalogWithWatch(t, "parent")
	writeDeclFile(t, root.Path, "nested/a.go", "DECL function Initial\n")
	start()
	// Exercise the real parent watcher before testing ordered epochs. Its
	// callbacks must drain before a lookup can assert a stable warm proof.
	before := repochange.CurrentEpoch(root.Path)
	writeDeclFile(t, root.Path, "nested/a.go", "DECL function Symbol\n")
	if status := repochange.SettleRootStatus(t.Context(), root.Path, passiveWatchWait(t)); status != repochange.SettleQuiet || repochange.EpochCurrent(root.Path, before) {
		t.Fatalf("nested edit did not settle with an advanced parent epoch: status=%v before=%+v after=%+v", status, before, repochange.CurrentEpoch(root.Path))
	}
	inner := Root{ID: "nested", Path: filepath.Join(root.Path, "nested"), Within: root.Path}
	q := DeclarationQuery{Root: inner, ProjectID: "nested-project", Name: "Symbol", Extractor: &stubDeclExtractor{version: "nested-v1"}}
	if existing {
		testutil.WaitFor(t, "nested catalog ready", func() bool {
			idx, _, e := cat.Trees.OpenIndex(t.Context(), q.ProjectID, inner, passiveWatchWait(t))
			if idx == nil || e != nil {
				return false
			}
			defer func() { _ = idx.Close() }()
			return idx.Status.Complete
		})
		direct := inner
		direct.Within = ""
		if idx, ok := cat.Trees.openReadyIndex(t.Context(), q.ProjectID, direct); ok || idx != nil {
			if idx != nil {
				_ = idx.Close()
			}
			t.Fatal("attached query reused a scoped catalog from another watch root")
		}
	}
	wantLine := 1
	lookup := func(walks int) {
		t.Helper()
		r, err := cat.Trees.EnumerateDeclarations(t.Context(), q)
		testutil.FailErr(t, "nested lookup", err)
		if r.Incomplete || len(r.Rows) != 1 || r.Rows[0].Line != wantLine || r.TreeWalks != walks {
			t.Fatalf("nested result %+v, want %d walks", r, walks)
		}
	}
	lookup(1)
	// A parent change can advance the epoch first, then deliver its
	// observer invalidation after a new proof has already been published.
	// Each phase must revoke both the pinned summary and in-flight rows.
	for _, phase := range []struct {
		name       string
		invalidate func()
	}{
		{"parent advance", func() { repochange.Advance(root.Path) }},
		{"late parent delivery", func() { cat.InvalidateRoot(root.Path, "nested/a.go") }},
		{"nested advance", func() { repochange.Advance(inner.Path) }},
		{"late nested delivery", func() { cat.InvalidateRoot(inner.Path, "a.go") }},
	} {
		t.Log(phase.name)
		lookup(0)
		summaryQ := q
		summaryQ.Name, summaryQ.Prefix = "", "Sym"
		snap, ok, err := cat.Trees.QueryWarmDeclarationsWithSummary(t.Context(), summaryQ, true, true)
		testutil.FailErr(t, "nested summary", err)
		if !ok {
			t.Fatal("no nested warm summary")
		}
		if !snap.Revalidate(t.Context()) {
			snap.Close()
			t.Fatal("unexpected expired summary")
		}
		charges := 0
		q.RowBudget = func(int64) error {
			charges++
			phase.invalidate()
			return nil
		}
		r, err := cat.Trees.EnumerateDeclarations(t.Context(), q)
		current := snap.Revalidate(t.Context())
		snap.Close()
		if current {
			t.Fatal("nested summary survived invalidation")
		}
		if !errors.Is(err, pagedview.ErrExpired) || len(r.Rows) != 0 || charges != 1 {
			t.Fatalf("%s: rows=%v err=%v charges=%d", phase.name, r.Rows, err, charges)
		}
		q.RowBudget = nil
		lookup(1)
	}

	lookup(0)
	repochange.CloseRoot(root.Path)
	lookup(1)
	lookup(1)
	// A change in the unwatched interval must survive watch replacement.
	writeDeclFile(t, inner.Path, "a.go", "\nDECL function Symbol\n")
	wantLine = 2
	repochangetest.Watch(t, root.Path)
	if status := repochange.SettleRootStatus(t.Context(), root.Path, passiveWatchWait(t)); status != repochange.SettleQuiet {
		t.Fatalf("settle replacement watcher: %v", status)
	}
	lookup(1)
	lookup(0)
	// A nested root cannot borrow coverage from another attached watcher.
	wantLine = 1
	q.Root.Path = t.TempDir()
	writeDeclFile(t, q.Root.Path, "a.go", "DECL function Symbol\n")
	lookup(1)
	lookup(1)
}
