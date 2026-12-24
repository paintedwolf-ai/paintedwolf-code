package search

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	catalogtest "github.com/lycaon/lycaon/internal/testsetup/sourcecatalog"
	"github.com/lycaon/lycaon/internal/testutil"
)

// The walk goes on behind its cursor when the project changes. A file that
// lands before the cursor is missed, so the walk says it is incomplete and the
// next one finds it.
func TestDeclarationCandidatesContinueInAChangedProject(t *testing.T) {
	const files = 5
	e, leg := candidateFixtureWithWatch(t, files, true)
	root := leg.PathRoots[0]
	walk := func() (paths map[string]int, changed bool) {
		paths = map[string]int{}
		for page := 0; leg.Progress.Root < len(leg.PathRoots); page++ {
			if page > files {
				t.Fatalf("walk made no progress: frontier=%+v found=%v", leg.Progress, paths)
			}
			report, err := e.Run(t.Context(), PlanLeg{Code: leg})
			testutil.FailErr(t, "advance the walk", err)
			for _, hit := range report.Hits {
				paths[hit.Path]++
			}
			changed = changed || hasIssueReason(report.Issues, IssueCatalogRefreshing)
			if page == 0 {
				testutil.FailErr(t, "add a file before the cursor", os.WriteFile(filepath.Join(root.Path, "000a.go"), []byte("package p\nfunc Target() {}\n"), 0600))
				repochangetest.Publish(t, repochange.Event{ProjectDir: root.Path, Kind: repochange.WorktreeChanged,
					Changes: []repochange.WorktreeChange{{Path: "000a.go", Kind: repochange.WorktreeChangeStructural}}})
				testutil.FailErr(t, "index the new file", catalogtest.AwaitIndex(t.Context(), e.catalog, root.ProjectID, sourcecatalog.Root{ID: root.RootID, Path: root.Path}))
			}
		}
		return paths, changed
	}
	first, changed := walk()
	if len(first) != files || first["000a.go"] != 0 || !changed {
		t.Fatalf("changed walk found %v, says changed=%v; want the %d files it started with and the gap named", first, changed, files)
	}
	for path, times := range first {
		if times != 1 {
			t.Errorf("%s was visited %d times", path, times)
		}
	}
	*leg.Progress = CodeProgress{}
	if next, _ := walk(); next["000a.go"] != 1 {
		t.Fatalf("the next walk misses the new file: %v", next)
	}
}
