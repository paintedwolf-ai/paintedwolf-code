package search

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/backgroundwork"
	"github.com/lycaon/lycaon/internal/decide"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	catalogtest "github.com/lycaon/lycaon/internal/testsetup/sourcecatalog"
	"github.com/lycaon/lycaon/internal/testutil"
)

func candidateFixture(t *testing.T, count int) (*CodeExecutor, *CodePlanLeg) {
	t.Helper()
	return candidateFixtureWithWatch(t, count, false)
}

func candidateFixtureWithWatch(t *testing.T, count int, watch bool) (*CodeExecutor, *CodePlanLeg) {
	t.Helper()
	root := writeCandidates(t, count)
	if watch {
		repochangetest.Watch(t, root)
		repochangetest.SettleWatch(t, root)
	}
	return openCandidateFixture(t, root)
}

func writeCandidates(t *testing.T, count int) string {
	t.Helper()
	root := t.TempDir()
	for i := range count {
		testutil.FailErr(t, "write candidate", os.WriteFile(filepath.Join(root, fmt.Sprintf("%03d.go", i)), []byte("package p\nfunc Target() {}\n// Target Target\n"), 0600))
	}
	return root
}

func openCandidateFixture(t *testing.T, root string) (*CodeExecutor, *CodePlanLeg) {
	t.Helper()
	c := sourcecatalog.New()
	t.Cleanup(func() { testutil.FailErr(t, "drain catalog", c.Drain(context.Background())) })
	testutil.FailErr(t, "prepare candidates", catalogtest.AwaitIndex(t.Context(), c, "p", sourcecatalog.Root{ID: "r", Path: root}))
	e := NewCodeExecutor(decide.Reranker{})
	e.catalog = c
	return e, &CodePlanLeg{Query: TextExpr{Text: "Target", Phrase: true}, PathRoots: []CodeRoot{{ProjectID: "p", RootID: "r", Path: root}}, Lines: true, Candidates: true, Cap: 2, Progress: &CodeProgress{}, Wall: time.Minute}
}

func TestDeclarationCandidatesAdvanceBoundedFrontier(t *testing.T) {
	e, leg := candidateFixture(t, 5)
	seen := map[string]bool{}
	for attempt, want := range []int{2, 2, 1} {
		report, err := e.Run(t.Context(), PlanLeg{Code: leg})
		testutil.FailErr(t, "advance discovery", err)
		if len(report.Hits) != want || report.Limited != (attempt < 2) {
			t.Fatalf("attempt %d report=%+v", attempt, report)
		}
		for _, hit := range report.Hits {
			if seen[hit.Path] {
				t.Fatalf("revisited %s", hit.Path)
			}
			seen[hit.Path] = true
		}
	}
	if leg.Progress.Root != 1 || len(seen) != 5 {
		t.Fatalf("frontier=%+v seen=%v", leg.Progress, seen)
	}
}

func TestDeclarationCandidatesAdvanceAcrossFreshDependencyReaders(t *testing.T) {
	e, leg := candidateFixtureWithWatch(t, 5, true)
	leg.IncludeDependencies = true
	seen := map[string]bool{}
	for attempt, want := range []int{2, 2, 1} {
		report, err := e.Run(t.Context(), PlanLeg{Code: leg})
		testutil.FailErr(t, "advance private dependency discovery", err)
		if len(report.Hits) != want || report.Limited != (attempt < 2) || hasIssueReason(report.Issues, IssueCatalogRefreshing) {
			t.Fatalf("attempt %d: fresh private reader stalled source progress: %+v", attempt, report)
		}
		for _, hit := range report.Hits {
			if seen[hit.Path] {
				t.Fatalf("private reader revisited %s", hit.Path)
			}
			seen[hit.Path] = true
		}
	}
	if leg.Progress.Root != 1 || len(seen) != 5 {
		t.Fatalf("private discovery frontier=%+v seen=%v", leg.Progress, seen)
	}
}

func TestDeclarationCandidatesDetectContentEpochChange(t *testing.T) {
	for name, include := range map[string]bool{"shared index": false, "private dependency index": true} {
		t.Run(name, func(t *testing.T) {
			e, leg := candidateFixture(t, 3)
			leg.IncludeDependencies = include
			_, err := e.Run(t.Context(), PlanLeg{Code: leg})
			testutil.FailErr(t, "initial candidates", err)
			before := *leg.Progress
			repochangetest.Touch(t, leg.PathRoots[0].Path)
			report, err := e.Run(t.Context(), PlanLeg{Code: leg})
			testutil.FailErr(t, "changed candidates", err)
			if len(report.Hits) != 0 || len(report.Issues) != 1 || report.Issues[0].Reason != IssueCatalogRefreshing || *leg.Progress != before {
				t.Fatalf("changed result=%+v frontier=%+v", report, leg.Progress)
			}
		})
	}
}
func TestDeclarationForegroundCompletionDoesNotRequirePreparation(t *testing.T) {
	e, leg := candidateFixture(t, 2)
	leg.Cap = 10
	release, err := backgroundwork.Process().Acquire(t.Context(), backgroundwork.Request{Lane: leg.PathRoots[0].Path, Resources: []backgroundwork.Resource{backgroundwork.ResourceIO}})
	testutil.FailErr(t, "hold content admission", err)
	defer release()
	report, err := e.Run(t.Context(), PlanLeg{Code: leg})
	testutil.FailErr(t, "foreground candidates", err)
	if len(report.Hits) != 2 || report.Limited || len(report.CoverageIssues(ExecutorSymbol)) != 0 {
		t.Fatalf("foreground=%+v", report)
	}
	// Draining cancels queued preparation even while the admission is held.
	testutil.FailErr(t, "drain blocked preparation", e.catalog.Drain(t.Context()))
}

func TestSymbolBudgetAllocatesEveryPhase(t *testing.T) {
	interactive, complete := BudgetInteractive.SymbolAllocation(), BudgetComplete.SymbolAllocation()
	for budget, allocation := range map[SearchBudget]SymbolAllocation{BudgetInteractive: interactive, BudgetComplete: complete} {
		if allocation.Discovery+allocation.Abbreviation+allocation.Outline != budget.Wall() {
			t.Fatalf("%s allocation=%+v", budget, allocation)
		}
	}
	if complete.Discovery != 5*interactive.Discovery || complete.Abbreviation != 5*interactive.Abbreviation || complete.Outline != 5*interactive.Outline {
		t.Fatalf("allocations: %+v %+v", interactive, complete)
	}
}

func TestDeclarationCandidatesRejectRetiredIndexInstance(t *testing.T) {
	e, leg := candidateFixture(t, 3)
	_, err := e.Run(t.Context(), PlanLeg{Code: leg})
	testutil.FailErr(t, "initial candidate slice", err)
	before := *leg.Progress
	testutil.FailErr(t, "retire catalog", e.catalog.Trees.ClearTreeStores(t.Context(), func() error { return nil }))
	root := leg.PathRoots[0]
	testutil.FailErr(t, "reopen catalog", catalogtest.AwaitIndex(t.Context(), e.catalog, root.ProjectID, sourcecatalog.Root{ID: root.RootID, Path: root.Path}))
	next, err := e.Run(t.Context(), PlanLeg{Code: leg})
	testutil.FailErr(t, "retired continuation", err)
	if len(next.Hits) != 0 || len(next.Issues) != 1 || next.Issues[0].Reason != IssueCatalogRefreshing || *leg.Progress != before {
		t.Fatalf("retired index result=%+v", next)
	}
}

func TestDeclarationCandidatesCanceledRetryKeepsFrontier(t *testing.T) {
	e, leg := candidateFixture(t, 3)
	_, err := e.Run(t.Context(), PlanLeg{Code: leg})
	testutil.FailErr(t, "first candidate slice", err)
	before := *leg.Progress
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = e.Run(ctx, PlanLeg{Code: leg})
	if !errors.Is(err, context.Canceled) || *leg.Progress != before {
		t.Fatalf("canceled scan error=%v frontier=%+v", err, leg.Progress)
	}
	next, err := e.Run(t.Context(), PlanLeg{Code: leg})
	testutil.FailErr(t, "resume discovery", err)
	if len(next.Hits) != 1 || next.Hits[0].Path != "002.go" || next.Limited {
		t.Fatalf("resumed=%+v", next)
	}
}

func hasIssueReason(issues []Issue, reason IssueReason) bool {
	for _, issue := range issues {
		if issue.Reason == reason {
			return true
		}
	}
	return false
}

func TestDeclarationCandidatesChangedEarlierAndEmptyRootsUnderIncompleteCoverage(t *testing.T) {
	t.Run("earlier page edited with unchanged epoch reports truthful gap", func(t *testing.T) {
		e, leg := candidateFixture(t, 4)
		root := leg.PathRoots[0].Path
		if repochange.Coverage(root).Complete {
			t.Fatalf("expected incomplete watch coverage for unwatched temp root")
		}
		first, err := e.Run(t.Context(), PlanLeg{Code: leg})
		testutil.FailErr(t, "first page", err)
		if len(first.Hits) != 2 || !first.Limited || len(first.Issues) != 0 {
			t.Fatalf("first=%+v", first)
		}
		epochBefore := repochange.CurrentEpoch(root)
		testutil.FailErr(t, "overwrite earlier page", os.WriteFile(filepath.Join(root, "000.go"), []byte("package p\nfunc Others() {}\n// Others Others\n"), 0600))
		if repochange.CurrentEpoch(root) != epochBefore {
			t.Fatalf("epoch moved unexpectedly under incomplete coverage")
		}
		next, err := e.Run(t.Context(), PlanLeg{Code: leg})
		testutil.FailErr(t, "second page after edit", err)
		if !hasIssueReason(next.Issues, IssueWatchUnproven) || hasIssueReason(next.Issues, IssueCatalogBounded) || hasIssueReason(next.Issues, IssueSymbolBudget) || hasIssueReason(next.Issues, IssueCatalogRefreshing) {
			t.Fatalf("expected watch_unproven without conflating catalog_bounded/symbol_budget or endless refreshing: next=%+v", next)
		}
	})

	t.Run("previously empty finished root gains file with unchanged epoch reports truthful gap", func(t *testing.T) {
		root0 := t.TempDir()
		root1 := t.TempDir()
		for i := range 4 {
			testutil.FailErr(t, "write root1", os.WriteFile(filepath.Join(root1, fmt.Sprintf("%03d.go", i)), []byte("package p\nfunc Target() {}\n"), 0600))
		}
		c := sourcecatalog.New()
		t.Cleanup(func() { testutil.FailErr(t, "drain catalog", c.Drain(context.Background())) })
		testutil.FailErr(t, "index empty root0", catalogtest.AwaitIndex(t.Context(), c, "p", sourcecatalog.Root{ID: "r0", Path: root0}))
		testutil.FailErr(t, "index root1", catalogtest.AwaitIndex(t.Context(), c, "p", sourcecatalog.Root{ID: "r1", Path: root1}))
		e := NewCodeExecutor(decide.Reranker{})
		e.catalog = c
		leg := &CodePlanLeg{
			Query: TextExpr{Text: "Target", Phrase: true},
			PathRoots: []CodeRoot{
				{ProjectID: "p", RootID: "r0", Path: root0},
				{ProjectID: "p", RootID: "r1", Path: root1},
			},
			Lines: true, Candidates: true, Cap: 2, Progress: &CodeProgress{}, Wall: time.Minute,
		}
		first, err := e.Run(t.Context(), PlanLeg{Code: leg})
		testutil.FailErr(t, "first slice across empty root0 into root1", err)
		if len(first.Hits) != 2 || !first.Limited || leg.Progress.Root != 1 {
			t.Fatalf("first=%+v progress=%+v", first, leg.Progress)
		}
		testutil.FailErr(t, "create file in previously empty root0", os.WriteFile(filepath.Join(root0, "new.go"), []byte("package p\nfunc Target() {}\n"), 0600))
		next, err := e.Run(t.Context(), PlanLeg{Code: leg})
		testutil.FailErr(t, "second slice after empty root0 create", err)
		if !hasIssueReason(next.Issues, IssueWatchUnproven) || hasIssueReason(next.Issues, IssueCatalogBounded) || hasIssueReason(next.Issues, IssueSymbolBudget) || hasIssueReason(next.Issues, IssueCatalogRefreshing) {
			t.Fatalf("expected watch_unproven when finished empty root is unwatched: next=%+v", next)
		}
	})

	t.Run("finished root epoch change invalidates continuation", func(t *testing.T) {
		root0 := t.TempDir()
		root1 := t.TempDir()
		testutil.FailErr(t, "write root0", os.WriteFile(filepath.Join(root0, "000.go"), []byte("package p\nfunc Target() {}\n"), 0600))
		for i := range 3 {
			testutil.FailErr(t, "write root1", os.WriteFile(filepath.Join(root1, fmt.Sprintf("%03d.go", i)), []byte("package p\nfunc Target() {}\n"), 0600))
		}
		repochangetest.Watch(t, root0)
		repochangetest.Watch(t, root1)
		c := sourcecatalog.New()
		t.Cleanup(func() { testutil.FailErr(t, "drain catalog", c.Drain(context.Background())) })
		testutil.FailErr(t, "index root0", catalogtest.AwaitIndex(t.Context(), c, "p", sourcecatalog.Root{ID: "r0", Path: root0}))
		testutil.FailErr(t, "index root1", catalogtest.AwaitIndex(t.Context(), c, "p", sourcecatalog.Root{ID: "r1", Path: root1}))
		e := NewCodeExecutor(decide.Reranker{})
		e.catalog = c
		leg := &CodePlanLeg{
			Query: TextExpr{Text: "Target", Phrase: true},
			PathRoots: []CodeRoot{
				{ProjectID: "p", RootID: "r0", Path: root0},
				{ProjectID: "p", RootID: "r1", Path: root1},
			},
			Lines: true, Candidates: true, Cap: 2, Progress: &CodeProgress{}, Wall: time.Minute,
		}
		first, err := e.Run(t.Context(), PlanLeg{Code: leg})
		testutil.FailErr(t, "first slice across roots", err)
		if len(first.Hits) != 2 || !first.Limited || leg.Progress.Root != 1 {
			t.Fatalf("first=%+v progress=%+v", first, leg.Progress)
		}
		before := *leg.Progress
		repochangetest.Touch(t, root0)
		next, err := e.Run(t.Context(), PlanLeg{Code: leg})
		testutil.FailErr(t, "second slice after finished root epoch change", err)
		if len(next.Hits) != 0 || len(next.Issues) != 1 || next.Issues[0].Reason != IssueCatalogRefreshing || *leg.Progress != before {
			t.Fatalf("expected refreshing for edited finished root: next=%+v progress=%+v", next, leg.Progress)
		}
	})
}

func TestDeclarationCandidatesAdvanceAcrossWatchedAndUnwatchedCoverage(t *testing.T) {
	for _, tc := range []struct {
		name            string
		watch           bool
		disableSentinel bool
	}{
		{name: "complete ordered watch", watch: true},
		{name: "complete but unproven watch", watch: true, disableSentinel: true},
		{name: "incomplete watch coverage", watch: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var e *CodeExecutor
			var leg *CodePlanLeg
			if tc.disableSentinel {
				e, leg = unprovenCandidateFixture(t)
			} else {
				e, leg = candidateFixtureWithWatch(t, 5, tc.watch)
			}
			seen := map[string]bool{}
			for attempt, want := range []int{2, 2, 1} {
				report, err := e.Run(t.Context(), PlanLeg{Code: leg})
				testutil.FailErr(t, "advance discovery", err)
				if len(report.Hits) != want || report.Limited != (attempt < 2) || hasIssueReason(report.CoverageIssues(ExecutorSymbol), IssueCatalogRefreshing) {
					t.Fatalf("attempt %d report=%+v progress=%+v", attempt, report, leg.Progress)
				}
				if attempt > 0 && (!tc.watch || tc.disableSentinel) {
					if !hasIssueReason(report.Issues, IssueWatchUnproven) || hasIssueReason(report.Issues, IssueCatalogBounded) || hasIssueReason(report.Issues, IssueSymbolBudget) {
						t.Fatalf("attempt %d expected watch_unproven under incomplete/unproven watch: %+v", attempt, report)
					}
				}
				for _, hit := range report.Hits {
					if seen[hit.Path] {
						t.Fatalf("revisited %s", hit.Path)
					}
					seen[hit.Path] = true
				}
			}
			if leg.Progress.Root != 1 || leg.Progress.After != "" || len(seen) != 5 {
				t.Fatalf("frontier=%+v seen=%v", leg.Progress, seen)
			}
		})
	}

	t.Run("unchanged multi-page progress with unsaved editor draft under unproven watch", func(t *testing.T) {
		e, leg := unprovenCandidateFixture(t)
		e.drafts = func(context.Context, string, string, int, int64, int64) (CodeDraftOverlay, error) {
			return CodeDraftOverlay{
				Drafts: []CodeDraft{{Path: "000.go", Content: "package p\nfunc Target() { /* unsaved draft */ }\n"}},
			}, nil
		}
		seen := map[string]bool{}
		for attempt, want := range []int{2, 2, 1} {
			report, err := e.Run(t.Context(), PlanLeg{Code: leg})
			testutil.FailErr(t, "advance with editor draft", err)
			if len(report.Hits) != want || report.Limited != (attempt < 2) || hasIssueReason(report.CoverageIssues(ExecutorSymbol), IssueCatalogRefreshing) {
				t.Fatalf("attempt %d report=%+v progress=%+v", attempt, report, leg.Progress)
			}
			if attempt > 0 && !hasIssueReason(report.Issues, IssueWatchUnproven) {
				t.Fatalf("attempt %d missing unproven draft gap: %+v", attempt, report)
			}
			for _, hit := range report.Hits {
				seen[hit.Path] = true
			}
		}
		if leg.Progress.Root != 1 || leg.Progress.After != "" || len(seen) != 5 {
			t.Fatalf("frontier=%+v seen=%v", leg.Progress, seen)
		}
	})

	t.Run("finished roots deduplicate by root path", func(t *testing.T) {
		var finished *finishedCandidateRoots
		finished = appendFinishedCandidateRoot(finished, finishedCandidateRoot{rootPath: "/a"})
		finished = appendFinishedCandidateRoot(finished, finishedCandidateRoot{rootPath: "/a"})
		finished = appendFinishedCandidateRoot(finished, finishedCandidateRoot{rootPath: "/b"})
		if len(finished.roots) != 2 {
			t.Fatalf("expected 2 deduplicated finished roots, got %+v", finished.roots)
		}
	})

	t.Run("unproven continuation preserves real catalog_bounded count", func(t *testing.T) {
		report := ExecutorReport{Code: CodeLegReport{UnobservedDirs: 4}}
		appendUnprovenContinuationGap(&report)
		issues := report.CoverageIssues(ExecutorCode)
		var sawBounded, sawUnproven bool
		for _, issue := range issues {
			if issue.Reason == IssueCatalogBounded && issue.Count == 4 {
				sawBounded = true
			}
			if issue.Reason == IssueWatchUnproven && issue.Count == 0 && issue.Limit == 0 {
				sawUnproven = true
			}
		}
		if !sawBounded || !sawUnproven {
			t.Fatalf("expected both real catalog_bounded count=4 and watch_unproven, got %+v", issues)
		}
	})

	t.Run("watch coverage lost mid-scan", func(t *testing.T) {
		e, leg := candidateFixtureWithWatch(t, 4, true)
		root := leg.PathRoots[0].Path
		first, err := e.Run(t.Context(), PlanLeg{Code: leg})
		testutil.FailErr(t, "first page under complete watch", err)
		if len(first.Hits) != 2 || !first.Limited {
			t.Fatalf("first=%+v", first)
		}
		before := *leg.Progress
		repochange.CloseRoot(root)
		next, err := e.Run(t.Context(), PlanLeg{Code: leg})
		testutil.FailErr(t, "second page after watch close", err)
		if len(next.Hits) != 0 || len(next.Issues) != 1 || next.Issues[0].Reason != IssueCatalogRefreshing || *leg.Progress != before {
			t.Fatalf("expected refreshing when watch coverage drops mid-scan: next=%+v progress=%+v", next, leg.Progress)
		}
	})
}

func TestCandidateWatchIdentityAcrossSettlement(t *testing.T) {
	for _, change := range []string{"unchanged", "detached", "replaced", "before"} {
		t.Run(change, func(t *testing.T) {
			root, replace := repochangetest.RebindableWatch(t)
			epoch := repochange.CurrentEpoch(root)
			continuity := repochange.Coverage(root).Continuity()
			if change == "before" {
				replace()
			}
			// Simulate the acknowledgement from the original stream arriving
			// after a concurrent detach or rebind, without depending on timing.
			settle := func(context.Context, string, time.Duration) repochange.SettleStatus {
				switch change {
				case "detached":
					repochange.CloseRoot(root)
				case "replaced":
					replace()
				}
				return repochange.SettleQuiet
			}
			stale, proven, err := checkCandidateWatchFreshness(t.Context(), root, epoch, continuity, repochange.Coverage(root), settle)
			testutil.FailErr(t, "settle candidate watch", err)
			if !repochange.EpochCurrent(root, epoch) {
				t.Fatal("unexpected epoch change")
			}
			if stale != (change != "unchanged") || proven != (change == "unchanged") {
				t.Errorf("watch %s with unchanged epoch %v yielded stale=%t, proven=%t", change, epoch, stale, proven)
			}
			if change == "before" {
				finished := appendFinishedCandidateRoot(nil, finishedCandidateRoot{rootPath: root, epoch: epoch, continuity: continuity})
				stale, _, err := validateFinishedCandidateRoots(t.Context(), finished)
				testutil.FailErr(t, "validate completed candidate watch", err)
				if !stale {
					t.Fatal("finished root continued across continuity replacement")
				}
			}
		})
	}
}

func TestCandidatePageRejectsEqualEpochReplacement(t *testing.T) {
	root, replace := repochangetest.RebindableWatch(t)
	catalog := sourcecatalog.New()
	t.Cleanup(func() { testutil.FailErr(t, "drain catalog", catalog.Drain(context.Background())) })
	r := sourcecatalog.Root{ID: "r", Path: root}
	testutil.FailErr(t, "prepare empty root", catalogtest.AwaitIndex(t.Context(), catalog, "p", r))
	reader, _, err := catalog.Trees.OpenIndex(t.Context(), "p", r, 0)
	testutil.FailErr(t, "pin original revision", err)
	if reader == nil {
		t.Fatal("original index unavailable")
	}
	defer func() { _ = reader.Close() }()
	e := NewCodeExecutor(decide.Reranker{})
	e.catalog = catalog
	gen := codeGeneration{root: CodeRoot{ProjectID: "p", RootID: r.ID, Path: root}, rootID: r.ID, rootPath: root, reader: reader}
	var report ExecutorReport
	var cursor CodeProgress
	scan := func() bool {
		t.Helper()
		done, err := e.candidatePageScan(t.Context(), gen, pathGlobFilter{}, codeScanSpec{}, 2, &cursor, &report)
		testutil.FailErr(t, "scan candidate page", err)
		return done
	}
	if !scan() || cursor.Revision == 0 || cursor.continuity == 0 || len(report.Issues) != 0 {
		t.Fatalf("first scan cursor=%+v report=%+v", cursor, report)
	}
	replace()
	// Keep the reader pinned so neither revision nor instance can hide the
	// loss of the watcher that justified earlier pages.
	if scan() || !hasIssueReason(report.Issues, IssueCatalogRefreshing) || len(report.Hits) != 0 {
		t.Fatalf("reused candidate reader across continuity replacement: %+v", report)
	}
}

func unprovenCandidateFixture(t *testing.T) (*CodeExecutor, *CodePlanLeg) {
	t.Helper()
	// Darwin chooses its sentinel at attachment. Denying it later leaves an
	// already ordered stream in place and does not exercise this fallback.
	root := writeCandidates(t, 5)
	// Drain fixture writes on an ordered stream before opening one that
	// intentionally cannot order delivery. The latter must never certify
	// startup events or consume a barrier from the first registration.
	repochangetest.Watch(t, root)
	repochangetest.SettleWatch(t, root)
	first := repochange.Coverage(root)
	repochange.CloseRoot(root)
	repochangetest.DisableSentinel(t)
	repochangetest.Watch(t, root)
	if first.SameContinuity(repochange.Coverage(root)) {
		t.Fatal("unproven watch reused the ordered registration")
	}
	e, leg := openCandidateFixture(t, root)
	if coverage := repochange.Coverage(root); !coverage.Complete {
		t.Fatalf("want complete watch coverage: %+v", coverage)
	}
	if status := repochange.SettleRootStatus(t.Context(), root, time.Duration(math.MaxInt64)); status != repochange.SettleUnproven {
		t.Fatalf("want an unproven platform barrier, got %v", status)
	}
	return e, leg
}
