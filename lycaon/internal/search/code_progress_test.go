package search

import (
	"context"
	"errors"
	"fmt"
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
	root := t.TempDir()
	for i := range count {
		testutil.FailErr(t, "write candidate", os.WriteFile(filepath.Join(root, fmt.Sprintf("%03d.go", i)), []byte("package p\nfunc Target() {}\n// Target Target\n"), 0600))
	}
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
	e, leg := candidateFixture(t, 5)
	leg.IncludeDependencies = true
	seen := map[string]bool{}
	for attempt, want := range []int{2, 2, 1} {
		report, err := e.Run(t.Context(), PlanLeg{Code: leg})
		testutil.FailErr(t, "advance private dependency discovery", err)
		if len(report.Hits) != want || report.Limited != (attempt < 2) || len(report.Issues) != 0 {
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
			repochange.Advance(leg.PathRoots[0].Path)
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

func TestDeclarationCandidatesDetectEarlierPageChangeUnderIncompleteCoverage(t *testing.T) {
	t.Run("same-length content edit", func(t *testing.T) {
		e, leg := candidateFixture(t, 4)
		root := leg.PathRoots[0].Path
		if repochange.Coverage(root).Complete {
			t.Fatalf("expected incomplete watch coverage for unwatched temp root")
		}
		first, err := e.Run(t.Context(), PlanLeg{Code: leg})
		testutil.FailErr(t, "first page", err)
		if len(first.Hits) != 2 || !first.Limited {
			t.Fatalf("first=%+v", first)
		}
		before := *leg.Progress
		epochBefore := repochange.CurrentEpoch(root)
		// Same byte length as the initial file, without advancing repochange epoch.
		testutil.FailErr(t, "overwrite earlier page", os.WriteFile(filepath.Join(root, "000.go"), []byte("package p\nfunc Others() {}\n// Others Others\n"), 0600))
		if repochange.CurrentEpoch(root) != epochBefore {
			t.Fatalf("epoch moved unexpectedly under incomplete coverage")
		}
		next, err := e.Run(t.Context(), PlanLeg{Code: leg})
		testutil.FailErr(t, "second page after edit", err)
		if len(next.Hits) != 0 || len(next.Issues) != 1 || next.Issues[0].Reason != IssueCatalogRefreshing || *leg.Progress != before {
			t.Fatalf("expected refreshing without splice: next=%+v progress=%+v", next, leg.Progress)
		}
	})

	t.Run("earlier non-matching file gains match", func(t *testing.T) {
		root := t.TempDir()
		testutil.FailErr(t, "write non-matching", os.WriteFile(filepath.Join(root, "000.go"), []byte("package p\nfunc Others() {}\n"), 0600))
		for i := 1; i < 4; i++ {
			testutil.FailErr(t, "write candidate", os.WriteFile(filepath.Join(root, fmt.Sprintf("%03d.go", i)), []byte("package p\nfunc Target() {}\n"), 0600))
		}
		c := sourcecatalog.New()
		t.Cleanup(func() { testutil.FailErr(t, "drain catalog", c.Drain(context.Background())) })
		testutil.FailErr(t, "prepare candidates", catalogtest.AwaitIndex(t.Context(), c, "p", sourcecatalog.Root{ID: "r", Path: root}))
		e := NewCodeExecutor(decide.Reranker{})
		e.catalog = c
		leg := &CodePlanLeg{Query: TextExpr{Text: "Target", Phrase: true}, PathRoots: []CodeRoot{{ProjectID: "p", RootID: "r", Path: root}}, Lines: true, Candidates: true, Cap: 2, Progress: &CodeProgress{}, Wall: time.Minute}
		first, err := e.Run(t.Context(), PlanLeg{Code: leg})
		testutil.FailErr(t, "first page", err)
		if len(first.Hits) != 2 || !first.Limited {
			t.Fatalf("first=%+v", first)
		}
		before := *leg.Progress
		testutil.FailErr(t, "add target to earlier file", os.WriteFile(filepath.Join(root, "000.go"), []byte("package p\nfunc Target() {}\n"), 0600))
		next, err := e.Run(t.Context(), PlanLeg{Code: leg})
		testutil.FailErr(t, "second page", err)
		if len(next.Hits) != 0 || len(next.Issues) != 1 || next.Issues[0].Reason != IssueCatalogRefreshing || *leg.Progress != before {
			t.Fatalf("expected refreshing for earlier file gaining match: next=%+v", next)
		}
	})

	t.Run("file added in earlier directory", func(t *testing.T) {
		e, leg := candidateFixture(t, 4)
		root := leg.PathRoots[0].Path
		_, err := e.Run(t.Context(), PlanLeg{Code: leg})
		testutil.FailErr(t, "first page", err)
		before := *leg.Progress
		testutil.FailErr(t, "add file in earlier dir", os.WriteFile(filepath.Join(root, "000a.go"), []byte("package p\nfunc Target() {}\n"), 0600))
		next, err := e.Run(t.Context(), PlanLeg{Code: leg})
		testutil.FailErr(t, "second page", err)
		if len(next.Hits) != 0 || len(next.Issues) != 1 || next.Issues[0].Reason != IssueCatalogRefreshing || *leg.Progress != before {
			t.Fatalf("expected refreshing for added file: next=%+v", next)
		}
	})

	t.Run("file deleted on earlier page", func(t *testing.T) {
		e, leg := candidateFixture(t, 4)
		root := leg.PathRoots[0].Path
		_, err := e.Run(t.Context(), PlanLeg{Code: leg})
		testutil.FailErr(t, "first page", err)
		before := *leg.Progress
		testutil.FailErr(t, "delete earlier file", os.Remove(filepath.Join(root, "000.go")))
		next, err := e.Run(t.Context(), PlanLeg{Code: leg})
		testutil.FailErr(t, "second page", err)
		if len(next.Hits) != 0 || len(next.Issues) != 1 || next.Issues[0].Reason != IssueCatalogRefreshing || *leg.Progress != before {
			t.Fatalf("expected refreshing for deleted file: next=%+v", next)
		}
	})

	t.Run("file added in previously empty directory ahead of cursor", func(t *testing.T) {
		root := t.TempDir()
		testutil.FailErr(t, "mkdir empty a", os.MkdirAll(filepath.Join(root, "a"), 0755))
		testutil.FailErr(t, "mkdir b", os.MkdirAll(filepath.Join(root, "b"), 0755))
		for i := range 4 {
			testutil.FailErr(t, "write b file", os.WriteFile(filepath.Join(root, "b", fmt.Sprintf("%03d.go", i)), []byte("package b\nfunc Target() {}\n"), 0600))
		}
		c := sourcecatalog.New()
		t.Cleanup(func() { testutil.FailErr(t, "drain catalog", c.Drain(context.Background())) })
		testutil.FailErr(t, "index tree", catalogtest.AwaitIndex(t.Context(), c, "p", sourcecatalog.Root{ID: "r", Path: root}))
		e := NewCodeExecutor(decide.Reranker{})
		e.catalog = c
		leg := &CodePlanLeg{Query: TextExpr{Text: "Target", Phrase: true}, PathRoots: []CodeRoot{{ProjectID: "p", RootID: "r", Path: root}}, Lines: true, Candidates: true, Cap: 2, Progress: &CodeProgress{}, Wall: time.Minute}
		first, err := e.Run(t.Context(), PlanLeg{Code: leg})
		testutil.FailErr(t, "first page", err)
		if len(first.Hits) != 2 || !first.Limited {
			t.Fatalf("first=%+v", first)
		}
		before := *leg.Progress
		testutil.FailErr(t, "add file in empty a", os.WriteFile(filepath.Join(root, "a", "000.go"), []byte("package a\nfunc Target() {}\n"), 0600))
		next, err := e.Run(t.Context(), PlanLeg{Code: leg})
		testutil.FailErr(t, "second page", err)
		if len(next.Hits) != 0 || len(next.Issues) != 1 || next.Issues[0].Reason != IssueCatalogRefreshing || *leg.Progress != before {
			t.Fatalf("expected refreshing for file added in previously empty dir ahead of cursor: next=%+v", next)
		}
	})

	t.Run("replaced directory symlink escaping root fails closed", func(t *testing.T) {
		root := t.TempDir()
		outside := t.TempDir()
		testutil.FailErr(t, "mkdir sub", os.MkdirAll(filepath.Join(root, "sub"), 0755))
		for i := range 4 {
			body := []byte("package sub\nfunc Target() {}\n")
			testutil.FailErr(t, "write sub file", os.WriteFile(filepath.Join(root, "sub", fmt.Sprintf("%03d.go", i)), body, 0600))
			testutil.FailErr(t, "write outside file", os.WriteFile(filepath.Join(outside, fmt.Sprintf("%03d.go", i)), body, 0600))
		}
		c := sourcecatalog.New()
		t.Cleanup(func() { testutil.FailErr(t, "drain catalog", c.Drain(context.Background())) })
		testutil.FailErr(t, "index tree", catalogtest.AwaitIndex(t.Context(), c, "p", sourcecatalog.Root{ID: "r", Path: root}))
		e := NewCodeExecutor(decide.Reranker{})
		e.catalog = c
		leg := &CodePlanLeg{Query: TextExpr{Text: "Target", Phrase: true}, PathRoots: []CodeRoot{{ProjectID: "p", RootID: "r", Path: root}}, Lines: true, Candidates: true, Cap: 2, Progress: &CodeProgress{}, Wall: time.Minute}
		_, err := e.Run(t.Context(), PlanLeg{Code: leg})
		testutil.FailErr(t, "first page", err)
		before := *leg.Progress
		testutil.FailErr(t, "remove sub", os.RemoveAll(filepath.Join(root, "sub")))
		testutil.FailErr(t, "symlink sub outside root", os.Symlink(outside, filepath.Join(root, "sub")))
		next, err := e.Run(t.Context(), PlanLeg{Code: leg})
		testutil.FailErr(t, "second page", err)
		if len(next.Hits) != 0 || len(next.Issues) != 1 || next.Issues[0].Reason != IssueCatalogRefreshing || *leg.Progress != before {
			t.Fatalf("expected refreshing when directory is replaced by symlink outside root: next=%+v", next)
		}
	})

	t.Run("finished root changed under incomplete coverage", func(t *testing.T) {
		root0 := t.TempDir()
		root1 := t.TempDir()
		testutil.FailErr(t, "write root0", os.WriteFile(filepath.Join(root0, "000.go"), []byte("package p\nfunc Target() {}\n"), 0600))
		for i := range 3 {
			testutil.FailErr(t, "write root1", os.WriteFile(filepath.Join(root1, fmt.Sprintf("%03d.go", i)), []byte("package p\nfunc Target() {}\n"), 0600))
		}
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
		testutil.FailErr(t, "edit finished root0", os.WriteFile(filepath.Join(root0, "000.go"), []byte("package p\nfunc Others() {}\n"), 0600))
		next, err := e.Run(t.Context(), PlanLeg{Code: leg})
		testutil.FailErr(t, "second slice after finished root edit", err)
		if len(next.Hits) != 0 || len(next.Issues) != 1 || next.Issues[0].Reason != IssueCatalogRefreshing || *leg.Progress != before {
			t.Fatalf("expected refreshing for edited finished root: next=%+v progress=%+v", next, leg.Progress)
		}
	})
}

func TestDeclarationCandidatesAdvanceAcrossWatchedAndUnwatchedCoverage(t *testing.T) {
	for _, tc := range []struct {
		name  string
		watch bool
	}{
		{name: "complete watch coverage", watch: true},
		{name: "incomplete watch coverage", watch: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, leg := candidateFixture(t, 5)
			root := leg.PathRoots[0].Path
			if tc.watch {
				repochangetest.Watch(t, root)
			}
			seen := map[string]bool{}
			for attempt, want := range []int{2, 2, 1} {
				report, err := e.Run(t.Context(), PlanLeg{Code: leg})
				testutil.FailErr(t, "advance discovery", err)
				if len(report.Hits) != want || report.Limited != (attempt < 2) || len(report.Issues) != 0 {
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
		})
	}

	t.Run("watch coverage lost mid-scan", func(t *testing.T) {
		e, leg := candidateFixture(t, 4)
		root := leg.PathRoots[0].Path
		repochangetest.Watch(t, root)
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

func TestDeclarationCandidatesIncompleteCoverageBudgetOverflowReportsPartial(t *testing.T) {
	t.Run("byte budget overflow stops without splicing", func(t *testing.T) {
		prev := candidateRevalidateByteLimit
		candidateRevalidateByteLimit = 10
		t.Cleanup(func() { candidateRevalidateByteLimit = prev })

		e, leg := candidateFixture(t, 4)
		first, err := e.Run(t.Context(), PlanLeg{Code: leg})
		testutil.FailErr(t, "first page", err)
		if len(first.Hits) != 2 || !first.Limited {
			t.Fatalf("first=%+v", first)
		}
		second, err := e.Run(t.Context(), PlanLeg{Code: leg})
		testutil.FailErr(t, "second page under budget overflow", err)
		if len(second.Hits) != 0 || second.Limited || len(second.Issues) != 1 || second.Issues[0].Reason != IssueSymbolBudget {
			t.Fatalf("expected terminal partial gap without splicing or endless refreshing: second=%+v", second)
		}
	})

	t.Run("file count bound caps empty files", func(t *testing.T) {
		prev := candidateRevalidateFileLimit
		candidateRevalidateFileLimit = 2
		t.Cleanup(func() { candidateRevalidateFileLimit = prev })

		root := t.TempDir()
		for i := range 3 {
			testutil.FailErr(t, "write empty file", os.WriteFile(filepath.Join(root, fmt.Sprintf("a%02d.go", i)), nil, 0600))
		}
		for i := range 4 {
			testutil.FailErr(t, "write target file", os.WriteFile(filepath.Join(root, fmt.Sprintf("b%02d.go", i)), []byte("package p\nfunc Target() {}\n"), 0600))
		}
		c := sourcecatalog.New()
		t.Cleanup(func() { testutil.FailErr(t, "drain catalog", c.Drain(context.Background())) })
		testutil.FailErr(t, "index tree", catalogtest.AwaitIndex(t.Context(), c, "p", sourcecatalog.Root{ID: "r", Path: root}))
		e := NewCodeExecutor(decide.Reranker{})
		e.catalog = c
		leg := &CodePlanLeg{Query: TextExpr{Text: "Target", Phrase: true}, PathRoots: []CodeRoot{{ProjectID: "p", RootID: "r", Path: root}}, Lines: true, Candidates: true, Cap: 2, Progress: &CodeProgress{}, Wall: time.Minute}
		first, err := e.Run(t.Context(), PlanLeg{Code: leg})
		testutil.FailErr(t, "first page", err)
		if len(first.Hits) != 2 || !first.Limited {
			t.Fatalf("first=%+v", first)
		}
		second, err := e.Run(t.Context(), PlanLeg{Code: leg})
		testutil.FailErr(t, "second page", err)
		if len(second.Hits) != 0 || second.Limited || len(second.Issues) != 1 || second.Issues[0].Reason != IssueSymbolBudget {
			t.Fatalf("expected file-count bound to trigger terminal partial gap: second=%+v", second)
		}
	})
}
