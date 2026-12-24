package sourceapi

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/search"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/symbolsearch"
	catalogtest "github.com/lycaon/lycaon/internal/testsetup/sourcecatalog"
	"github.com/lycaon/lycaon/internal/testutil"
)

// symbolHitPaths indexes a report's hits by path.
func symbolHitPaths(report search.ExecutorReport) map[string]string {
	out := make(map[string]string, len(report.Hits))
	for _, hit := range report.Hits {
		out[hit.Path] = hit.Title
	}
	return out
}

// duringDiscovery runs change once, after the leg's first discovery page has
// been read and before its candidates are outlined.
func duringDiscovery(t *testing.T, e *SymbolExecutor, p *project.Project, leg *search.SymbolPlanLeg, change func()) {
	t.Helper()
	entry, release, err := e.progress.acquire(t.Context(), p, leg, []string{p.Roots[0].ID}, true)
	testutil.FailErr(t, "acquire progress", err)
	defer release()
	discover, done := entry.discovery, false
	entry.discovery = func(ctx context.Context, q projectsource.DeclarationSearchQuery) ([]projectsource.DeclarationSearchHit, projectsource.DeclarationCoverage, error) {
		hits, coverage, err := discover(ctx, q)
		if !done {
			done = true
			change()
		}
		return hits, coverage, err
	}
}

func TestSymbolSearchKeepsUnchangedFilesWhileOthersChange(t *testing.T) {
	const files = 12
	for _, tc := range []struct {
		name   string
		kind   repochange.WorktreeChangeKind
		path   string
		change func(path string) error
	}{
		{"unrelated file edited", repochange.WorktreeChangeContent, "f000.go", func(path string) error {
			return os.WriteFile(path, []byte("package p\nfunc Others() {}\n"), 0600)
		}},
		{"new file created", repochange.WorktreeChangeStructural, "g000.go", func(path string) error {
			return os.WriteFile(path, []byte("package p\nfunc Others() {}\n"), 0600)
		}},
		{"file removed", repochange.WorktreeChangeStructural, "f000.go", os.Remove},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, p, leg := symbolProgressFixture(t, files)
			root := p.Roots[0].Path
			duringDiscovery(t, e, p, leg, func() {
				testutil.FailErr(t, "change a file", tc.change(filepath.Join(root, tc.path)))
				repochangetest.Publish(t, repochange.Event{ProjectDir: root, Kind: repochange.WorktreeChanged,
					Changes: []repochange.WorktreeChange{{Path: tc.path, Kind: tc.kind}}})
			})
			report, err := e.Run(t.Context(), search.PlanLeg{Symbol: leg})
			testutil.FailErr(t, "search during the change", err)
			found := symbolHitPaths(report)
			for i := range files {
				path := fmt.Sprintf("f%03d.go", i)
				if path != tc.path && found[path] != "Target" {
					t.Errorf("lost unchanged %s: hits=%d issues=%+v", path, len(report.Hits), report.Issues)
					break
				}
			}
			if title, shown := found[tc.path]; shown {
				t.Errorf("%s shows %q, which it no longer declares", tc.path, title)
			}
		})
	}
}

func TestSymbolSearchOfAColdRootKeepsWhatItRead(t *testing.T) {
	e, p, leg := symbolProgressFixture(t, 12)
	testutil.FailErr(t, "return the root to cold", sourcecatalog.Process().Trees.ReleaseTreeRoot(t.Context(), p.Roots[0].Path))
	report, err := e.Run(t.Context(), search.PlanLeg{Symbol: leg})
	testutil.FailErr(t, "search the cold root", err)
	if len(report.Hits) != 12 {
		t.Fatalf("cold root lost its declarations: hits=%d issues=%+v", len(report.Hits), report.Issues)
	}
}

// A write in every slice neither restarts the search nor takes away a hit.
func TestSymbolSearchFinishesWhileEverySliceSeesAWrite(t *testing.T) {
	const files = 2*symbolsearch.OutlineFileCap + 24
	const slices = 3 // files / OutlineFileCap, rounded up
	e, p, leg := symbolProgressFixture(t, files)
	root := p.Roots[0].Path
	var report search.ExecutorReport
	for slice := range slices {
		body := fmt.Sprintf("package p\nfunc Others%d() {}\n", slice)
		testutil.FailErr(t, "write another file", os.WriteFile(filepath.Join(root, "noise.go"), []byte(body), 0600))
		repochangetest.Publish(t, repochange.Event{ProjectDir: root, Kind: repochange.WorktreeChanged,
			Changes: []repochange.WorktreeChange{{Path: "noise.go", Kind: repochange.WorktreeChangeUnknown}}})
		var err error
		report, err = e.Run(t.Context(), search.PlanLeg{Symbol: leg})
		testutil.FailErr(t, "search under writes", err)
	}
	if len(report.Hits) != files {
		t.Fatalf("after %d slices: %d of %d hits, issues=%+v", slices, len(report.Hits), files, report.Issues)
	}
}

// An answer without rows is complete only when every file was read.
func TestSymbolSearchClaimsNothingFoundOnlyAfterReadingEveryFile(t *testing.T) {
	e, p, leg := symbolProgressFixture(t, 1)
	path := filepath.Join(p.Roots[0].Path, "f000.go")
	duringDiscovery(t, e, p, leg, func() {
		testutil.FailErr(t, "remove the file", os.Remove(path))
		testutil.FailErr(t, "leave a link the reader refuses", os.Symlink("elsewhere.go", path))
	})
	report, err := e.Run(t.Context(), search.PlanLeg{Symbol: leg})
	testutil.FailErr(t, "search past an unreadable file", err)
	if len(report.Hits) != 0 || len(report.Issues) == 0 {
		t.Fatalf("an unread file passed for an answer: hits=%d issues=%+v", len(report.Hits), report.Issues)
	}
}

// A page of better matches ends the search, so the next one looks at the
// project again.
func TestSymbolSearchWithAFullPageFindsANewFileNextTime(t *testing.T) {
	e, p, leg := symbolProgressFixture(t, 3)
	leg.Cap = 1
	duringDiscovery(t, e, p, leg, func() {
		path := filepath.Join(p.Roots[0].Path, "a.go")
		testutil.FailErr(t, "create a file that ranks first", os.WriteFile(path, []byte("package p\ntype Target struct{}\n"), 0600))
		repochangetest.Publish(t, repochange.Event{ProjectDir: p.Roots[0].Path, Kind: repochange.WorktreeChanged, Changes: []repochange.WorktreeChange{{Path: "a.go", Kind: repochange.WorktreeChangeStructural}}})
	})
	_, err := e.Run(t.Context(), search.PlanLeg{Symbol: leg})
	testutil.FailErr(t, "search while a file appears", err)
	testutil.FailErr(t, "prepare the new index", catalogtest.AwaitIndex(t.Context(), sourcecatalog.Process(), p.ID, sourcecatalog.Root{ID: p.Roots[0].ID, Path: p.Roots[0].Path}))
	next, err := e.Run(t.Context(), search.PlanLeg{Symbol: leg})
	testutil.FailErr(t, "search again", err)
	if symbolHitPaths(next)["a.go"] == "" {
		t.Fatalf("the new file is missing: hits=%v issues=%+v", symbolHitPaths(next), next.Issues)
	}
}
