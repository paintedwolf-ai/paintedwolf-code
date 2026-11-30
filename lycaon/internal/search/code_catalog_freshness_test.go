package search

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/decide"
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
			report, err := executor.Run(ctx, leg)
			testutil.FailErr(t, "search immediately after rename", err)
			if len(report.Hits) != 1 || report.Hits[0].Path != "created.txt" || report.Hits[0].Line != 1 ||
				len(report.CoverageIssues(ExecutorCode)) != 0 {
				t.Fatalf("complete search did not discover the atomically published file: hits=%+v issues=%+v", report.Hits, report.CoverageIssues(ExecutorCode))
			}
		})
	}
}
