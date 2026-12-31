package symbolsearch

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestSymbolProgressRetainsPendingOutlines(t *testing.T) {
	files := map[string]string{}
	for i := range OutlineFileCap*2 + 3 {
		files[fmt.Sprintf("f%03d.go", i)] = "package p\nfunc Target() {}\n"
	}
	p := symbolSearchFixture(t, files)
	hits := make([]projectsource.DeclarationSearchHit, 0, len(files))
	for i := range len(files) {
		hits = append(hits, projectsource.DeclarationSearchHit{RootID: p.Roots[0].ID, Path: fmt.Sprintf("f%03d.go", i)})
	}
	calls := 0
	discover := func(context.Context, projectsource.DeclarationSearchQuery) ([]projectsource.DeclarationSearchHit, projectsource.DeclarationCoverage, error) {
		calls++
		return hits, projectsource.DeclarationCoverage{}, nil
	}
	state := &Progress{}
	req := Request{Query: "Target", Exact: true, Limit: MaxLimit, Progress: state, Wall: testSymbolWall, OutlineWall: testSymbolWall}
	for attempt, want := range []int{OutlineFileCap, 2 * OutlineFileCap, len(files)} {
		result, err := Run(t.Context(), p, req, discover)
		testutil.FailErr(t, "advance symbols", err)
		if len(result.Symbols) != want || result.Incomplete() != (attempt < 2) {
			t.Fatalf("attempt %d: %d symbols, incomplete=%v", attempt, len(result.Symbols), result.Incomplete())
		}
	}
	if calls != 1 {
		t.Fatalf("discovery calls=%d, want one retained batch", calls)
	}
}

func TestSymbolProgressCompleteRefinementReopensAbbreviations(t *testing.T) {
	p := symbolSearchFixture(t, map[string]string{"a.go": "package p\nfunc CfgOne() {}\nfunc CfgTwo() {}\n", "b.go": "package p\nfunc CacheFileGroup() {}\n"})
	state := &Progress{}
	req := Request{Query: "cfg", Limit: 2, Progress: state, Wall: testSymbolWall, OutlineWall: testSymbolWall}
	first, err := Run(t.Context(), p, req, testDeclarationSearch)
	testutil.FailErr(t, "interactive symbols", err)
	if !first.Limited || first.Incomplete() {
		t.Fatalf("interactive=%+v", first)
	}
	req.Limit = 200
	second, err := Run(t.Context(), p, req, testDeclarationSearch)
	testutil.FailErr(t, "complete symbols", err)
	if len(second.Symbols) != 3 || second.Incomplete() || second.Limited {
		t.Fatalf("complete=%+v", second)
	}
}

func TestSymbolProgressPreservesCoverageReasons(t *testing.T) {
	p := symbolSearchFixture(t, map[string]string{"a.go": "package p\nfunc Target() {}\n"})
	state := &Progress{}
	discover := func(context.Context, projectsource.DeclarationSearchQuery) ([]projectsource.DeclarationSearchHit, projectsource.DeclarationCoverage, error) {
		return nil, projectsource.DeclarationCoverage{Gaps: []projectsource.DeclarationGap{{Reason: projectsource.DeclarationCatalogWarming, Count: 2}, {Reason: "catalog_bounded", Count: 3}}}, nil
	}
	result, err := Run(t.Context(), p, Request{Query: "Target", Progress: state}, discover)
	testutil.FailErr(t, "coverage search", err)
	if !result.Incomplete() {
		t.Fatal("coverage gap reported complete")
	}
	counts := map[projectsource.DeclarationGapReason]int{}
	for _, gap := range result.Coverage.Gaps {
		counts[gap.Reason] = gap.Count
	}
	if counts[projectsource.DeclarationCatalogWarming] != 2 || counts["catalog_bounded"] != 3 {
		t.Fatalf("coverage=%+v", result.Coverage)
	}
}

func TestSymbolProgressCancellationKeepsNominatedFiles(t *testing.T) {
	p := symbolSearchFixture(t, map[string]string{"a.go": "package p\nfunc Target() {}\n"})
	state := &Progress{}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	calls := 0
	discover := func(context.Context, projectsource.DeclarationSearchQuery) ([]projectsource.DeclarationSearchHit, projectsource.DeclarationCoverage, error) {
		calls++
		if calls == 1 {
			cancel()
			return []projectsource.DeclarationSearchHit{{RootID: p.Roots[0].ID, Path: "a.go"}}, projectsource.DeclarationCoverage{Gaps: []projectsource.DeclarationGap{{Reason: projectsource.DeclarationTimeBudget}}}, nil
		}
		return nil, projectsource.DeclarationCoverage{}, nil
	}
	req := Request{Query: "Target", Exact: true, Progress: state, Wall: testSymbolWall, OutlineWall: testSymbolWall}
	canceled, err := Run(ctx, p, req, discover)
	testutil.FailErr(t, "canceled search", err)
	if !canceled.Incomplete() || len(canceled.Symbols) != 0 {
		t.Fatalf("canceled=%+v", canceled)
	}
	resumed, err := Run(t.Context(), p, req, discover)
	testutil.FailErr(t, "resume outlines", err)
	if len(resumed.Symbols) != 1 || calls != 1 {
		t.Fatalf("resumed=%+v calls=%d", resumed, calls)
	}
	done, err := Run(t.Context(), p, req, discover)
	testutil.FailErr(t, "complete discovery", err)
	if done.Incomplete() || len(done.Symbols) != 1 {
		t.Fatalf("completion=%+v", done)
	}
}

func TestSymbolProgressBoundsRetainedDeclarationBytes(t *testing.T) {
	run := &symbolSearchRun{matches: []Match{{Name: strings.Repeat("x", retainedDeclarationBytes+1), Path: "large.go"}}}
	state := &Progress{}
	run.saveProgress(state)
	if len(state.matches) != 0 || len(state.gaps) != 1 || state.gaps[0].Reason != projectsource.DeclarationSymbolBudget {
		t.Fatalf("retained %d matches; gaps=%+v", len(state.matches), state.gaps)
	}
}

func TestDropDeferredFilesPersistsBudgetGap(t *testing.T) {
	k1 := projectsource.DeclarationFileKey{RootID: "r1", Path: "a.go"}
	k2 := projectsource.DeclarationFileKey{RootID: "r1", Path: "b.go"}
	k3 := projectsource.DeclarationFileKey{RootID: "r1", Path: "c.go"}
	state := &Progress{
		matches: []Match{
			{RootID: "r1", Path: "a.go", Name: "A"},
			{RootID: "r1", Path: "b.go", Name: "B"},
			{RootID: "r1", Path: "c.go", Name: "C"},
		},
		fileDigests: map[projectsource.DeclarationFileKey]string{k1: "d1", k2: "d2", k3: "d3"},
	}
	state.DropDeferredFiles(map[projectsource.DeclarationFileKey]bool{k1: true}, 2048)
	if len(state.matches) != 2 || len(state.fileDigests) != 2 {
		t.Fatalf("after first drop: matches=%d digests=%d", len(state.matches), len(state.fileDigests))
	}
	if len(state.gaps) != 1 || state.gaps[0].Reason != projectsource.DeclarationSymbolBudget || state.gaps[0].Count != 1 || state.gaps[0].Limit != 2048 {
		t.Fatalf("after first drop: gaps=%+v", state.gaps)
	}
	state.DropDeferredFiles(map[projectsource.DeclarationFileKey]bool{k2: true}, 2048)
	if len(state.matches) != 1 || state.matches[0].Path != "c.go" {
		t.Fatalf("after second drop: matches=%+v", state.matches)
	}
	if len(state.gaps) != 1 || state.gaps[0].Count != 2 || state.gaps[0].Limit != 2048 {
		t.Fatalf("after second drop: gaps=%+v", state.gaps)
	}
}

func TestSymbolProgressCountsUnreadableFileOnceAcrossPasses(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	p := &project.Project{
		ID:    "p1",
		Roots: []project.Root{{ID: "r1", Path: dir, IsPrimary: true}},
	}
	state := &Progress{
		pending: []projectsource.DeclarationSearchHit{{RootID: "r1", Path: "missing.go"}},
	}
	run := &symbolSearchRun{p: p, filesLeft: 10, fileDigests: map[projectsource.DeclarationFileKey]string{}}
	// First pass encounters missing.go.
	run.outlinePending(t.Context(), state)
	// Second pass encounters the same missing.go again.
	state.pending = []projectsource.DeclarationSearchHit{{RootID: "r1", Path: "missing.go"}}
	run.outlinePending(t.Context(), state)
	if len(state.gaps) != 1 || state.gaps[0].Reason != projectsource.DeclarationFilesSkipped || state.gaps[0].Count != 1 {
		t.Fatalf("gaps = %+v, want single DeclarationFilesSkipped with Count=1", state.gaps)
	}
}
