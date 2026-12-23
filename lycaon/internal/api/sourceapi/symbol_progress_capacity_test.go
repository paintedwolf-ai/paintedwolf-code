package sourceapi

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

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

func TestSymbolFederationDoesNotCycleBeyondRetainedProjectCapacity(t *testing.T) {
	e, first, leg := symbolProgressFixture(t, 49)
	projects := []*project.Project{first}
	for range symbolProgressLimit {
		root := t.TempDir()
		repochangetest.ControlStream(t, root, repochange.SettleQuiet)
		for i := range 49 {
			testutil.FailErr(t, "write project declaration", os.WriteFile(filepath.Join(root, fmt.Sprintf("f%03d.go", i)), []byte("package p\nfunc Target() {}\n"), 0600))
		}
		p, err := projecttest.CreateWithRoot(t.Context(), e.registry, root)
		testutil.FailErr(t, "attach project", err)
		projects = append(projects, p)
		testutil.FailErr(t, "prepare project index", catalogtest.AwaitIndex(t.Context(), sourcecatalog.Process(), p.ID, sourcecatalog.Root{ID: p.Roots[0].ID, Path: p.Roots[0].Path}))
		leg.Roots = append(leg.Roots, search.CodeRoot{ProjectID: p.ID, RootID: p.Roots[0].ID, Path: p.Roots[0].Path})
	}
	filter, err := search.CompileSymbolFilter(leg)
	testutil.FailErr(t, "compile federated query", err)
	for attempt := range 2 {
		pending, terminal := 0, 0
		for _, target := range symbolProjects(leg.Roots) {
			result := e.searchProjectSlice(t.Context(), leg, filter, target, unboundedSymbolAllocation, false)
			testutil.FailErr(t, "search project slice", result.err)
			for _, gap := range result.coverage.Gaps {
				switch gap.Reason {
				case projectsource.DeclarationPending:
					pending++
				case projectsource.DeclarationSymbolBudget:
					if gap.Limit != symbolProgressLimit {
						t.Fatalf("retention bound has wrong units: %+v", gap)
					}
					terminal++
				case projectsource.DeclarationTimeBudget, projectsource.DeclarationFilesSkipped,
					projectsource.DeclarationCatalogWarming, projectsource.DeclarationCatalogIncomplete,
					projectsource.DeclarationCatalogRefreshing, projectsource.DeclarationIndexWarming,
					projectsource.DeclarationWatchUnproven:
					t.Fatalf("prepared project has unexpected coverage gap: %+v", gap)
				}
			}
		}
		if attempt == 1 && (pending != 0 || terminal != 1) {
			t.Fatalf("stable %d-project query restarted slices instead of completing retained progress and reporting one capacity bound: pending=%d terminal=%d", len(projects), pending, terminal)
		}
	}
}

func TestSymbolUnretainedForegroundCompletionAndCancellation(t *testing.T) {
	e, p, leg := symbolProgressFixture(t, 1)
	filter, err := search.CompileSymbolFilter(leg)
	testutil.FailErr(t, "compile overflow query", err)
	target := symbolProject{id: p.ID, rootIDs: []string{p.Roots[0].ID}}
	result := e.searchProjectSlice(t.Context(), leg, filter, target, unboundedSymbolAllocation, false)
	testutil.FailErr(t, "complete unretained foreground search", result.err)
	if len(result.hits) != 1 || len(result.coverage.Gaps) != 0 || len(e.progress.entries) != 0 {
		t.Fatalf("complete unretained search acquired a false coverage gap or retained state: %+v", result)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	result = e.searchProjectSlice(ctx, leg, filter, target, unboundedSymbolAllocation, false)
	if !errors.Is(result.err, context.Canceled) || len(e.progress.entries) != 0 {
		t.Fatalf("unretained cancellation=%+v", result)
	}
}

func TestSymbolActiveCacheCapacityDoesNotAdvertiseLostProgress(t *testing.T) {
	e, p, leg := symbolProgressFixture(t, 49)
	for i := range symbolProgressLimit {
		leg.Name = fmt.Sprintf("active%d", i)
		_, release, err := e.progress.acquire(t.Context(), p, leg, nil, true)
		testutil.FailErr(t, "hold active query", err)
		t.Cleanup(release)
	}
	leg.Name = "Target"
	filter, err := search.CompileSymbolFilter(leg)
	testutil.FailErr(t, "compile capacity query", err)
	result := e.searchProjectSlice(t.Context(), leg, filter, symbolProject{id: p.ID, rootIDs: []string{p.Roots[0].ID}, retainProgress: true}, unboundedSymbolAllocation, false)
	testutil.FailErr(t, "search without retained capacity", result.err)
	if len(result.hits) != 48 || len(result.coverage.Gaps) != 1 || result.coverage.Gaps[0].Reason != projectsource.DeclarationSymbolBudget || result.coverage.Gaps[0].Limit != symbolProgressLimit {
		t.Fatalf("unretained slice advertised resumable progress: %+v", result)
	}
}

func TestSymbolFederationConvergesWhenProjectsAreOutOfPhase(t *testing.T) {
	e, _, leg := symbolProgressFixture(t, 49)
	secondRoot := t.TempDir()
	repochangetest.ControlStream(t, secondRoot, repochange.SettleQuiet)
	for i := range 49 {
		testutil.FailErr(t, "write second project declaration", os.WriteFile(filepath.Join(secondRoot, fmt.Sprintf("f%03d.go", i)), []byte("package p\nfunc Target() {}\n"), 0600))
	}
	second, err := projecttest.CreateWithRoot(t.Context(), e.registry, secondRoot)
	testutil.FailErr(t, "attach second project", err)
	testutil.FailErr(t, "prepare second project index", catalogtest.AwaitIndex(t.Context(), sourcecatalog.Process(), second.ID, sourcecatalog.Root{ID: second.Roots[0].ID, Path: second.Roots[0].Path}))
	leg.Roots = append(leg.Roots, search.CodeRoot{ProjectID: second.ID, RootID: second.Roots[0].ID, Path: second.Roots[0].Path})

	// Force the second project one slice behind the first on request 1 without
	// relying on wall-clock timing or OS watcher races.
	entry, release, err := e.progress.acquire(t.Context(), second, leg, []string{second.Roots[0].ID}, true)
	testutil.FailErr(t, "acquire second project progress", err)
	injected := 0
	realDiscovery := entry.discovery
	entry.discovery = func(ctx context.Context, query projectsource.DeclarationSearchQuery) ([]projectsource.DeclarationSearchHit, projectsource.DeclarationCoverage, error) {
		injected++
		if injected == 1 {
			return nil, projectsource.DeclarationCoverage{
				Gaps: []projectsource.DeclarationGap{{Reason: projectsource.DeclarationCatalogRefreshing}},
			}, nil
		}
		return realDiscovery(ctx, query)
	}
	release()

	hasReason := func(issues []search.Issue, reason search.IssueReason) bool {
		for _, issue := range issues {
			if issue.Reason == reason {
				return true
			}
		}
		return false
	}

	// Request 1: first outlines 48/49 (symbol_pending), second reports catalog_refreshing.
	r1, err := e.Run(t.Context(), search.PlanLeg{Symbol: leg})
	testutil.FailErr(t, "out-of-phase request 1", err)
	if len(r1.Hits) != 48 || !hasReason(r1.Issues, search.IssueSymbolPending) || !hasReason(r1.Issues, search.IssueCatalogRefreshing) {
		t.Fatalf("request 1 did not put projects out of phase: hits=%d issues=%+v", len(r1.Hits), r1.Issues)
	}
	// Request 2: first finishes 49/49 while second outlines 48/49 (symbol_pending).
	r2, err := e.Run(t.Context(), search.PlanLeg{Symbol: leg})
	testutil.FailErr(t, "out-of-phase request 2", err)
	if len(r2.Hits) != 97 || !hasReason(r2.Issues, search.IssueSymbolPending) {
		t.Fatalf("request 2 did not retain monotonic progress: hits=%d issues=%+v", len(r2.Hits), r2.Issues)
	}
	// Request 3: first keeps its completed slice while second finishes 49/49;
	// the federated leg converges without oscillating.
	r3, err := e.Run(t.Context(), search.PlanLeg{Symbol: leg})
	testutil.FailErr(t, "out-of-phase request 3", err)
	if len(r3.Hits) != 98 || len(r3.Issues) != 0 {
		t.Fatalf("out-of-phase federated query did not converge on request 3: hits=%d issues=%+v", len(r3.Hits), r3.Issues)
	}
	// Request 4: once the federated leg completed, retained state is cleared so
	// a subsequent fresh search starts cleanly from slice 1 (48 per project).
	r4, err := e.Run(t.Context(), search.PlanLeg{Symbol: leg})
	testutil.FailErr(t, "post-completion fresh request 4", err)
	if len(r4.Hits) != 96 || !hasReason(r4.Issues, search.IssueSymbolPending) {
		t.Fatalf("completed federated query retained stale resume state: hits=%d issues=%+v", len(r4.Hits), r4.Issues)
	}
}

func attachSymbolTestProject(t *testing.T, registry project.Registry, fileCount int) *project.Project {
	t.Helper()
	root := t.TempDir()
	repochangetest.ControlStream(t, root, repochange.SettleQuiet)
	for i := range fileCount {
		testutil.FailErr(t, "write project declaration",
			os.WriteFile(filepath.Join(root, fmt.Sprintf("f%03d.go", i)), []byte("package p\nfunc Target() {}\n"), 0600))
	}
	p, err := projecttest.CreateWithRoot(t.Context(), registry, root)
	testutil.FailErr(t, "attach project", err)
	testutil.FailErr(t, "prepare project index",
		catalogtest.AwaitIndex(t.Context(), sourcecatalog.Process(), p.ID, sourcecatalog.Root{ID: p.Roots[0].ID, Path: p.Roots[0].Path}))
	return p
}

// watchDiscoveryStart reports whether the project's next search calls the
// entry's current discovery. A reset entry searches with a new one, so missed
// closes when that search ends first.
func watchDiscoveryStart(e *SymbolExecutor, entry *symbolProgressEntry, projectID string) (started chan struct{}, missed chan error) {
	started, missed = make(chan struct{}), make(chan error)
	var first sync.Once
	discover := entry.discovery
	entry.discovery = func(ctx context.Context, query projectsource.DeclarationSearchQuery) ([]projectsource.DeclarationSearchHit, projectsource.DeclarationCoverage, error) {
		first.Do(func() { close(started) })
		return discover(ctx, query)
	}
	e.onSliceDone = func(id string) {
		if id == projectID {
			first.Do(func() { close(missed) })
		}
	}
	return started, missed
}

func TestSymbolFederationCleanupRespectsLegBudgetWhenGateClaimed(t *testing.T) {
	e, first, leg := symbolProgressFixture(t, 1)
	second := attachSymbolTestProject(t, e.registry, 1)
	leg.Roots = append(leg.Roots, search.CodeRoot{ProjectID: second.ID, RootID: second.Roots[0].ID, Path: second.Roots[0].Path})

	firstEntry, releaseFirst, err := e.progress.acquire(t.Context(), first, leg, []string{first.Roots[0].ID}, true)
	testutil.FailErr(t, "acquire first progress", err)
	firstDiscovered, firstMissed := watchDiscoveryStart(e, firstEntry, first.ID)
	releaseFirst()

	secondEntry, releaseSecondEntry, err := e.progress.acquire(t.Context(), second, leg, []string{second.Roots[0].ID}, true)
	testutil.FailErr(t, "acquire second progress", err)
	secondInDiscovery := make(chan struct{})
	releaseSecond := make(chan struct{})
	unblockSecond := sync.OnceFunc(func() { close(releaseSecond) })
	realSecond := secondEntry.discovery
	secondEntry.discovery = func(ctx context.Context, query projectsource.DeclarationSearchQuery) ([]projectsource.DeclarationSearchHit, projectsource.DeclarationCoverage, error) {
		close(secondInDiscovery)
		select {
		case <-releaseSecond:
		case <-ctx.Done():
			return nil, projectsource.DeclarationCoverage{}, ctx.Err()
		}
		return realSecond(ctx, query)
	}
	releaseSecondEntry()

	var legCancel context.CancelFunc
	e.legBudget = func(ctx context.Context, _ search.SearchBudget) (context.Context, context.CancelFunc, search.SymbolAllocation) {
		legCtx, cancel := context.WithCancel(ctx)
		legCancel = cancel
		return legCtx, cancel, unboundedSymbolAllocation
	}
	var retainedCalls atomic.Int32
	e.beforeRetain = func() {
		if retainedCalls.Add(1) == 2 {
			// Expire the leg budget right as the final project finishes its slice,
			// before settleFederatedProgress runs.
			legCancel()
		}
	}

	type runOutcome struct {
		report search.ExecutorReport
		err    error
	}
	done := make(chan runOutcome, 1)
	settled := make(chan error, 1)
	joined := make(chan struct{})
	go func() {
		defer close(joined)
		report, runErr := e.Run(t.Context(), search.PlanLeg{Symbol: leg})
		e.onSliceDone(first.ID) // the leg may end before it reaches a project
		done <- runOutcome{report: report, err: runErr}
		settled <- runErr
		close(settled)
	}()

	var gateHeld atomic.Bool
	releaseGate := func() {
		if gateHeld.CompareAndSwap(true, false) {
			firstEntry.gate <- struct{}{}
		}
	}
	defer func() {
		releaseGate()
		unblockSecond()
		<-joined
	}()

	testutil.FailErr(t, "first project enters discovery",
		testutil.WaitForStart(t, "first project enters discovery", firstDiscovered, firstMissed))
	testutil.FailErr(t, "second project enters discovery",
		testutil.WaitForStart(t, "second project enters discovery", secondInDiscovery, settled))
	// Claim firstEntry's gate after first finishes and hold it across leg
	// settlement. If settleFederatedProgress waited on parent ctx instead of
	// legCtx, e.Run would block past leg expiration instead of returning.
	testutil.Receive(t, "claim first progress gate", firstEntry.gate)
	gateHeld.Store(true)
	unblockSecond()

	outcome := testutil.Receive(t, "bounded settlement run completes", done)
	stillComplete := firstEntry.state.Complete()
	releaseGate()

	testutil.FailErr(t, "bounded settlement run", outcome.err)
	if len(outcome.report.Hits) != 2 || len(outcome.report.Issues) != 0 {
		t.Fatalf("unexpected bounded settlement report: hits=%d issues=%+v", len(outcome.report.Hits), outcome.report.Issues)
	}
	if !stillComplete {
		t.Fatal("expired leg cleared progress while a competing caller held its gate")
	}
}

func TestSymbolFederationStaleSettlementPreservesCompetingSameStampProgress(t *testing.T) {
	cases := []struct {
		name               string
		resetBeforeCompete bool
	}{
		{name: "reused completed entry at same stamp", resetBeforeCompete: false},
		{name: "new cycle completed at same stamp", resetBeforeCompete: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e, first, leg1 := symbolProgressFixture(t, 1)
			second := attachSymbolTestProject(t, e.registry, 1)
			third := attachSymbolTestProject(t, e.registry, 49)

			leg1.Roots = append(leg1.Roots, search.CodeRoot{ProjectID: second.ID, RootID: second.Roots[0].ID, Path: second.Roots[0].Path})
			leg2 := *leg1
			leg2.Roots = []search.CodeRoot{
				{ProjectID: first.ID, RootID: first.Roots[0].ID, Path: first.Roots[0].Path},
				{ProjectID: third.ID, RootID: third.Roots[0].ID, Path: third.Roots[0].Path},
			}

			firstEntry, releaseFirst, err := e.progress.acquire(t.Context(), first, leg1, []string{first.Roots[0].ID}, true)
			testutil.FailErr(t, "acquire first progress", err)
			firstDiscovered, firstMissed := watchDiscoveryStart(e, firstEntry, first.ID)
			releaseFirst()

			secondEntry, releaseSecondEntry, err := e.progress.acquire(t.Context(), second, leg1, []string{second.Roots[0].ID}, true)
			testutil.FailErr(t, "acquire second progress", err)
			secondInDiscovery := make(chan struct{})
			releaseSecond := make(chan struct{})
			unblockSecond := sync.OnceFunc(func() { close(releaseSecond) })
			realSecond := secondEntry.discovery
			secondEntry.discovery = func(ctx context.Context, query projectsource.DeclarationSearchQuery) ([]projectsource.DeclarationSearchHit, projectsource.DeclarationCoverage, error) {
				close(secondInDiscovery)
				select {
				case <-releaseSecond:
				case <-ctx.Done():
					return nil, projectsource.DeclarationCoverage{}, ctx.Err()
				}
				return realSecond(ctx, query)
			}
			releaseSecondEntry()

			type runOutcome struct {
				report search.ExecutorReport
				err    error
			}
			leg1Done := make(chan runOutcome, 1)
			leg1Settled := make(chan error, 1)
			leg1Joined := make(chan struct{})
			go func() {
				defer close(leg1Joined)
				report, runErr := e.Run(t.Context(), search.PlanLeg{Symbol: leg1})
				e.onSliceDone(first.ID) // the leg may end before it reaches a project
				leg1Done <- runOutcome{report: report, err: runErr}
				leg1Settled <- runErr
				close(leg1Settled)
			}()
			defer func() {
				unblockSecond()
				<-leg1Joined
			}()

			withFirstGate := func(step string, fn func()) {
				t.Helper()
				testutil.Receive(t, step, firstEntry.gate)
				defer func() { firstEntry.gate <- struct{}{} }()
				fn()
			}

			testutil.FailErr(t, "leg1 first project enters discovery",
				testutil.WaitForStart(t, "leg1 first project enters discovery", firstDiscovered, firstMissed))
			testutil.FailErr(t, "leg1 second project enters discovery",
				testutil.WaitForStart(t, "leg1 second project enters discovery", secondInDiscovery, leg1Settled))

			if tc.resetBeforeCompete {
				// Simulate a competing request resetting firstEntry before starting
				// a fresh cycle at the exact same source stamp.
				withFirstGate("reset first progress before competing leg", func() {
					firstEntry.reset("", nil)
				})
			}

			// Competing leg2 runs while leg1 is paused in second: first completes
			// (reusing or restarting at the exact same stamp) while third remains
			// symbol_pending at 48/49.
			comp1, err := e.Run(t.Context(), search.PlanLeg{Symbol: &leg2})
			testutil.FailErr(t, "competing leg2 slice 1", err)
			if len(comp1.Hits) != 49 || len(comp1.Issues) != 1 || comp1.Issues[0].Reason != search.IssueSymbolPending {
				t.Fatalf("competing leg2 slice 1 unexpected: hits=%d issues=%+v", len(comp1.Hits), comp1.Issues)
			}

			// Let leg1 finish second and run its stale settleFederatedProgress.
			unblockSecond()
			leg1Res := testutil.Receive(t, "leg1 finishes after release", leg1Done)
			testutil.FailErr(t, "leg1 finish", leg1Res.err)
			if len(leg1Res.report.Hits) != 2 || len(leg1Res.report.Issues) != 0 {
				t.Fatalf("leg1 unexpected result: hits=%d issues=%+v", len(leg1Res.report.Hits), leg1Res.report.Issues)
			}

			// Stale leg1 settlement must not have cleared leg2's completed firstEntry.
			var preserved bool
			withFirstGate("check first progress preserved after stale leg1 settlement", func() {
				preserved = firstEntry.state.Complete()
			})
			if !preserved {
				t.Fatal("stale leg1 settlement erased competing leg2 progress at same stamp")
			}

			// Competing leg2 slice 2 must outline only third's 1 remaining
			// pending file (revalidating first without re-outlining it), then
			// clear firstEntry once leg2 settles.
			comp2, err := e.Run(t.Context(), search.PlanLeg{Symbol: &leg2})
			testutil.FailErr(t, "competing leg2 slice 2", err)
			if len(comp2.Hits) != 50 || len(comp2.Issues) != 0 || comp2.Symbol.FilesOutlined != 1 {
				t.Fatalf("competing leg2 slice 2 did not preserve firstEntry progress: hits=%d outlined=%d issues=%+v",
					len(comp2.Hits), comp2.Symbol.FilesOutlined, comp2.Issues)
			}

			var clearedAfterLeg2 bool
			withFirstGate("check first progress cleared after leg2 settlement", func() {
				clearedAfterLeg2 = !firstEntry.state.Complete()
			})
			if !clearedAfterLeg2 {
				t.Fatal("leg2 did not clear completed firstEntry after settling")
			}
		})
	}
}

func TestSymbolExecutorCountsResumedPendingOutlineFiles(t *testing.T) {
	e, _, leg := symbolProgressFixture(t, 49)
	first, err := e.Run(t.Context(), search.PlanLeg{Symbol: leg})
	testutil.FailErr(t, "first slice", err)
	if len(first.Hits) != 48 || first.Symbol.FilesOutlined != 48 {
		t.Fatalf("first slice hits=%d outlined=%d issues=%+v", len(first.Hits), first.Symbol.FilesOutlined, first.Issues)
	}
	second, err := e.Run(t.Context(), search.PlanLeg{Symbol: leg})
	testutil.FailErr(t, "pending-only resumed slice", err)
	if len(second.Hits) != 49 || len(second.Issues) != 0 || second.Symbol.FilesOutlined != 1 {
		t.Fatalf("pending-only resumed slice undercounted outlined files: hits=%d outlined=%d issues=%+v",
			len(second.Hits), second.Symbol.FilesOutlined, second.Issues)
	}
}
