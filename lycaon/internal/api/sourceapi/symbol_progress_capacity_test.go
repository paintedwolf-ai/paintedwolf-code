package sourceapi

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/project/projecttest"
	"github.com/lycaon/lycaon/internal/projectsource"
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
			result := e.searchProject(t.Context(), leg, filter, target, unboundedSymbolAllocation)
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
					projectsource.DeclarationCatalogRefreshing, projectsource.DeclarationIndexWarming:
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
	result := e.searchProject(t.Context(), leg, filter, target, unboundedSymbolAllocation)
	testutil.FailErr(t, "complete unretained foreground search", result.err)
	if len(result.hits) != 1 || len(result.coverage.Gaps) != 0 || len(e.progress.entries) != 0 {
		t.Fatalf("complete unretained search acquired a false coverage gap or retained state: %+v", result)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	result = e.searchProject(ctx, leg, filter, target, unboundedSymbolAllocation)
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
	result := e.searchProject(t.Context(), leg, filter, symbolProject{id: p.ID, rootIDs: []string{p.Roots[0].ID}, retainProgress: true}, unboundedSymbolAllocation)
	testutil.FailErr(t, "search without retained capacity", result.err)
	if len(result.hits) != 48 || len(result.coverage.Gaps) != 1 || result.coverage.Gaps[0].Reason != projectsource.DeclarationSymbolBudget || result.coverage.Gaps[0].Limit != symbolProgressLimit {
		t.Fatalf("unretained slice advertised resumable progress: %+v", result)
	}
}

func TestSymbolFederationConvergesWhenProjectsAreOutOfPhase(t *testing.T) {
	e, first, leg := symbolProgressFixture(t, 49)
	secondRoot := t.TempDir()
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
