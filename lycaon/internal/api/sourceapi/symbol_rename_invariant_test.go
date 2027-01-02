package sourceapi

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/search"
	"github.com/lycaon/lycaon/internal/symbolsearch"
	catalogtest "github.com/lycaon/lycaon/internal/testsetup/sourcecatalog"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestSymbolExecutorDoesNotServeStaleDeclarationAfterExternalOverwrite(t *testing.T) {
	e, p, leg := symbolProgressFixture(t, 1)
	root := p.Roots[0]
	renPath := filepath.Join(root.Path, "f000.go")
	v1 := []byte("package p\n\nfunc OldSidecarSym() {}\n")
	v2 := []byte("package p\n\nfunc NewSidecarSym() {}\n")
	testutil.FailErr(t, "write v1", os.WriteFile(renPath, v1, 0o600))

	oldLeg := *leg
	oldLeg.Name = "OldSidecarSym"
	oldLeg.Query = search.TextExpr{Text: "OldSidecarSym"}

	first, err := e.Run(t.Context(), search.PlanLeg{Symbol: &oldLeg})
	testutil.FailErr(t, "initial old symbol search", err)
	if len(first.Hits) != 1 || first.Hits[0].Title != "OldSidecarSym" || len(first.Issues) != 0 {
		t.Fatalf("first = %+v, want 1 OldSidecarSym hit with no issues", first)
	}

	// The reader sees a same-size rewrite before the watcher publishes.
	testutil.FailErr(t, "write v2", os.WriteFile(renPath, v2, 0o600))

	afterOld, err := e.Run(t.Context(), search.PlanLeg{Symbol: &oldLeg})
	testutil.FailErr(t, "search old symbol after overwrite", err)
	if len(afterOld.Hits) != 0 {
		t.Fatalf("stale declaration returned after overwrite: %+v", afterOld.Hits)
	}

	newLeg := *leg
	newLeg.Name = "NewSidecarSym"
	newLeg.Query = search.TextExpr{Text: "NewSidecarSym"}
	afterNew, err := e.Run(t.Context(), search.PlanLeg{Symbol: &newLeg})
	testutil.FailErr(t, "search new symbol after overwrite", err)
	if len(afterNew.Hits) != 1 || afterNew.Hits[0].Title != "NewSidecarSym" || afterNew.Hits[0].Path != "f000.go" || afterNew.Hits[0].RootID != root.ID {
		t.Fatalf("afterNew = %+v, want NewSidecarSym at %s/f000.go", afterNew, root.ID)
	}
}

func TestSymbolExecutorInvalidatesPendingProgressOnRestoredMtimeSameSizeEdit(t *testing.T) {
	e, p, leg := symbolProgressFixture(t, twoSliceFiles)
	f0 := filepath.Join(p.Roots[0].Path, "f000.go")
	origInfo, err := os.Stat(f0)
	testutil.FailErr(t, "stat original f000.go", err)
	origMod := origInfo.ModTime()

	first, err := e.Run(t.Context(), search.PlanLeg{Symbol: leg})
	testutil.FailErr(t, "first pending slice", err)
	requirePendingSymbols(t, len(first.Hits), symbolsearch.OutlineFileCap, first.Issues)

	// Preserve size and mtime while the watcher is behind.
	replacement := []byte("package p\nfunc Others() {}\n")
	if int64(len(replacement)) != origInfo.Size() {
		t.Fatalf("replacement size %d != original size %d", len(replacement), origInfo.Size())
	}
	testutil.FailErr(t, "overwrite f000.go", os.WriteFile(f0, replacement, 0o600))
	testutil.FailErr(t, "restore original mtime", os.Chtimes(f0, origMod, origMod))

	second, err := e.Run(t.Context(), search.PlanLeg{Symbol: leg})
	testutil.FailErr(t, "second slice after restored-mtime same-size edit", err)
	for _, hit := range second.Hits {
		if hit.Path == "f000.go" {
			t.Fatalf("stale pending match survived restored-mtime same-size edit: %+v", hit)
		}
	}
	// Only f000.go needs a fresh outline before the remaining files.
	if len(second.Hits) != twoSliceFiles-1 || len(second.Issues) != 0 {
		t.Fatalf("second = %d hits, issues=%+v; want %d fresh hits and 0 issues", len(second.Hits), second.Issues, twoSliceFiles-1)
	}
}

func TestSymbolExecutorInvalidatesEditBetweenOutlineExtractionAndRetention(t *testing.T) {
	e, p, leg := symbolProgressFixture(t, twoSliceFiles)
	f0 := filepath.Join(p.Roots[0].Path, "f000.go")
	origInfo, err := os.Stat(f0)
	testutil.FailErr(t, "stat original f000.go", err)
	origMod := origInfo.ModTime()

	// Deterministically mutate f000.go AFTER outline extraction has read v1
	// and BEFORE searchProject retains the pending progress entry. Because the
	// digest is bound to the exact source read at outline extraction, retention
	// cannot adopt v2 as the version of v1's extracted declaration.
	mutated := false
	e.beforeRetain = func() {
		if mutated {
			return
		}
		mutated = true
		replacement := []byte("package p\nfunc Others() {}\n")
		testutil.FailErr(t, "overwrite f000.go before retention", os.WriteFile(f0, replacement, 0o600))
		testutil.FailErr(t, "restore mtime before retention", os.Chtimes(f0, origMod, origMod))
	}

	first, err := e.Run(t.Context(), search.PlanLeg{Symbol: leg})
	testutil.FailErr(t, "first pending slice", err)
	if !mutated {
		t.Fatal("expected beforeRetain hook to fire")
	}
	requirePendingSymbols(t, len(first.Hits), symbolsearch.OutlineFileCap, first.Issues)

	// Next call must NOT reuse the stale f000.go declaration extracted before
	// the edit, even though the file was edited before retention and has the
	// same byte size and mtime.
	second, err := e.Run(t.Context(), search.PlanLeg{Symbol: leg})
	testutil.FailErr(t, "second slice after mid-retention edit", err)
	for _, hit := range second.Hits {
		if hit.Path == "f000.go" {
			t.Fatalf("stale match adopted newer version between outline extraction and retention: %+v", hit)
		}
	}
	if len(second.Hits) != twoSliceFiles-1 || len(second.Issues) != 0 {
		t.Fatalf("second = %d hits, issues=%+v; want %d fresh hits and 0 issues", len(second.Hits), second.Issues, twoSliceFiles-1)
	}
}

// A second full slice still leaves work for a third request.
const threeSliceFiles = 2*symbolsearch.OutlineFileCap + max(1, symbolsearch.OutlineFileCap/2)

func TestSymbolExecutorContinuesAcrossThreeSlicesWithBoundedRevalidation(t *testing.T) {
	e, _, leg := symbolProgressFixture(t, threeSliceFiles)
	var revalFiles []int
	var revalBytes []int64
	e.onRevalidated = func(files int, bytes int64) {
		revalFiles = append(revalFiles, files)
		revalBytes = append(revalBytes, bytes)
	}

	s1, err := e.Run(t.Context(), search.PlanLeg{Symbol: leg})
	testutil.FailErr(t, "slice 1", err)
	requirePendingSymbols(t, len(s1.Hits), symbolsearch.OutlineFileCap, s1.Issues)

	s2, err := e.Run(t.Context(), search.PlanLeg{Symbol: leg})
	testutil.FailErr(t, "slice 2", err)
	requirePendingSymbols(t, len(s2.Hits), 2*symbolsearch.OutlineFileCap, s2.Issues)

	s3, err := e.Run(t.Context(), search.PlanLeg{Symbol: leg})
	testutil.FailErr(t, "slice 3", err)
	if len(s3.Hits) != threeSliceFiles || len(s3.Hits) <= len(s2.Hits) || len(s3.Issues) != 0 {
		t.Fatalf("slice 3 = %d hits, issues=%+v; want %d hits and no issues", len(s3.Hits), s3.Issues, threeSliceFiles)
	}
	want := []int{0, len(s1.Hits), len(s2.Hits)}
	if !slices.Equal(revalFiles, want) {
		t.Fatalf("revalFiles = %v, want %v", revalFiles, want)
	}
	for i, bytes := range revalBytes {
		if bytes > symbolRevalidateByteLimit {
			t.Fatalf("slice %d reread %d bytes > limit %d", i+1, bytes, symbolRevalidateByteLimit)
		}
	}
}

// Size the files so about two thirds of the first slice can be reread.
// Reference-only files follow all declarations in candidate order.
func paddedSymbolFixture(t *testing.T, declarations, references int) (*SymbolExecutor, *search.SymbolPlanLeg) {
	t.Helper()
	root := t.TempDir()
	catalogtest.ControlRoot(t, root)
	const fit = max(1, 2*symbolsearch.OutlineFileCap/3)
	pad := "// " + strings.Repeat("x", int(symbolRevalidateByteLimit)/fit) + "\n"
	declaration := "package p\nfunc Target() {}\n" + pad
	reference := "package p\nvar _ = Target\n" + pad
	firstBytes := int64(len(declaration)) * symbolsearch.OutlineFileCap
	if declarations < symbolsearch.OutlineFileCap || firstBytes <= symbolRevalidateByteLimit {
		t.Fatalf("first slice must exceed %d bytes, got %d declarations and %d bytes per slice", symbolRevalidateByteLimit, declarations, firstBytes)
	}
	for i := range declarations + references {
		body := declaration
		if i >= declarations {
			body = reference
		}
		testutil.FailErr(t, "write padded source", os.WriteFile(filepath.Join(root, fmt.Sprintf("f%03d.go", i)), []byte(body), 0o600))
	}
	e, _, leg := symbolFixtureAt(t, root)
	return e, leg
}

func requireSymbolBudgetGap(t *testing.T, issues []search.Issue, deferred int) {
	t.Helper()
	for _, issue := range issues {
		if issue.Reason == search.IssueSymbolBudget && issue.Count == deferred && issue.Limit == int(symbolRevalidateByteLimit) {
			return
		}
	}
	t.Fatalf("missing symbol budget gap for %d files at %d bytes: %+v", deferred, symbolRevalidateByteLimit, issues)
}

func TestSymbolExecutorContinuesUnderValidationBytePressure(t *testing.T) {
	e, leg := paddedSymbolFixture(t, twoSliceFiles, 0)
	var revalFiles []int
	var revalBytes []int64
	e.onRevalidated = func(files int, bytes int64) {
		revalFiles = append(revalFiles, files)
		revalBytes = append(revalBytes, bytes)
	}

	s1, err := e.Run(t.Context(), search.PlanLeg{Symbol: leg})
	testutil.FailErr(t, "slice 1", err)
	requirePendingSymbols(t, len(s1.Hits), symbolsearch.OutlineFileCap, s1.Issues)

	s2, err := e.Run(t.Context(), search.PlanLeg{Symbol: leg})
	testutil.FailErr(t, "slice 2", err)
	if len(revalBytes) != 2 || revalBytes[1] > symbolRevalidateByteLimit {
		t.Fatalf("slice 2 exceeded pre-read validation budget: revalBytes=%v limit=%d", revalBytes, symbolRevalidateByteLimit)
	}
	if revalFiles[1] <= 0 || revalFiles[1] >= len(s1.Hits) {
		t.Fatalf("expected partial revalidation of %d hits, got %v", len(s1.Hits), revalFiles)
	}
	// Rechecking earlier matches must not starve the remaining candidates.
	seen := make(map[string]bool, len(s2.Hits))
	for _, h := range s2.Hits {
		seen[h.Path] = true
	}
	for i := len(s1.Hits); i < twoSliceFiles; i++ {
		want := fmt.Sprintf("f%03d.go", i)
		if !seen[want] {
			t.Fatalf("tail candidate %s was starved under validation byte pressure (hits=%d)", want, len(s2.Hits))
		}
	}
	requireSymbolBudgetGap(t, s2.Issues, len(s1.Hits)-revalFiles[1])
}

func TestSymbolExecutorRetainsDeferredBudgetGapAcrossRequests(t *testing.T) {
	// Only the first slice declares Target. The final slice must still do
	// work, but its references cannot introduce any newly deferred matches.
	e, leg := paddedSymbolFixture(t, symbolsearch.OutlineFileCap, threeSliceFiles-symbolsearch.OutlineFileCap)
	var revalFiles []int
	e.onRevalidated = func(files int, _ int64) {
		revalFiles = append(revalFiles, files)
	}
	router := search.NewRouter(nil, nil, e)
	plan := &search.RoutedPlan{Symbol: leg}
	r1, err := router.Execute(t.Context(), plan, leg.Cap)
	testutil.FailErr(t, "request 1", err)
	requirePendingSymbols(t, len(r1.Hits), symbolsearch.OutlineFileCap, r1.Issues)
	if r1.Exhaustive {
		t.Fatalf("request 1 already exhaustive: %+v", r1.Issues)
	}

	r2, err := router.Execute(t.Context(), plan, leg.Cap)
	testutil.FailErr(t, "request 2", err)
	if len(revalFiles) != 2 || revalFiles[1] <= 0 || revalFiles[1] >= len(r1.Hits) {
		t.Fatalf("expected partial revalidation on request 2, got revalFiles=%v", revalFiles)
	}
	wantKept := revalFiles[1]
	wantDeferred := len(r1.Hits) - wantKept
	requirePendingSymbols(t, len(r2.Hits), wantKept, r2.Issues)
	requireSymbolBudgetGap(t, r2.Issues, wantDeferred)
	if r2.Exhaustive {
		t.Fatalf("request 2 already exhaustive: %+v", r2.Issues)
	}

	r3, err := router.Execute(t.Context(), plan, leg.Cap)
	testutil.FailErr(t, "request 3", err)
	if len(revalFiles) != 3 || revalFiles[2] != wantKept || len(r3.Hits) != wantKept {
		t.Fatalf("request 3: hits=%d revalidated=%v, want %d retained hits", len(r3.Hits), revalFiles, wantKept)
	}
	if r3.Exhaustive || r3.Status != search.ResultStatusPartial {
		t.Fatalf("request 3 reported shortened list as complete: exhaustive=%v status=%s issues=%+v", r3.Exhaustive, r3.Status, r3.Issues)
	}
	for _, iss := range r3.Issues {
		if iss.Reason == search.IssueSymbolPending {
			t.Fatalf("request 3 unexpectedly still pending: issues=%+v", r3.Issues)
		}
	}
	requireSymbolBudgetGap(t, r3.Issues, wantDeferred)
}
