package survey

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/sourcescope"
	"github.com/lycaon/lycaon/internal/testutil"
)

// buildSteps runs one step in each catalog build, after the build took its
// pending changes and before it reads the disk.
type buildSteps chan func()

func (s buildSteps) Catalog(context.Context, string) *sourcescope.Scope {
	select {
	case step := <-s:
		step()
	default:
	}
	return nil
}

// watchedCatalog holds a settled list of a.go in a root whose watch is complete.
// Only the test reports changes.
func watchedCatalog(t *testing.T) (*sourcecatalog.Catalog, projectroot.RootRef) {
	t.Helper()
	root := projectroot.RootRef{ID: "root", Path: filepath.Join(t.TempDir(), "project")}
	writeInventoryTree(t, root.Path, "a.go")
	repochangetest.Acquire(t)
	repochangetest.ControlStream(t, root.Path, repochange.SettleQuiet)
	repochange.EnsureRoot(t.Context(), root.Path)
	t.Cleanup(func() { repochange.CloseRoot(root.Path) })
	testutil.WaitFor(t, "root watch is complete", func() bool { return repochange.Coverage(root.Path).Complete })
	// The opening of a watch is itself a delayed change, so the delay is held only now.
	t.Cleanup(repochange.UseDebounce(t.Context(), time.Hour))

	catalog := sourcecatalog.New()
	t.Cleanup(func() { testutil.FailErr(t, "drain catalog", catalog.Drain(context.WithoutCancel(t.Context()))) })
	t.Cleanup(repochange.RegisterObserver(func(_ context.Context, event repochange.Event) {
		catalog.InvalidateRoot(event.ProjectDir, event.Paths...)
	}))
	inventory, err := sourceInventoryForScope(t.Context(), catalog, root.Path, root, root.Path)
	testutil.FailErr(t, "build the first list", err)
	if inventory.stale || inventory.live {
		t.Fatalf("first list = {stale:%t live:%t}, want a current one", inventory.stale, inventory.live)
	}
	return catalog, root
}

func reportChange(t *testing.T, root projectroot.RootRef, paths ...string) {
	t.Helper()
	repochange.Notify(t.Context(), repochange.Event{
		ProjectDir: root.Path, Kind: repochange.WorktreeChanged, Source: repochange.SourceWatcher, Paths: paths,
	})
}

// A file written while the list is rebuilt belongs to the next build. Until
// that build ends, survey finds the file on the disk.
func TestSurveyFindsAFileTheMovingListLacks(t *testing.T) {
	for _, tc := range []struct {
		name      string
		published bool
	}{
		{name: "survey_waits_for_the_moving_build"},
		{name: "moving_list_already_published", published: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			catalog, root := watchedCatalog(t)
			steps := make(buildSteps, 2)
			release := make(chan struct{})
			catalog.SetScopes(steps)
			t.Cleanup(func() { close(release) })
			steps <- func() {
				writeInventoryTree(t, root.Path, "late.go")
				reportChange(t, root, "late.go")
			}
			steps <- func() { <-release }

			reportChange(t, root, "a.go")
			if tc.published {
				moving, err := catalog.Snapshot(t.Context(), root.Path, []sourcecatalog.Root{{ID: root.ID, Path: root.Path}})
				testutil.FailErr(t, "publish the moving list", err)
				if !moving.Moving {
					t.Fatal("the list settled although a file was written during its build")
				}
			}
			inventory, err := sourceInventoryForScope(t.Context(), catalog, root.Path, root, root.Path)
			testutil.FailErr(t, "survey", err)
			if got, want := inventoryPaths(t, inventory), map[string]int{"a.go": 1, "late.go": 1}; !maps.Equal(got, want) {
				t.Fatalf("survey = %v, want %v", got, want)
			}
		})
	}
}

// A change that is known but has not reached the catalog yet leaves the list
// unsettled for every scope: survey finds the new file on the disk.
func TestSurveyFindsAFileWhoseChangeIsUnderWay(t *testing.T) {
	for _, scope := range []string{".", "dir"} {
		t.Run(scope, func(t *testing.T) {
			catalog, root := watchedCatalog(t)
			writeInventoryTree(t, root.Path, "dir/late.go")
			repochange.NotifyWorktreeDebounced(t.Context(), root.Path, []string{"dir/late.go"}, repochange.SourceWatcher)

			inventory, err := sourceInventoryForScope(t.Context(), catalog, root.Path, root, filepath.Join(root.Path, scope))
			testutil.FailErr(t, "survey", err)
			if got := inventoryPaths(t, inventory); got["dir/late.go"] == 0 {
				t.Fatalf("survey = %v, want dir/late.go", got)
			}
		})
	}
}

// diskBackAfterObserve returns the root to its place once the catalog has answered.
type diskBackAfterObserve struct {
	*sourcecatalog.Catalog
	restore func()
}

func (c diskBackAfterObserve) ObserveWithin(ctx context.Context, projectID string, roots []sourcecatalog.Root, grace time.Duration) (sourcecatalog.Snapshot, bool, error) {
	defer c.restore()
	return c.Catalog.ObserveWithin(ctx, projectID, roots, grace)
}

// A list whose rebuild failed is not current: survey joins it with the disk,
// and a caller that needs a current list gets the failure.
func TestSurveyDoesNotTakeTheListBehindAFailedBuildForCurrent(t *testing.T) {
	catalog, root := watchedCatalog(t)
	writeInventoryTree(t, root.Path, "late.go")
	reportChange(t, root)
	away := root.Path + "-away"
	testutil.FailErr(t, "take the disk away", os.Rename(root.Path, away))

	roots := []sourcecatalog.Root{{ID: root.ID, Path: root.Path}}
	if snapshot, err := catalog.Snapshot(t.Context(), root.Path, roots); !errors.Is(err, sourcecatalog.ErrRefreshUnresolved) {
		t.Errorf("Snapshot = revision %d with error %v, want an unresolved refresh", snapshot.Revision, err)
	}
	if snapshot, err := catalog.Observe(t.Context(), root.Path, roots); !errors.Is(err, sourcecatalog.ErrRefreshUnresolved) {
		t.Errorf("Observe = revision %d with error %v, want an unresolved refresh", snapshot.Revision, err)
	}

	observed := diskBackAfterObserve{Catalog: catalog, restore: func() {
		testutil.FailErr(t, "bring the disk back", os.Rename(away, root.Path))
	}}
	inventory, err := sourceInventoryForScope(t.Context(), observed, root.Path, root, root.Path)
	testutil.FailErr(t, "survey", err)
	if got, want := inventoryPaths(t, inventory), map[string]int{"a.go": 1, "late.go": 1}; !maps.Equal(got, want) {
		t.Fatalf("survey = %v, want %v", got, want)
	}
}
