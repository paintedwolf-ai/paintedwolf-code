package search

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/decide"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	catalogtest "github.com/lycaon/lycaon/internal/testsetup/sourcecatalog"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestCompleteCodeSearchSeesImmediateAtomicCreate(t *testing.T) {
	for _, disableBarrier := range []bool{false, true} {
		name := "native watcher barrier"
		if disableBarrier {
			name = "watcher barrier unavailable"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			path := t.TempDir()
			target := filepath.Join(path, "created.txt")
			testutil.FailErr(t, "seed attached tree", os.WriteFile(filepath.Join(path, "existing.txt"), []byte("existing\n"), 0o600))
			root := CodeRoot{ProjectID: "p", RootID: "r", Path: path}
			catalog := sourcecatalog.Process()
			repochangetest.Watch(t, path)
			testutil.FailErr(t, "settle initial source catalog", catalogtest.AwaitIndex(ctx, catalog, root.ProjectID,
				sourcecatalog.Root{ID: root.RootID, Path: root.Path}))

			executor := NewCodeExecutor(decide.Reranker{})
			leg := PlanLeg{Code: &CodePlanLeg{
				Query: TextExpr{Text: "created-only-needle"}, PathRoots: []CodeRoot{root}, Lines: true, Budget: BudgetComplete,
			}}
			clean, err := executor.Run(ctx, leg)
			testutil.FailErr(t, "complete clean root search", err)
			if len(clean.Hits) != 0 || len(clean.CoverageIssues(ExecutorCode)) != 0 {
				t.Fatalf("clean watched root introduced a gap: hits=%+v issues=%+v", clean.Hits, clean.CoverageIssues(ExecutorCode))
			}

			if disableBarrier {
				repochangetest.DisableSentinel(t)
			}
			staged := filepath.Join(t.TempDir(), "rename-source")
			testutil.FailErr(t, "stage new source", os.WriteFile(staged, []byte("created-only-needle\n"), 0o600))
			testutil.FailErr(t, "atomically publish new source", os.Rename(staged, target))
			published := repochange.CurrentEpoch(path)
			report, err := executor.Run(ctx, leg)
			testutil.FailErr(t, "search immediately after rename", err)
			issues := report.CoverageIssues(ExecutorCode)
			if len(report.Hits) != 1 || report.Hits[0].Path != "created.txt" || report.Hits[0].Line != 1 {
				t.Fatalf("complete search did not discover the atomically published file: hits=%+v issues=%+v", report.Hits, issues)
			}
			// Without the barrier nothing orders the watcher's own delivery of
			// the rename before the search. A delivery published while the
			// search runs leaves the catalog refreshing, which the report must
			// declare; any other gap is a defect.
			concurrent := (disableBarrier || !repochange.PlatformBarrierOrdered) && !repochange.EpochCurrent(path, published)
			if len(issues) != 0 && (!concurrent || len(issues) != 1 || issues[0].Reason != IssueCatalogRefreshing) {
				t.Fatalf("complete search reported a gap (delivery during search %v): %+v", concurrent, issues)
			}
		})
	}
}

func TestRepeatedUnchangedCodeSearchWarmCatalogCost(t *testing.T) {
	ctx := t.Context()
	path := t.TempDir()
	for i := range 500 {
		dir := filepath.Join(path, fmt.Sprintf("pkg_%02d", i%20))
		testutil.FailErr(t, "mkdir", os.MkdirAll(dir, 0o755))
		body := fmt.Sprintf("package pkg%02d\n// warm catalog file %d\n", i%20, i)
		if i == 0 {
			body += "const warmNeedle = \"found\"\n"
		}
		testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(dir, fmt.Sprintf("file_%03d.go", i)), []byte(body), 0o600))
	}
	root := CodeRoot{ProjectID: "p-warm", RootID: "r-warm", Path: path}
	catalog := sourcecatalog.Process()
	repochangetest.Watch(t, path)
	testutil.FailErr(t, "settle initial source catalog", catalogtest.AwaitIndex(ctx, catalog, root.ProjectID,
		sourcecatalog.Root{ID: root.RootID, Path: root.Path}))

	executor := NewCodeExecutor(decide.Reranker{})
	interactiveLeg := PlanLeg{Code: &CodePlanLeg{
		Query: TextExpr{Text: "warmNeedle"}, PathRoots: []CodeRoot{root}, Lines: true, Budget: BudgetInteractive,
	}}
	completeLeg := PlanLeg{Code: &CodePlanLeg{
		Query: TextExpr{Text: "warmNeedle"}, PathRoots: []CodeRoot{root}, Lines: true, Budget: BudgetComplete,
	}}

	t0 := time.Now()
	iRep, err := executor.Run(ctx, interactiveLeg)
	iDur := time.Since(t0)
	testutil.FailErr(t, "interactive warm search", err)

	t1 := time.Now()
	cRep1, err := executor.Run(ctx, completeLeg)
	cDur1 := time.Since(t1)
	testutil.FailErr(t, "complete warm search 1", err)

	t2 := time.Now()
	cRep2, err := executor.Run(ctx, completeLeg)
	cDur2 := time.Since(t2)
	testutil.FailErr(t, "complete warm search 2", err)

	if len(iRep.Hits) != 1 || len(cRep1.Hits) != 1 || len(cRep2.Hits) != 1 {
		t.Fatalf("hits = (interactive=%d complete1=%d complete2=%d), want (1, 1, 1)",
			len(iRep.Hits), len(cRep1.Hits), len(cRep2.Hits))
	}
	t.Logf("500-file warm catalog search (ordered=%v): interactive=%v (issues=%d) complete1=%v (issues=%d) complete2=%v (issues=%d)",
		repochange.PlatformBarrierOrdered, iDur, len(iRep.CoverageIssues(ExecutorCode)),
		cDur1, len(cRep1.CoverageIssues(ExecutorCode)),
		cDur2, len(cRep2.CoverageIssues(ExecutorCode)))
}
