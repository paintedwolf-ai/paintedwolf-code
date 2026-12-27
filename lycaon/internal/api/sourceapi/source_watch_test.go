package sourceapi

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/project/projecttest"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/sourcefeed"
	"github.com/lycaon/lycaon/internal/sourceledger"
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
	p, err := projecttest.CreateWithRoot(t.Context(), server.Workspace.ProjectRegistry, t.TempDir())
	testutil.FailErr(t, "create project", err)

	server.Watch.observeWorkspaceChanges(t.Context(), p, sourcefeed.ExternalBatch{
		Changes: []sourcefeed.Change{{RootID: p.Roots[0].ID, Path: "a.txt"}},
	})
	testutil.FailErr(t, "wait watch work", server.Watch.Wait(t.Context()))
	server.Views.background.Wait(context.Background())
	if got := inventory.count(); got != 0 {
		t.Fatalf("a named batch scheduled %d full passes", got)
	}

	server.Watch.observeWorkspaceChanges(t.Context(), p, sourcefeed.ExternalBatch{Resync: true})
	testutil.FailErr(t, "wait watch work", server.Watch.Wait(t.Context()))
	server.Views.background.Wait(context.Background())
	if got := inventory.count(); got != 1 {
		t.Fatalf("a resync scheduled %d full passes, want 1", got)
	}
}

func TestWatchStopDrainsInstallingWatchAndSealsRebind(t *testing.T) {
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
	root := t.TempDir()
	p, err := projecttest.CreateWithRoot(t.Context(), server.Watch.ProjectRegistry, root)
	testutil.FailErr(t, "create project", err)
	done := make(chan struct{})
	go func() { defer close(done); server.Watch.EnsureSourceWatch(t.Context(), p.ID) }()
	select {
	case <-entered:
	case <-t.Context().Done():
		t.Fatal("watch seeding did not enter")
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
	close(release)
	<-done
	testutil.FailErr(t, "drain watch installation", server.Watch.Wait(t.Context()))
	if server.Watch.ensureWorkspaceWatch(t.Context(), p) {
		t.Fatal("stopped watch rebound roots")
	}
	if repochange.Coverage(root).Watching {
		t.Fatal("stopped installation retained root watcher")
	}
}

type blockingProjectRegistry struct {
	project.Registry
	armed     atomic.Bool
	entered   chan struct{}
	cancelled chan struct{}
	release   chan struct{}
}

func (r *blockingProjectRegistry) Get(ctx context.Context, id string) (*project.Project, error) {
	if r.armed.CompareAndSwap(true, false) {
		close(r.entered)
		select {
		case <-ctx.Done():
			close(r.cancelled)
			<-r.release
		case <-r.release:
		}
		return r.Registry.Get(context.WithoutCancel(ctx), id)
	}
	return r.Registry.Get(ctx, id)
}

func TestHeldWorkspaceInventoryDoesNotReopenStoppedOrSuspendedWatch(t *testing.T) {
	t.Run("stop_project_watch", func(t *testing.T) {
		server := newSourceHandlerFixture(t, func(d *Deps) { d.WatchNeedsSeed = func(string) bool { return false } })
		root := t.TempDir()
		p, err := projecttest.CreateWithRoot(t.Context(), server.Watch.ProjectRegistry, root)
		testutil.FailErr(t, "create project", err)
		t.Cleanup(func() { _ = sourcefeed.StopProjectWatch(context.Background(), p.ID) })

		if !server.Watch.ensureWorkspaceWatch(t.Context(), p) {
			t.Fatal("initial watch binding failed")
		}
		testutil.FailErr(t, "wait initial watch work", server.Watch.Wait(t.Context()))
		server.Views.background.Wait(t.Context())

		reg := &blockingProjectRegistry{
			Registry:  server.Watch.ProjectRegistry,
			entered:   make(chan struct{}),
			cancelled: make(chan struct{}),
			release:   make(chan struct{}),
		}
		server.Watch.ProjectRegistry = reg
		reg.armed.Store(true)

		server.Watch.observeWorkspaceChanges(t.Context(), p, sourcefeed.ExternalBatch{Resync: true})
		testutil.AwaitClosed(t, "inventory held before WarmNavigation", reg.entered)

		stopErrCh := make(chan error, 1)
		go func() {
			stopErrCh <- server.Watch.StopProjectWatch(t.Context(), p.ID)
		}()

		select {
		case <-reg.cancelled:
			close(reg.release)
			testutil.FailErr(t, "stop project watch", <-stopErrCh)
		case stopErr := <-stopErrCh:
			close(reg.release)
			t.Fatalf("StopProjectWatch returned before canceling and draining held inventory (err=%v)", stopErr)
		case <-t.Context().Done():
			close(reg.release)
			t.Fatal("timed out waiting for StopProjectWatch to cancel held inventory")
		}

		testutil.FailErr(t, "wait watch work after stop", server.Watch.Wait(t.Context()))
		server.Views.background.Wait(t.Context())
		if repochange.Coverage(root).Watching {
			t.Fatal("stopped project watch was reopened by held inventory")
		}
	})

	t.Run("suspend_and_resume", func(t *testing.T) {
		server := newSourceHandlerFixture(t, func(d *Deps) { d.WatchNeedsSeed = func(string) bool { return false } })
		root := t.TempDir()
		p, err := projecttest.CreateWithRoot(t.Context(), server.Watch.ProjectRegistry, root)
		testutil.FailErr(t, "create project", err)
		t.Cleanup(func() { _ = sourcefeed.StopProjectWatch(context.Background(), p.ID) })

		if !server.Watch.ensureWorkspaceWatch(t.Context(), p) {
			t.Fatal("initial watch binding failed")
		}
		testutil.FailErr(t, "wait initial watch work", server.Watch.Wait(t.Context()))
		server.Views.background.Wait(t.Context())

		reg := &blockingProjectRegistry{
			Registry:  server.Watch.ProjectRegistry,
			entered:   make(chan struct{}),
			cancelled: make(chan struct{}),
			release:   make(chan struct{}),
		}
		server.Watch.ProjectRegistry = reg
		reg.armed.Store(true)

		server.Watch.observeWorkspaceChanges(t.Context(), p, sourcefeed.ExternalBatch{Resync: true})
		testutil.AwaitClosed(t, "inventory held before WarmNavigation", reg.entered)

		type suspendRes struct {
			resume func()
			err    error
		}
		suspendCh := make(chan suspendRes, 1)
		go func() {
			resume, suspendErr := server.Watch.SuspendProjectWatch(t.Context(), p.ID)
			suspendCh <- suspendRes{resume: resume, err: suspendErr}
		}()

		select {
		case <-reg.cancelled:
			close(reg.release)
		case res := <-suspendCh:
			if res.resume != nil {
				res.resume()
			}
			close(reg.release)
			t.Fatalf("SuspendProjectWatch returned before canceling and draining held inventory (err=%v)", res.err)
		case <-t.Context().Done():
			close(reg.release)
			t.Fatal("timed out waiting for SuspendProjectWatch to cancel held inventory")
		}

		res := <-suspendCh
		testutil.FailErr(t, "suspend project watch", res.err)
		testutil.FailErr(t, "wait watch work while suspended", server.Watch.Wait(t.Context()))
		server.Views.background.Wait(t.Context())
		if repochange.Coverage(root).Watching {
			res.resume()
			t.Fatal("suspended project watch was reopened by held inventory")
		}

		res.resume()
		testutil.FailErr(t, "wait watch work after resume", server.Watch.Wait(t.Context()))
		server.Views.background.Wait(t.Context())
		if repochange.Coverage(root).Watching {
			t.Fatal("resumed project watch reopened without a new start")
		}
		if !server.Watch.ensureWorkspaceWatch(t.Context(), p) || !repochange.Coverage(root).Watching {
			t.Fatal("new start after resume did not bind root watch")
		}
	})
}
