package projectsource

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/backgroundwork"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestSourceIndexRetainsReadyRootsAlongsideUnavailableRoots(t *testing.T) {
	for _, failed := range []bool{false, true} {
		t.Run(map[bool]string{false: "warming", true: "failed"}[failed], func(t *testing.T) {
			catalog := sourceIndexTestCatalog(t)
			ready := Root{ID: "ready", Path: t.TempDir(), IsPrimary: true}
			testutil.FailErr(t, "write ready file", os.WriteFile(filepath.Join(ready.Path, "target.go"), []byte("source"), 0600))
			project := &Project{ID: "p", Roots: []Root{ready}}
			warmSourceIndex(t, catalog, project)
			other := Root{ID: "other", Path: t.TempDir()}
			if failed {
				other.Path = filepath.Join(other.Path, "absent")
				root := sourcecatalog.Root{ID: other.ID, Path: other.Path}
				testutil.WaitFor(t, "absent root discovery failed", func() bool {
					status, err := catalog.Trees.IndexStatus(t.Context(), project.ID, root)
					testutil.FailErr(t, "observe absent root", err)
					return status.State == sourcecatalog.StateFailed
				})
			} else {
				release, err := backgroundwork.Process().Acquire(t.Context(), backgroundwork.Request{Lane: other.Path, Volume: fspath.VolumesBelow(other.Path).Of(other.Path), Resources: []backgroundwork.Resource{backgroundwork.ResourceMetadata}})
				testutil.FailErr(t, "hold cold metadata", err)
				defer release()
				testutil.FailErr(t, "write cold file", os.WriteFile(filepath.Join(other.Path, "late.go"), []byte("source"), 0600))
			}
			project.Roots = append(project.Roots, other)
			snapshot := (&SourceIndexCache{catalog: catalog}).Snapshot(t.Context(), project)
			defer snapshot.Close()
			matches, err := SearchSourceIndex(t.Context(), snapshot, SourceQuery{Path: "target"}, SourcePathStyle{}, "", nil, 10)
			testutil.FailErr(t, "search ready root", err)
			if snapshot.State != SourceIndexReady || len(matches) != 1 || matches[0].RootID != ready.ID || len(snapshot.Coverage) != 2 {
				t.Fatalf("snapshot=%+v matches=%+v", snapshot, matches)
			}
			var sawReady, sawOther bool
			for _, coverage := range snapshot.Coverage {
				switch coverage.RootID {
				case ready.ID:
					sawReady = true
					if coverage.State != SourceIndexReady {
						t.Fatalf("unexpected ready root coverage: %+v", coverage)
					}
				case other.ID:
					sawOther = true
					if failed && (coverage.State != SourceIndexFailed || coverage.Error == "") {
						t.Fatalf("missing failed root: %+v", coverage)
					}
					if !failed && !coverage.Pending() {
						t.Fatalf("missing pending root: %+v", coverage)
					}
				default:
					t.Fatalf("unexpected root coverage entry: %+v", coverage)
				}
			}
			if !sawReady || !sawOther {
				t.Fatalf("coverage missing expected roots (ready=%v other=%v): %+v", sawReady, sawOther, snapshot.Coverage)
			}
		})
	}
}
