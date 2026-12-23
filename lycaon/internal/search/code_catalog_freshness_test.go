package search

import (
	"context"
	"errors"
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
	"github.com/lycaon/lycaon/internal/workcount"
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

func TestCompleteSearchJoinsRefreshWhileWatcherDeliveryIsHeld(t *testing.T) {
	root := t.TempDir()
	leg := coldLeg(root)
	leg.Code.Budget = BudgetComplete
	r := leg.Code.PathRoots[0]
	testutil.FailErr(t, "seed root", os.WriteFile(filepath.Join(root, "existing.txt"), []byte("original"), 0o600))
	repochangetest.Watch(t, root)
	catalog := sourcecatalog.New()
	t.Cleanup(func() { testutil.FailErr(t, "drain catalog", catalog.Drain(context.Background())) })
	testutil.FailErr(t, "warm root", catalogtest.AwaitIndex(t.Context(), catalog, r.ProjectID, sourcecatalog.Root{ID: r.RootID, Path: root}))

	entered, releaseDelivery := repochangetest.HoldDeliverySynced(t, root)
	defer releaseDelivery()
	staged := filepath.Join(t.TempDir(), "staged")
	testutil.FailErr(t, "stage", os.WriteFile(staged, []byte("needle"), 0o600))
	testutil.FailErr(t, "publish", os.Rename(staged, filepath.Join(root, "published.txt")))
	repochange.NotifyWorktreeDebounced(t.Context(), root, []string{"published.txt"}, repochange.SourceWatcher)
	repochangetest.AwaitDeliveryHeld(t, entered, releaseDelivery)

	release, err := holdSearchDirectoryLane(t.Context(), root)
	testutil.FailErr(t, "hold catalog refresh", err)
	defer release()
	executor := &CodeExecutor{catalog: catalog}
	ctx, cancel := context.WithCancel(workcount.Operation(t.Context(), t.Name()))
	defer cancel()
	waits := workcount.For("blocking_waits")
	key := t.Name() + "." + string(workcount.WaitCatalogReadiness)
	before := waits.Count(key)
	result := make(chan error, 1)
	go func() {
		_, runErr := executor.Run(ctx, leg)
		result <- runErr
	}()
	testutil.WaitFor(t, "complete search joins the held refresh", func() bool {
		select {
		case err := <-result:
			t.Fatalf("search returned while delivery and refresh were held: %v", err)
		default:
		}
		return waits.Count(key) > before
	})
	cancel()
	if err := testutil.Receive(t, "cancel catalog join", result); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled search returned %v", err)
	}

	interactive := *leg.Code
	interactive.Budget = BudgetInteractive
	partial, err := executor.Run(t.Context(), PlanLeg{Code: &interactive})
	testutil.FailErr(t, "read while refreshing", err)
	if !hasCoverageIssue(partial.CoverageIssues(ExecutorCode), IssueCatalogRefreshing) {
		t.Fatalf("interactive search omitted pending refresh: %+v", partial)
	}

	expired := *leg.Code
	expired.PathRoots = append(expired.PathRoots, CodeRoot{ProjectID: r.ProjectID, RootID: "later", Path: t.TempDir()})
	bounded := &CodeExecutor{catalog: catalog, legDeadline: expiredCodeLegDeadline}
	incomplete, err := bounded.Run(t.Context(), PlanLeg{Code: &expired})
	testutil.FailErr(t, "exhausted leg", err)
	if !incomplete.TimedOut || !hasCoverageIssue(incomplete.CoverageIssues(ExecutorCode), IssueTimeBudget) {
		t.Fatalf("exhausted search hid unfinished roots: %+v", incomplete)
	}

	release()
	report, err := executor.Run(t.Context(), leg)
	testutil.FailErr(t, "complete search during watcher lag", err)
	if len(report.Hits) != 1 || report.Hits[0].Path != "published.txt" || len(report.CoverageIssues(ExecutorCode)) != 0 {
		t.Fatalf("complete search did not use refreshed generation: %+v", report)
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

// TestResolveSearchCodeGenerationFailsClosedAcrossAllNonQuietSettleStatuses
// proves that every non-quiet repochange.SettleStatus in [0, SettleStatusCount)
// invalidates the cached catalog root so complete search sees unnotified writes,
// while SettleQuiet with complete watch coverage reuses the warm generation.
func TestResolveSearchCodeGenerationFailsClosedAcrossAllNonQuietSettleStatuses(t *testing.T) {
	if repochange.SettleStatusCount <= 1 {
		t.Fatalf("incomplete SettleStatus domain discovery: count=%d", repochange.SettleStatusCount)
	}
	ctx := t.Context()
	catalog := sourcecatalog.Process()
	completeCoverage := func(string) repochange.WatchCoverage {
		return repochange.WatchCoverage{Watching: true, Complete: true}
	}

	checkedNonQuiet := 0
	for status := repochange.SettleStatus(0); status < repochange.SettleStatusCount; status++ {
		path := t.TempDir()
		testutil.FailErr(t, "seed file", os.WriteFile(filepath.Join(path, "seed.txt"), []byte("seed\n"), 0o600))
		root := CodeRoot{ProjectID: fmt.Sprintf("p-settle-%d", status), RootID: fmt.Sprintf("r-settle-%d", status), Path: path}
		testutil.FailErr(t, "warm initial catalog", catalogtest.AwaitIndex(ctx, catalog, root.ProjectID,
			sourcecatalog.Root{ID: root.RootID, Path: root.Path}))

		// Write a new file on an unwatched temp dir so the warm catalog only
		// discovers it if resolveSearchCodeGenerationWith invalidates the root.
		probe := fmt.Sprintf("probe_%d.txt", status)
		testutil.FailErr(t, "write probe file", os.WriteFile(filepath.Join(path, probe), []byte("probe\n"), 0o600))

		gen, err := resolveSearchCodeGenerationWith(
			ctx, catalog, root, time.Now().Add(30*time.Second), BudgetComplete, codeIndexSelection{},
			func(context.Context, string, time.Duration) repochange.SettleStatus { return status },
			completeCoverage,
		)
		if err != nil {
			// Awaiting the invalidated refresh is valid; open once ready.
			if !errors.Is(err, errCodeCatalogWarming) {
				t.Fatalf("status %d resolveSearchCodeGenerationWith: %v", status, err)
			}
			testutil.FailErr(t, "await invalidated refresh", catalogtest.AwaitIndex(ctx, catalog, root.ProjectID,
				sourcecatalog.Root{ID: root.RootID, Path: root.Path}))
			gen, err = openCodeGeneration(ctx, catalog, root, time.Now().Add(30*time.Second), 0)
			testutil.FailErr(t, "open refreshed generation", err)
		}
		entries, err := gen.reader.FilePage(ctx, sourcecatalog.FileScope{Audience: sourcecatalog.HumanAudience, IncludeHidden: true}, "", 100)
		gen.reader.Close()
		testutil.FailErr(t, "read entries", err)

		foundProbe := false
		for _, entry := range entries {
			if entry.Path == probe {
				foundProbe = true
				break
			}
		}
		if status == repochange.SettleQuiet {
			if foundProbe {
				t.Fatalf("SettleQuiet unexpectedly invalidated warm catalog and discovered unnotified %s", probe)
			}
			continue
		}
		checkedNonQuiet++
		if !foundProbe {
			t.Fatalf("non-quiet status %d failed open: did not invalidate warm catalog to discover %s", status, probe)
		}
	}
	if checkedNonQuiet != int(repochange.SettleStatusCount)-1 {
		t.Fatalf("checked %d non-quiet SettleStatus values, want %d", checkedNonQuiet, int(repochange.SettleStatusCount)-1)
	}
}
