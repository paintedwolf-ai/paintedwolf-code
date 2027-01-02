package sourceapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/project/projecttest"
	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/search"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/symbolsearch"
	catalogtest "github.com/lycaon/lycaon/internal/testsetup/sourcecatalog"
	"github.com/lycaon/lycaon/internal/testutil"
)

func declarationsPastRetentionLimit() string {
	var source strings.Builder
	source.WriteString("package p\n")
	for i := range symbolsearch.MaxLimit + 1 {
		fmt.Fprintf(&source, "func TargetExcluded%03d() {}\n", i)
	}
	source.WriteString("func TargetAllowed() {}\n")
	return source.String()
}

func TestSymbolExecutorFiltersBeforeRetainingBoundedResults(t *testing.T) {
	e, p, leg := symbolProgressFixture(t, 1)
	replaceSymbolInput(t, p.Roots[0].Path, "f000.go", declarationsPastRetentionLimit())
	leg.Flags.WholeWord = false
	leg.Query = search.AndExpr{Exprs: []search.Node{
		search.TextExpr{Text: "Target"},
		search.NotExpr{Expr: search.TextExpr{Text: "Excluded"}},
	}}
	for attempt := range 2 {
		result, err := e.Run(t.Context(), search.PlanLeg{Symbol: leg})
		testutil.FailErr(t, "find admitted declaration", err)
		if len(result.Hits) != 1 || result.Hits[0].Title != "TargetAllowed" || len(result.Issues) != 0 {
			t.Fatalf("attempt %d: filtered declarations consumed retained result capacity: %+v", attempt, result)
		}
	}
}

func TestSymbolExecutorExcludedExactNameDoesNotStopAbbreviations(t *testing.T) {
	e, p, leg := symbolProgressFixture(t, 2)
	root := p.Roots[0]
	for name, content := range map[string]string{
		"f000.go": "package p\nfunc PC() {}\n",
		"f001.go": "package p\nfunc ParseConfig() {}\n",
	} {
		testutil.FailErr(t, "write abbreviation fixture", os.WriteFile(filepath.Join(root.Path, name), []byte(content), 0600))
	}
	repochangetest.Publish(t, repochange.Event{ProjectDir: root.Path, Kind: repochange.WorktreeChanged, Changes: []repochange.WorktreeChange{{Path: "f000.go", Kind: repochange.WorktreeChangeContent}, {Path: "f001.go", Kind: repochange.WorktreeChangeContent}}})
	leg.Name = "pc"
	leg.Flags.WholeWord = false
	leg.Query = search.AndExpr{Exprs: []search.Node{
		search.TextExpr{Text: "pc"},
		search.NotExpr{Expr: search.OrExpr{Exprs: []search.Node{
			search.FilterExpr{Field: "path", Value: "f000.go"},
			search.FilterExpr{Field: "path", Value: "other.go"},
		}}},
	}}
	for attempt := range 2 {
		result, err := e.Run(t.Context(), search.PlanLeg{Symbol: leg})
		testutil.FailErr(t, "find admitted abbreviation", err)
		if len(result.Hits) != 1 || result.Hits[0].Title != "ParseConfig" || len(result.Issues) != 0 {
			t.Fatalf("attempt %d: excluded exact name stopped abbreviation discovery: %+v", attempt, result)
		}
	}
}

var unboundedSymbolAllocation = search.SymbolAllocation{
	Discovery:    time.Hour,
	Abbreviation: time.Hour,
	Outline:      time.Hour,
}

// unboundedSymbolLegBudget removes real wall-clock deadlines from symbol
// executor tests so assertions depend on catalog and filter semantics rather
// than host speed.
func unboundedSymbolLegBudget(ctx context.Context, _ search.SearchBudget) (context.Context, context.CancelFunc, search.SymbolAllocation) {
	legCtx, cancel := context.WithCancel(ctx)
	return legCtx, cancel, unboundedSymbolAllocation
}

const twoSliceFiles = symbolsearch.OutlineFileCap + max(1, symbolsearch.OutlineFileCap/4)

func requirePendingSymbols(t *testing.T, got, want int, issues []search.Issue) {
	t.Helper()
	for _, issue := range issues {
		if issue.Reason == search.IssueSymbolPending && got == want {
			return
		}
	}
	t.Fatalf("got %d hits, issues=%+v; want %d hits and a pending slice", got, issues, want)
}

// prepareSymbolRoot indexes root and keeps the index resident for the test, so
// stores of other tests in the shared catalog cannot push it out.
func prepareSymbolRoot(t *testing.T, projectID string, root project.Root) {
	t.Helper()
	catalog := sourcecatalog.Process()
	catalogRoot := sourcecatalog.Root{ID: root.ID, Path: root.Path}
	release, err := catalog.Trees.HoldRoot(t.Context(), projectID, catalogRoot)
	testutil.FailErr(t, "hold symbol root", err)
	t.Cleanup(func() {
		release()
		testutil.FailErr(t, "release symbol root", catalog.Trees.ReleaseTreeRoot(context.Background(), root.Path))
	})
	testutil.FailErr(t, "prepare index", catalogtest.AwaitIndex(t.Context(), catalog, projectID, catalogRoot))
}

func symbolProgressFixture(t *testing.T, count int) (*SymbolExecutor, *project.Project, *search.SymbolPlanLeg) {
	t.Helper()
	root := t.TempDir()
	for i := range count {
		testutil.FailErr(t, "write source", os.WriteFile(filepath.Join(root, fmt.Sprintf("f%03d.go", i)), []byte("package p\nfunc Target() {}\n"), 0600))
	}
	return symbolFixtureAt(t, root)
}

func symbolFixtureAt(t *testing.T, root string) (*SymbolExecutor, *project.Project, *search.SymbolPlanLeg) {
	t.Helper()
	registry := projecttest.NewRegistry(t)
	p, err := projecttest.CreateWithRoot(t.Context(), registry, root)
	testutil.FailErr(t, "create project", err)
	prepareSymbolRoot(t, p.ID, p.Roots[0])
	leg := &search.SymbolPlanLeg{Name: "Target", Query: search.TextExpr{Text: "Target"}, Roots: []search.CodeRoot{{ProjectID: p.ID, RootID: p.Roots[0].ID, Path: p.Roots[0].Path}}, Cap: symbolsearch.MaxLimit, Flags: search.MatchFlags{WholeWord: true}}
	exec := NewSymbolExecutor(registry)
	exec.legBudget = unboundedSymbolLegBudget
	return exec, p, leg
}

func TestSymbolExecutorAdvancesThenInvalidatesContent(t *testing.T) {
	e, p, leg := symbolProgressFixture(t, twoSliceFiles)
	run := func() search.ExecutorReport {
		t.Helper()
		result, err := e.Run(t.Context(), search.PlanLeg{Symbol: leg})
		testutil.FailErr(t, "run symbols", err)
		return result
	}
	first := run()
	requirePendingSymbols(t, len(first.Hits), symbolsearch.OutlineFileCap, first.Issues)
	var firstEntries []string
	for key, entry := range e.progress.entries {
		firstEntries = append(firstEntries, fmt.Sprintf("%x %s", key, entry.stamp))
	}
	second := run()
	if len(second.Hits) != twoSliceFiles || len(second.Issues) != 0 {
		var nextEntries []string
		for key, entry := range e.progress.entries {
			nextEntries = append(nextEntries, fmt.Sprintf("%x %s", key, entry.stamp))
		}
		t.Fatalf("second hits=%d issues=%+v first=%v next=%v", len(second.Hits), second.Issues, firstEntries, nextEntries)
	}
	before, err := symbolStamp(t.Context(), p, nil)
	testutil.FailErr(t, "initial stamp", err)
	root := p.Roots[0].Path
	testutil.FailErr(t, "change source bytes", os.WriteFile(filepath.Join(root, "f000.go"), []byte("package p\nfunc Others() {}\n"), 0600))
	repochangetest.Publish(t, repochange.Event{ProjectDir: root, Kind: repochange.WorktreeChanged, Changes: []repochange.WorktreeChange{{Path: "f000.go", Kind: repochange.WorktreeChangeContent}}})
	after, err := symbolStamp(t.Context(), p, nil)
	testutil.FailErr(t, "changed stamp", err)
	var oldStamp, newStamp []symbolSourceStamp
	testutil.FailErr(t, "decode old stamp", json.Unmarshal([]byte(before), &oldStamp))
	testutil.FailErr(t, "decode new stamp", json.Unmarshal([]byte(after), &newStamp))
	if oldStamp[0].Revision != newStamp[0].Revision || symbolEpochsCurrent(before) {
		t.Fatalf("content change should preserve membership and invalidate old epochs: %s => %s", before, after)
	}
	changed := run()
	for _, hit := range changed.Hits {
		if hit.Path == "f000.go" {
			t.Fatalf("stale declaration=%+v", hit)
		}
	}
	// The first run also starts warming the inventory. The next answer is a
	// fresh bounded slice, or complete if the inventory already caught up.
	switch {
	case len(changed.Hits) == symbolsearch.OutlineFileCap && len(changed.Issues) != 0:
	case len(changed.Hits) == 59 && len(changed.Issues) == 0:
	default:
		t.Fatalf("changed source gave neither a fresh slice nor a complete answer: hits=%d issues=%+v", len(changed.Hits), changed.Issues)
	}
}

func TestSymbolProgressCacheBindsQueryAndExpires(t *testing.T) {
	e, p, leg := symbolProgressFixture(t, 1)
	acquire := func() *symbolProgressEntry {
		t.Helper()
		entry, release, err := e.progress.acquire(t.Context(), p, leg, nil, true)
		testutil.FailErr(t, "acquire progress", err)
		release()
		return entry
	}
	first := acquire()
	leg.Budget = search.BudgetInteractive
	if acquire() != first {
		t.Fatal("budget refinement forked query progress")
	}
	leg.Query = search.AndExpr{Exprs: []search.Node{search.FilterExpr{Field: "path", Value: "a"}, search.FilterExpr{Field: "path", Value: "b"}}}
	and := acquire()
	leg.Query = search.OrExpr{Exprs: []search.Node{search.FilterExpr{Field: "path", Value: "a"}, search.FilterExpr{Field: "path", Value: "b"}}}
	or := acquire()
	if and == or {
		t.Fatal("AND and OR shared progress")
	}
	or.used = time.Now().Add(-symbolProgressTTL)
	if acquire() == or {
		t.Fatal("expired progress survived")
	}
	for i := range symbolProgressLimit + 2 {
		leg.Name = fmt.Sprint(i)
		acquire()
	}
	if len(e.progress.entries) > symbolProgressLimit {
		t.Fatalf("cache entries=%d", len(e.progress.entries))
	}
}

func TestSymbolProgressWaitCancellationPreservesEntry(t *testing.T) {
	e, p, leg := symbolProgressFixture(t, 1)
	first, release, err := e.progress.acquire(t.Context(), p, leg, nil, true)
	testutil.FailErr(t, "hold progress", err)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, _, err = e.progress.acquire(ctx, p, leg, nil, true)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("waiting error=%v", err)
	}
	release()
	next, done, err := e.progress.acquire(t.Context(), p, leg, nil, true)
	testutil.FailErr(t, "resume progress", err)
	defer done()
	if first != next {
		t.Fatal("canceled waiter evicted progress")
	}
}

func TestSymbolProgressInvalidatesMembership(t *testing.T) {
	e, p, leg := symbolProgressFixture(t, 1)
	first, err := e.Run(t.Context(), search.PlanLeg{Symbol: leg})
	testutil.FailErr(t, "initial search", err)
	if len(first.Hits) != 1 {
		t.Fatalf("first hits=%d issues=%+v", len(first.Hits), first.Issues)
	}
	root := p.Roots[0]
	testutil.FailErr(t, "add source", os.WriteFile(filepath.Join(root.Path, "new.go"), []byte("package p\nfunc Target() {}\n"), 0600))
	sourcecatalog.Process().InvalidateRoot(root.Path, "new.go")
	testutil.FailErr(t, "prepare new generation", catalogtest.AwaitIndex(t.Context(), sourcecatalog.Process(), p.ID, sourcecatalog.Root{ID: root.ID, Path: root.Path}))
	next, err := e.Run(t.Context(), search.PlanLeg{Symbol: leg})
	testutil.FailErr(t, "new generation search", err)
	if len(next.Hits) != 2 || len(next.Issues) != 0 {
		t.Fatalf("new generation hits=%d issues=%+v", len(next.Hits), next.Issues)
	}
}

func TestSymbolExecutorResetsOnCatalogRefreshingWithoutEndlessLoop(t *testing.T) {
	e, p, leg := symbolProgressFixture(t, 2)
	entry, release, err := e.progress.acquire(t.Context(), p, leg, []string{p.Roots[0].ID}, true)
	testutil.FailErr(t, "acquire progress", err)
	called := 0
	// Simulate a resumed discovery slice detecting an earlier-page change under
	// incomplete watch coverage without advancing the root epoch.
	entry.discovery = func(context.Context, projectsource.DeclarationSearchQuery) ([]projectsource.DeclarationSearchHit, projectsource.DeclarationCoverage, error) {
		called++
		return nil, projectsource.DeclarationCoverage{
			Gaps: []projectsource.DeclarationGap{{Reason: projectsource.DeclarationCatalogRefreshing}},
		}, nil
	}
	release()

	first, err := e.Run(t.Context(), search.PlanLeg{Symbol: leg})
	testutil.FailErr(t, "refreshing slice", err)
	if called != 1 {
		t.Fatalf("injected discovery callback called %d times, want 1", called)
	}
	if len(first.Hits) != 0 || len(first.Issues) != 1 || first.Issues[0].Reason != search.IssueCatalogRefreshing {
		t.Fatalf("expected catalog_refreshing without stale splice: %+v", first)
	}
	second, err := e.Run(t.Context(), search.PlanLeg{Symbol: leg})
	testutil.FailErr(t, "recovered slice", err)
	if len(second.Hits) != 2 || len(second.Issues) != 0 {
		t.Fatalf("expected clean recovery without endless refreshing: hits=%d issues=%+v", len(second.Hits), second.Issues)
	}
}

func TestSymbolExecutorWatchUnprovenMixedGapsAndReset(t *testing.T) {
	t.Run("watch_unproven alone prevents exhaustiveness", func(t *testing.T) {
		e, p, leg := symbolProgressFixture(t, 2)
		entry, release, err := e.progress.acquire(t.Context(), p, leg, []string{p.Roots[0].ID}, true)
		testutil.FailErr(t, "acquire progress", err)
		called := 0
		entry.discovery = func(context.Context, projectsource.DeclarationSearchQuery) ([]projectsource.DeclarationSearchHit, projectsource.DeclarationCoverage, error) {
			called++
			return []projectsource.DeclarationSearchHit{
					{RootID: p.Roots[0].ID, Path: "f000.go"},
					{RootID: p.Roots[0].ID, Path: "f001.go"},
				}, projectsource.DeclarationCoverage{
					Gaps: []projectsource.DeclarationGap{{Reason: projectsource.DeclarationWatchUnproven}},
				}, nil
		}
		release()

		result, err := search.NewRouter(nil, nil, e).Execute(t.Context(), &search.RoutedPlan{Symbol: leg}, 100)
		testutil.FailErr(t, "execute watch_unproven symbol search", err)
		if called != 1 {
			t.Fatalf("injected discovery callback called %d times, want 1", called)
		}
		if result.Exhaustive || result.Status != search.ResultStatusPartial || len(result.Issues) != 1 || result.Issues[0].Reason != search.IssueWatchUnproven {
			t.Fatalf("expected non-exhaustive partial result with only watch_unproven: exhaustive=%v status=%s issues=%+v", result.Exhaustive, result.Status, result.Issues)
		}
	})

	t.Run("mixed gaps preserve catalog_bounded and symbol_budget alongside watch_unproven", func(t *testing.T) {
		e, p, leg := symbolProgressFixture(t, 2)
		entry, release, err := e.progress.acquire(t.Context(), p, leg, []string{p.Roots[0].ID}, true)
		testutil.FailErr(t, "acquire progress", err)
		called := 0
		entry.discovery = func(context.Context, projectsource.DeclarationSearchQuery) ([]projectsource.DeclarationSearchHit, projectsource.DeclarationCoverage, error) {
			called++
			return []projectsource.DeclarationSearchHit{
					{RootID: p.Roots[0].ID, Path: "f000.go"},
					{RootID: p.Roots[0].ID, Path: "f001.go"},
				}, projectsource.DeclarationCoverage{
					Gaps: []projectsource.DeclarationGap{
						{Reason: projectsource.DeclarationWatchUnproven},
						{Reason: "catalog_bounded", Count: 3},
						{Reason: projectsource.DeclarationSymbolBudget, Count: 2, Limit: int(symbolRevalidateByteLimit)},
					},
				}, nil
		}
		release()

		result, err := search.NewRouter(nil, nil, e).Execute(t.Context(), &search.RoutedPlan{Symbol: leg}, 100)
		testutil.FailErr(t, "execute mixed-gap symbol search", err)
		if called != 1 {
			t.Fatalf("injected discovery callback called %d times, want 1", called)
		}
		if result.Exhaustive || result.Status != search.ResultStatusPartial {
			t.Fatalf("expected partial non-exhaustive result, got exhaustive=%v status=%s", result.Exhaustive, result.Status)
		}
		var sawUnproven, sawBounded, sawBudget bool
		for _, iss := range result.Issues {
			switch iss.Reason {
			case search.IssueWatchUnproven:
				sawUnproven = true
			case search.IssueCatalogBounded:
				sawBounded = iss.Count == 3
			case search.IssueSymbolBudget:
				sawBudget = iss.Count == 2 && iss.Limit == int(symbolRevalidateByteLimit)
			default:
				t.Fatalf("unexpected mixed-gap issue reason: %+v", iss)
			}
		}
		if !sawUnproven || !sawBounded || !sawBudget {
			t.Fatalf("mixed gaps lost or conflated: %+v", result.Issues)
		}
	})

	t.Run("expired cached entry clears retained watch_unproven gap", func(t *testing.T) {
		e, p, leg := symbolProgressFixture(t, 2)
		expiredEntry, release, err := e.progress.acquire(t.Context(), p, leg, []string{p.Roots[0].ID}, true)
		testutil.FailErr(t, "acquire progress", err)
		called := 0
		expiredEntry.discovery = func(context.Context, projectsource.DeclarationSearchQuery) ([]projectsource.DeclarationSearchHit, projectsource.DeclarationCoverage, error) {
			called++
			return []projectsource.DeclarationSearchHit{
					{RootID: p.Roots[0].ID, Path: "f000.go"},
				}, projectsource.DeclarationCoverage{
					Limited: true,
					Gaps:    []projectsource.DeclarationGap{{Reason: projectsource.DeclarationWatchUnproven}},
				}, nil
		}
		release()

		partial, err := search.NewRouter(nil, nil, e).Execute(t.Context(), &search.RoutedPlan{Symbol: leg}, 100)
		testutil.FailErr(t, "execute partial watch_unproven slice", err)
		if called != 1 {
			t.Fatalf("injected discovery callback called %d times, want 1", called)
		}
		if partial.Exhaustive || partial.Status != search.ResultStatusPartial {
			t.Fatalf("expected partial slice with watch_unproven: exhaustive=%v status=%s issues=%+v", partial.Exhaustive, partial.Status, partial.Issues)
		}

		// Expire the actual cached entry after release() under the cache lock so
		// withdraw() cannot overwrite entry.used with time.Now().
		e.progress.mu.Lock()
		expiredEntry.used = time.Now().Add(-symbolProgressTTL - time.Second)
		e.progress.mu.Unlock()

		reacquired, releaseNew, err := e.progress.acquire(t.Context(), p, leg, []string{p.Roots[0].ID}, true)
		testutil.FailErr(t, "reacquire after expiry", err)
		releaseNew()
		if reacquired == expiredEntry {
			t.Fatal("expected expired cached progress entry to be evicted and replaced")
		}

		fresh, err := search.NewRouter(nil, nil, e).Execute(t.Context(), &search.RoutedPlan{Symbol: leg}, 100)
		testutil.FailErr(t, "execute fresh symbol search after expiry", err)
		if !fresh.Exhaustive || len(fresh.Issues) != 0 || len(fresh.Hits) != 2 {
			t.Fatalf("expected clean exhaustive result after expiry: exhaustive=%v hits=%d issues=%+v", fresh.Exhaustive, len(fresh.Hits), fresh.Issues)
		}
	})
}

// The first search of a root can start before its catalog publishes anything.
// What that slice reads belongs to the generation it waited for, so it keeps
// its declarations and offers a continuation even when watch coverage is incomplete.
func TestSymbolSearchKeepsItsFirstSliceOfAColdRoot(t *testing.T) {
	e, p, leg := symbolProgressFixture(t, twoSliceFiles)
	trees := sourcecatalog.Process().Trees
	testutil.FailErr(t, "return the root to cold", trees.ReleaseTreeRoot(t.Context(), p.Roots[0].Path))
	first, err := e.Run(t.Context(), search.PlanLeg{Symbol: leg})
	testutil.FailErr(t, "search the cold root", err)
	if len(first.Hits) == 0 || !slices.ContainsFunc(first.Issues, func(issue search.Issue) bool {
		return issue.Reason == search.IssueSymbolPending
	}) {
		t.Fatalf("cold slice discarded what it read: hits=%d issues=%+v", len(first.Hits), first.Issues)
	}
	testutil.FailErr(t, "settle membership", catalogtest.AwaitIndex(t.Context(), sourcecatalog.Process(), p.ID, sourcecatalog.Root{ID: p.Roots[0].ID, Path: p.Roots[0].Path}))
	last := first
	for range 4 {
		if len(last.Issues) == 0 {
			break
		}
		last, err = e.Run(t.Context(), search.PlanLeg{Symbol: leg})
		testutil.FailErr(t, "continue the search", err)
	}
	if len(last.Hits) != twoSliceFiles || len(last.Issues) != 0 {
		t.Fatalf("cold search did not converge: hits=%d issues=%+v", len(last.Hits), last.Issues)
	}
}
