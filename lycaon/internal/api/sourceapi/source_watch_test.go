package sourceapi

import (
	"context"
	"path/filepath"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/project/projecttest"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/sourcefeed"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/sourcescope"
	"github.com/lycaon/lycaon/internal/testutil"
)

// countingInventory records the full passes the handler schedules.
type countingInventory struct {
	mu     sync.Mutex
	passes int
}

func (f *countingInventory) EnsureInventory(context.Context, sourceledger.InventoryRequest) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.passes++
	return nil
}

func (*countingInventory) SuspendInventory(context.Context, string) (func(), error) {
	return func() {}, nil
}

func (*countingInventory) InventoryState(context.Context, string, sourcebranch.ID, int) (sourceledger.InventoryState, error) {
	return sourceledger.InventoryState{Phase: sourceledger.InventoryReady, Complete: true}, nil
}

func (*countingInventory) ObservePaths(context.Context, string, []sourceledger.RootSpec, []sourceledger.PathRef) (int, error) {
	return 0, nil
}

func (f *countingInventory) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.passes
}

// A batch that names its paths moves history for those paths and leaves the
// full pass to windows the watcher could not name.
func TestObserveWorkspaceChangesRoutesNamedBatchesToPaths(t *testing.T) {
	inventory := &countingInventory{}
	server := newSourceHandlerFixture(t, func(d *Deps) { d.SourceInventory = inventory })
	p, err := projecttest.CreateWithRoot(t.Context(), server.Workspace.ProjectRegistry, fixtureTempDir(t, server))
	testutil.FailErr(t, "create project", err)

	server.Watch.observeWorkspaceChanges(t.Context(), p, sourcefeed.ExternalBatch{
		Changes: []sourcefeed.Change{{RootID: p.Roots[0].ID, Path: "a.txt"}},
	})
	server.Views.background.Wait(context.Background())
	if got := inventory.count(); got != 0 {
		t.Fatalf("a named batch scheduled %d full passes", got)
	}

	server.Watch.observeWorkspaceChanges(t.Context(), p, sourcefeed.ExternalBatch{Resync: true})
	server.Views.background.Wait(context.Background())
	if got := inventory.count(); got != 1 {
		t.Fatalf("a resync scheduled %d full passes, want 1", got)
	}
}

// openingScopes runs its function as the catalog begins to open a root, before
// the root's watch, and leaves every root on the default policy.
type openingScopes func(root string)

func (o openingScopes) Catalog(_ context.Context, root string) *sourcescope.Scope {
	o(root)
	return nil
}

// The inventory pass a bound watch starts is parked at the catalog's root
// opening until after Stop, so only the watch's ownership of that pass keeps
// it from reopening the root.
func TestWatchStopDrainsInstallingWatchAndSealsRebind(t *testing.T) {
	repochangetest.Acquire(t)
	root := t.TempDir()
	resolvedRoot, err := filepath.EvalSymlinks(root)
	testutil.FailErr(t, "resolve root", err)
	opening, openingReleased := make(chan struct{}), make(chan struct{})
	var openingOnce, releaseOpeningOnce, releaseSeedOnce sync.Once
	releaseOpening := func() { releaseOpeningOnce.Do(func() { close(openingReleased) }) }
	releaseScopes := sourcecatalog.Process().SetScopes(openingScopes(func(path string) {
		if resolved, err := filepath.EvalSymlinks(path); err == nil && resolved == resolvedRoot {
			openingOnce.Do(func() { close(opening) })
			<-openingReleased
		}
	}))
	t.Cleanup(func() {
		testutil.FailErr(t, "release source scopes", releaseScopes(context.WithoutCancel(t.Context())))
	})
	entered, cancelled, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	server := newSourceHandlerFixture(t, func(d *Deps) {
		d.WatchNeedsSeed = func(string) bool { return true }
		d.CatalogSnapshot = func(ctx context.Context, _ string, _ []sourcecatalog.Root) (sourcecatalog.Snapshot, error) {
			close(entered)
			<-ctx.Done()
			close(cancelled)
			<-release
			return sourcecatalog.Snapshot{}, ctx.Err()
		}
	})
	releaseSeed := func() { releaseSeedOnce.Do(func() { close(release) }) }
	// Runs before the fixture's drain, so a failed step cannot leave it parked.
	t.Cleanup(func() { releaseOpening(); releaseSeed() })
	p, err := projecttest.CreateWithRoot(t.Context(), server.Watch.ProjectRegistry, root)
	testutil.FailErr(t, "create project", err)
	done := make(chan struct{})
	go func() { defer close(done); server.Watch.EnsureSourceWatch(t.Context(), p.ID) }()
	for _, step := range []struct {
		reached <-chan struct{}
		what    string
	}{{entered, "watch seeding did not enter"}, {opening, "inventory did not reach the root opening"}} {
		select {
		case <-step.reached:
		case <-t.Context().Done():
			t.Fatal(step.what)
		}
	}
	server.Watch.Stop(t.Context())
	select {
	case <-cancelled:
	case <-t.Context().Done():
		t.Fatal("watch installation was not canceled")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if server.Watch.Wait(ctx) == nil {
		t.Fatal("watch drain ignored active installation")
	}
	releaseSeed()
	<-done
	if server.Watch.Wait(ctx) == nil {
		t.Fatal("watch drain ignored the inventory pass it started")
	}
	releaseOpening()
	testutil.FailErr(t, "drain watch installation", server.Watch.Wait(t.Context()))
	epoch := server.Watch.Epoch()
	server.Watch.ScheduleSourceInventory(t.Context(), p.ID)
	if server.Watch.Epoch() != epoch {
		t.Fatal("stopped watch admitted an inventory pass")
	}
	if server.Watch.ensureWorkspaceWatch(t.Context(), p) {
		t.Fatal("stopped watch rebound roots")
	}
	// The watcher is keyed by the stored root, which resolves symlinked temp dirs.
	if repochange.Coverage(p.Roots[0].Path).Watching {
		t.Fatal("stopped installation retained root watcher")
	}
}
