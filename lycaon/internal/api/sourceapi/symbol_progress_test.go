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
	catalogtest "github.com/lycaon/lycaon/internal/testsetup/sourcecatalog"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestSymbolExecutorFiltersBeforeRetainingBoundedResults(t *testing.T) {
	e, p, leg := symbolProgressFixtureIn(t, t.TempDir(), 0)
	fixture := watchDeclarationRoot(t, p).Begin()
	var source strings.Builder
	source.WriteString("package p\n")
	for i := range 201 {
		fmt.Fprintf(&source, "func TargetExcluded%03d() {}\n", i)
	}
	source.WriteString("func TargetWanted() {}\n")
	fixture.Write(t, "f000.go", []byte(source.String()))
	fixture.Await(t)
	awaitDeclarationIndex(t, p)
	leg.Flags.WholeWord = false
	leg.Query = search.AndExpr{Exprs: []search.Node{
		search.TextExpr{Text: "Target"},
		search.NotExpr{Expr: search.TextExpr{Text: "Excluded"}},
	}}
	for attempt := range 2 {
		result, err := e.Run(t.Context(), search.PlanLeg{Symbol: leg})
		testutil.FailErr(t, "find admitted declaration", err)
		if len(result.Hits) != 1 || result.Hits[0].Title != "TargetWanted" || len(result.Issues) != 0 {
			t.Fatalf("attempt %d: filtered declarations consumed retained result capacity: %+v", attempt, result)
		}
	}
}

func TestSymbolExecutorExcludedExactNameDoesNotStopAbbreviations(t *testing.T) {
	e, p, leg := symbolProgressFixtureIn(t, t.TempDir(), 0)
	fixture := watchDeclarationRoot(t, p).Begin()
	for name, content := range map[string]string{
		"f000.go": "package p\nfunc PC() {}\n",
		"f001.go": "package p\nfunc ParseConfig() {}\n",
	} {
		fixture.Write(t, name, []byte(content))
	}
	fixture.Await(t)
	leg.Name = "pc"
	awaitDeclarationIndex(t, p)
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

// symbolProgressFixture delivers only the changes a test publishes: a late
// macOS report of its files would refresh the catalog between two requests.
func symbolProgressFixture(t *testing.T, count int) (*SymbolExecutor, *project.Project, *search.SymbolPlanLeg) {
	t.Helper()
	root := t.TempDir()
	repochangetest.ControlStream(t, root, repochange.SettleQuiet)
	return symbolProgressFixtureIn(t, root, count)
}

func symbolProgressFixtureIn(t *testing.T, root string, count int) (*SymbolExecutor, *project.Project, *search.SymbolPlanLeg) {
	t.Helper()
	for i := range count {
		testutil.FailErr(t, "write source", os.WriteFile(filepath.Join(root, fmt.Sprintf("f%03d.go", i)), []byte("package p\nfunc Target() {}\n"), 0600))
	}
	registry := projecttest.NewRegistry(t)
	p, err := projecttest.CreateWithRoot(t.Context(), registry, root)
	testutil.FailErr(t, "create project", err)
	testutil.FailErr(t, "prepare index", catalogtest.AwaitIndex(t.Context(), sourcecatalog.Process(), p.ID, sourcecatalog.Root{ID: p.Roots[0].ID, Path: p.Roots[0].Path}))
	leg := &search.SymbolPlanLeg{Name: "Target", Query: search.TextExpr{Text: "Target"}, Roots: []search.CodeRoot{{ProjectID: p.ID, RootID: p.Roots[0].ID, Path: p.Roots[0].Path}}, Cap: 200, Flags: search.MatchFlags{WholeWord: true}}
	exec := NewSymbolExecutor(registry)
	exec.legBudget = unboundedSymbolLegBudget
	return exec, p, leg
}

func TestSymbolExecutorAdvancesThenInvalidatesContent(t *testing.T) {
	e, p, leg := symbolProgressFixture(t, 60)
	// The first run queues a background warm, and a finished warm answers in one
	// complete slice. Pending foreground work parks it, so every run stays bounded.
	t.Cleanup(sourcecatalog.Process().Trees.Foreground())
	run := func() search.ExecutorReport {
		t.Helper()
		result, err := e.Run(t.Context(), search.PlanLeg{Symbol: leg})
		testutil.FailErr(t, "run symbols", err)
		return result
	}
	staleHit := func(report search.ExecutorReport) {
		t.Helper()
		for _, hit := range report.Hits {
			if hit.Path == "f000.go" {
				t.Fatalf("stale declaration=%+v", hit)
			}
		}
	}
	first := run()
	if len(first.Hits) != 48 {
		t.Fatalf("first=%+v", first)
	}
	// The change lands while the first run's bounded progress is retained, so
	// only a restart keeps the next run from replaying the old f000 declaration.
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
	staleHit(changed)
	if len(changed.Hits) != 48 {
		t.Fatalf("changed source did not restart bounded progress: hits=%d issues=%+v", len(changed.Hits), changed.Issues)
	}
	advanced := run()
	staleHit(advanced)
	if len(advanced.Hits) != 59 || len(advanced.Issues) != 0 {
		t.Fatalf("restarted progress did not advance: hits=%d issues=%+v", len(advanced.Hits), advanced.Issues)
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

// The first search of a root can start before its catalog publishes anything.
// What that slice reads belongs to the generation it waited for, so it keeps
// its declarations and offers a continuation, watched or not.
func TestSymbolSearchKeepsItsFirstSliceOfAColdRoot(t *testing.T) {
	for _, watched := range []bool{false, true} {
		t.Run(fmt.Sprintf("watched=%t", watched), func(t *testing.T) {
			var e *SymbolExecutor
			var p *project.Project
			var leg *search.SymbolPlanLeg
			if watched {
				e, p, leg = settledSymbolProgressFixture(t, 60)
			} else {
				e, p, leg = symbolProgressFixture(t, 60)
			}
			trees := sourcecatalog.Process().Trees
			testutil.FailErr(t, "return the root to cold", trees.ReleaseTreeRoot(t.Context(), p.Roots[0].Path))
			first, err := e.Run(t.Context(), search.PlanLeg{Symbol: leg})
			testutil.FailErr(t, "search the cold root", err)
			if len(first.Hits) == 0 || !slices.ContainsFunc(first.Issues, func(issue search.Issue) bool {
				return issue.Reason == search.IssueSymbolPending
			}) {
				t.Fatalf("cold slice discarded what it read: hits=%d issues=%+v", len(first.Hits), first.Issues)
			}
			awaitDeclarationIndex(t, p)
			last := first
			for range 4 {
				if len(last.Issues) == 0 {
					break
				}
				last, err = e.Run(t.Context(), search.PlanLeg{Symbol: leg})
				testutil.FailErr(t, "continue the search", err)
			}
			if len(last.Hits) != 60 || len(last.Issues) != 0 {
				t.Fatalf("cold search did not converge: hits=%d issues=%+v", len(last.Hits), last.Issues)
			}
		})
	}
}

// watchDeclarationRoot opens and settles the watch before a test writes the
// files it searches. Writes made after the watch opens are delivered or
// replaced by a resync, so a test can wait until no late event remains to
// invalidate the read under test.
func watchDeclarationRoot(t *testing.T, p *project.Project) *repochangetest.Deliveries {
	t.Helper()
	root := p.Roots[0]
	deliveries := repochangetest.RecordDeliveries(t, root.Path)
	repochangetest.Watch(t, root.Path)
	repochangetest.SettleWatch(t, root.Path)
	return deliveries
}

func awaitDeclarationIndex(t *testing.T, p *project.Project) {
	t.Helper()
	root := p.Roots[0]
	testutil.FailErr(t, "settle membership", catalogtest.AwaitIndex(t.Context(), sourcecatalog.Process(), p.ID, sourcecatalog.Root{ID: root.ID, Path: root.Path}))
}

func settledSymbolProgressFixture(t *testing.T, count int) (*SymbolExecutor, *project.Project, *search.SymbolPlanLeg) {
	t.Helper()
	e, p, leg := symbolProgressFixtureIn(t, t.TempDir(), 0)
	fixture := watchDeclarationRoot(t, p).Begin()
	for i := range count {
		fixture.Write(t, fmt.Sprintf("f%03d.go", i), []byte("package p\nfunc Target() {}\n"))
	}
	fixture.Await(t)
	awaitDeclarationIndex(t, p)
	return e, p, leg
}

func TestSymbolExecutorResetsOnCatalogRefreshingWithoutEndlessLoop(t *testing.T) {
	e, p, leg := settledSymbolProgressFixture(t, 2)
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
		e, p, leg := settledSymbolProgressFixture(t, 2)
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
		e, p, leg := settledSymbolProgressFixture(t, 2)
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
		e, p, leg := settledSymbolProgressFixture(t, 2)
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

func TestSymbolProgressRejectsReboundWatch(t *testing.T) {
	root, replace := repochangetest.RebindableWatch(t)
	p := &project.Project{ID: root, Roots: []project.Root{{ID: "r", Path: root}}}
	stamp, err := symbolStamp(t.Context(), p, nil)
	testutil.FailErr(t, "stamp attached root", err)
	if !symbolEpochsCurrent(stamp) {
		t.Fatal("original watch rejected")
	}
	var sources []symbolSourceStamp
	testutil.FailErr(t, "decode watch stamp", json.Unmarshal([]byte(stamp), &sources))
	if len(sources) != 1 || !sources[0].Watched || sources[0].Continuity == 0 || sources[0].Epoch.BootID == "" {
		t.Fatalf("missing boot or continuity in %s", stamp)
	}
	invalid := sources[0]
	invalid.Epoch.BootID = ""
	body, err := json.Marshal([]symbolSourceStamp{invalid})
	testutil.FailErr(t, "encode missing boot", err)
	if symbolEpochsCurrent(string(body)) {
		t.Fatal("accepted a continuity without its original boot")
	}
	replace()
	if symbolEpochsCurrent(stamp) {
		t.Fatal("symbol progress crossed an equal-epoch continuity replacement")
	}
}

func TestSymbolProgressRejectsStartupPromotion(t *testing.T) {
	e, p, leg := settledSymbolProgressFixture(t, 2)
	root := p.Roots[0]
	entry, release, err := e.progress.acquire(t.Context(), p, leg, []string{root.ID}, true)
	testutil.FailErr(t, "acquire entry", err)
	var sources []symbolSourceStamp
	testutil.FailErr(t, "decode live stamp", json.Unmarshal([]byte(entry.stamp), &sources))
	if len(sources) != 1 || !sources[0].Watched || sources[0].Continuity == 0 {
		t.Fatalf("expected one covered root: %+v", sources)
	}
	// Replay the stamp taken during startup at exactly the same epoch.
	// Acquire has already succeeded, so the finalization guard must reject it.
	sources[0].Watched = false
	sources[0].ValidatedAt = time.Time{}
	startup, err := json.Marshal(sources)
	testutil.FailErr(t, "encode starting watch", err)
	called := false
	entry.discovery = func(context.Context, projectsource.DeclarationSearchQuery) ([]projectsource.DeclarationSearchHit, projectsource.DeclarationCoverage, error) {
		called = true
		entry.stamp = string(startup)
		return []projectsource.DeclarationSearchHit{{RootID: root.ID, Path: "f000.go"}}, projectsource.DeclarationCoverage{}, nil
	}
	release()
	result, err := e.Run(t.Context(), search.PlanLeg{Symbol: leg})
	testutil.FailErr(t, "finish starting watch", err)
	if !called || len(result.Hits) != 0 || len(result.Issues) != 1 || result.Issues[0].Reason != search.IssueCatalogRefreshing || entry.stamp != "" || entry.discovery != nil {
		t.Fatalf("startup stamp promoted or retained: hits=%d issues=%+v stamp=%q", len(result.Hits), result.Issues, entry.stamp)
	}
	clean, err := e.Run(t.Context(), search.PlanLeg{Symbol: leg})
	testutil.FailErr(t, "recover after startup", err)
	if len(clean.Hits) != 2 || len(clean.Issues) != 0 {
		t.Fatalf("recovery hits=%d issues=%+v", len(clean.Hits), clean.Issues)
	}
}

func TestSymbolProgressInvalidationAroundDiscovery(t *testing.T) {
	for _, phase := range []string{"before", "during"} {
		t.Run(phase, func(t *testing.T) {
			e, p, leg := settledSymbolProgressFixture(t, 1)
			root := p.Roots[0]
			entry, release, err := e.progress.acquire(t.Context(), p, leg, []string{root.ID}, true)
			testutil.FailErr(t, "prepare discovery frontier", err)
			called := 0
			entry.discovery = func(context.Context, projectsource.DeclarationSearchQuery) ([]projectsource.DeclarationSearchHit, projectsource.DeclarationCoverage, error) {
				called++
				if phase == "during" {
					repochangetest.Touch(t, root.Path)
				}
				return nil, projectsource.DeclarationCoverage{Gaps: []projectsource.DeclarationGap{{Reason: projectsource.DeclarationWatchUnproven}}}, nil
			}
			release()
			settle := func() {
				t.Helper()
				repochange.NotifyCoverageResync(t.Context(), root.Path)
				repochangetest.SettleWatch(t, root.Path)
				testutil.FailErr(t, "resettle membership", catalogtest.AwaitIndex(t.Context(), sourcecatalog.Process(), p.ID, sourcecatalog.Root{ID: root.ID, Path: root.Path}))
			}
			if phase == "before" {
				repochangetest.Touch(t, root.Path)
				settle()
			}
			result, err := search.NewRouter(nil, nil, e).Execute(t.Context(), &search.RoutedPlan{Symbol: leg}, 100)
			testutil.FailErr(t, "execute after invalidation", err)
			if phase == "before" {
				if called != 0 || len(result.Issues) != 0 || !result.Exhaustive || len(result.Hits) != 1 || result.Hits[0].Path != "f000.go" {
					t.Fatalf("obsolete callback calls=%d hits=%+v exhaustive=%t issues=%+v", called, result.Hits, result.Exhaustive, result.Issues)
				}
				return
			}
			if called != 1 || len(result.Issues) != 1 || result.Issues[0].Reason != search.IssueCatalogRefreshing || result.Exhaustive || len(result.Hits) != 0 {
				t.Fatalf("in-flight invalidation calls=%d hits=%+v exhaustive=%t issues=%+v", called, result.Hits, result.Exhaustive, result.Issues)
			}
			settle()
			next, err := e.Run(t.Context(), search.PlanLeg{Symbol: leg})
			testutil.FailErr(t, "recover after invalidated discovery", err)
			if called != 1 || len(next.Hits) != 1 || next.Hits[0].Path != "f000.go" || len(next.Issues) != 0 {
				t.Fatalf("recovery calls=%d hits=%+v issues=%+v", called, next.Hits, next.Issues)
			}
		})
	}
}
