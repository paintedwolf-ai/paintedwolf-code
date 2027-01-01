package sourceapi

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/project/projecttest"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/sourcefeed"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testutil"
)

// countingInventory records the full passes the handler schedules.
type countingInventory struct {
	mu         sync.Mutex
	passes     int
	named      int
	headRested bool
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

func (f *countingInventory) HeadMovedSincePass(context.Context, string, []sourceledger.RootSpec) bool {
	return !f.headRested
}

func (f *countingInventory) ObservePaths(_ context.Context, _ string, _ []sourceledger.RootSpec, paths []sourceledger.PathRef) (int, error) {
	f.named += len(paths)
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

	server.Watch.observeWorkspaceChanges(t.Context(), p, sourcefeed.ExternalBatch{RefsChanged: true})
	server.Views.background.Wait(context.Background())
	if got := inventory.count(); got != 0 {
		t.Fatalf("a changed remote branch scheduled %d full passes", got)
	}

	// Another checkout of the repository moved its branch.
	inventory.headRested, inventory.named = true, 0
	server.Watch.observeWorkspaceChanges(t.Context(), p, sourcefeed.ExternalBatch{
		HeadMoved: true, Changes: []sourcefeed.Change{{RootID: p.Roots[0].ID, Path: "a.txt"}},
	})
	testutil.FailErr(t, "wait watch work", server.Watch.Wait(t.Context()))
	if got := inventory.count(); got != 0 || inventory.named != 1 {
		t.Fatalf("another checkout's branch scheduled %d full passes and recorded %d named paths", got, inventory.named)
	}

	inventory.headRested = false
	server.Watch.observeWorkspaceChanges(t.Context(), p, sourcefeed.ExternalBatch{HeadMoved: true})
	testutil.FailErr(t, "wait watch work", server.Watch.Wait(t.Context()))
	if got := inventory.count(); got != 1 {
		t.Fatalf("the checkout's own move scheduled %d full passes, want 1", got)
	}

	server.Watch.observeWorkspaceChanges(t.Context(), p, sourcefeed.ExternalBatch{Resync: true})
	testutil.FailErr(t, "wait watch work", server.Watch.Wait(t.Context()))
	server.Views.background.Wait(context.Background())
	if got := inventory.count(); got != 2 {
		t.Fatalf("a resync scheduled %d full passes, want 1", got-1)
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
		reg := &blockingProjectRegistry{
			Registry:  projecttest.NewRegistry(t),
			entered:   make(chan struct{}),
			cancelled: make(chan struct{}),
			release:   make(chan struct{}),
		}
		server := newSourceHandlerFixture(t, func(d *Deps) {
			d.WatchNeedsSeed = func(string) bool { return false }
			d.ProjectRegistry = reg
		})
		root := t.TempDir()
		p, err := projecttest.CreateWithRoot(t.Context(), server.Watch.ProjectRegistry, root)
		testutil.FailErr(t, "create project", err)
		t.Cleanup(func() { _ = sourcefeed.StopProjectWatch(context.Background(), p.ID) })

		if !server.Watch.ensureWorkspaceWatch(t.Context(), p) {
			t.Fatal("initial watch binding failed")
		}
		testutil.FailErr(t, "wait initial watch work", server.Watch.Wait(t.Context()))
		server.Views.background.Wait(t.Context())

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
		reg := &blockingProjectRegistry{
			Registry:  projecttest.NewRegistry(t),
			entered:   make(chan struct{}),
			cancelled: make(chan struct{}),
			release:   make(chan struct{}),
		}
		server := newSourceHandlerFixture(t, func(d *Deps) {
			d.WatchNeedsSeed = func(string) bool { return false }
			d.ProjectRegistry = reg
		})
		root := t.TempDir()
		p, err := projecttest.CreateWithRoot(t.Context(), server.Watch.ProjectRegistry, root)
		testutil.FailErr(t, "create project", err)
		t.Cleanup(func() { _ = sourcefeed.StopProjectWatch(context.Background(), p.ID) })

		if !server.Watch.ensureWorkspaceWatch(t.Context(), p) {
			t.Fatal("initial watch binding failed")
		}
		testutil.FailErr(t, "wait initial watch work", server.Watch.Wait(t.Context()))
		server.Views.background.Wait(t.Context())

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

type blockingObserveInventory struct {
	countingInventory
	onObserve func(ctx context.Context)
	once      sync.Once
}

func (b *blockingObserveInventory) ObservePaths(ctx context.Context, _ string, _ []sourceledger.RootSpec, _ []sourceledger.PathRef) (int, error) {
	b.once.Do(func() {
		if b.onObserve != nil {
			b.onObserve(ctx)
		}
	})
	return 0, nil
}

func TestStopProjectWatchSealsCallbackInventoryAndRetainsDrainingGroupOnCancel(t *testing.T) {
	t.Run("held_change_callback_cannot_schedule_inventory_during_stop", func(t *testing.T) {
		entered, held := make(chan struct{}), make(chan struct{})
		release := sync.OnceFunc(func() { close(held) })
		var watchRef *Watch
		var projRef *project.Project
		inv := &blockingObserveInventory{
			onObserve: func(ctx context.Context) {
				close(entered)
				<-held
				watchRef.observeWorkspaceChanges(ctx, projRef, sourcefeed.ExternalBatch{Resync: true})
			},
		}
		server := newSourceHandlerFixture(t, func(d *Deps) {
			d.WatchNeedsSeed = func(string) bool { return false }
			d.SourceInventory = inv
		})
		watchRef = server.Watch
		root := t.TempDir()
		controlWatchStreams(t, root)
		p, err := projecttest.CreateWithRoot(t.Context(), server.Watch.ProjectRegistry, root)
		testutil.FailErr(t, "create project", err)
		projRef = p
		t.Cleanup(func() { _ = sourcefeed.StopProjectWatch(context.Background(), p.ID) })

		if !server.Watch.ensureWorkspaceWatch(t.Context(), p) {
			t.Fatal("initial watch binding failed")
		}
		settleWatchOpening(t, server.Watch, root)
		waitWatchIdle(t, server.Watch)

		// Hold a change callback inside ObservePaths.
		testutil.FailErr(t, "write watched file", os.WriteFile(filepath.Join(root, "trigger.txt"), []byte("hello"), 0o600))
		publishContentChange(t, root, "trigger.txt")
		repochangetest.AwaitDeliveryHeld(t, entered, release)

		stopErrCh := make(chan error, 1)
		go func() {
			stopErrCh <- server.Watch.StopProjectWatch(t.Context(), p.ID)
		}()

		// Wait until StopProjectWatch has removed the watch from repochange
		// (meaning it is now draining the held callback).
		testutil.WaitFor(t, "root watch closed while callback is draining", func() bool {
			return !repochange.Coverage(root).Watching
		})
		release()
		testutil.FailErr(t, "stop project watch", <-stopErrCh)

		testutil.FailErr(t, "wait watch work after stop", server.Watch.Wait(t.Context()))
		if server.Watch.Busy() {
			t.Fatal("watch work still busy after StopProjectWatch")
		}
		if repochange.Coverage(root).Watching {
			t.Fatal("held change callback reopened root watch during StopProjectWatch")
		}
		server.Watch.ScheduleSourceWatch(t.Context(), p.ID)
		waitWatchJobDrained(t, server.Watch, p.ID)
		if !repochange.Coverage(root).Watching {
			t.Fatal("new start after StopProjectWatch did not watch folder again")
		}
	})

	t.Run("canceled_stop_keeps_draining_group_for_next_stop", func(t *testing.T) {
		reg := &blockingProjectRegistry{
			Registry:  projecttest.NewRegistry(t),
			entered:   make(chan struct{}),
			cancelled: make(chan struct{}),
			release:   make(chan struct{}),
		}
		server := newSourceHandlerFixture(t, func(d *Deps) {
			d.WatchNeedsSeed = func(string) bool { return false }
			d.ProjectRegistry = reg
		})
		root := t.TempDir()
		p, err := projecttest.CreateWithRoot(t.Context(), server.Watch.ProjectRegistry, root)
		testutil.FailErr(t, "create project", err)
		t.Cleanup(func() { _ = sourcefeed.StopProjectWatch(context.Background(), p.ID) })

		if !server.Watch.ensureWorkspaceWatch(t.Context(), p) {
			t.Fatal("initial watch binding failed")
		}
		testutil.FailErr(t, "wait initial watch work", server.Watch.Wait(t.Context()))

		reg.armed.Store(true)

		server.Watch.observeWorkspaceChanges(t.Context(), p, sourcefeed.ExternalBatch{Resync: true})
		testutil.AwaitClosed(t, "inventory held before WarmNavigation", reg.entered)

		cancelCtx, cancel := context.WithCancel(t.Context())
		firstStopErrCh := make(chan error, 1)
		go func() {
			firstStopErrCh <- server.Watch.StopProjectWatch(cancelCtx, p.ID)
		}()
		testutil.AwaitClosed(t, "first stop canceled held inventory", reg.cancelled)
		cancel()
		if err := <-firstStopErrCh; !errors.Is(err, context.Canceled) {
			close(reg.release)
			t.Fatalf("canceled StopProjectWatch = %v, want context.Canceled", err)
		}

		// While the canceled stop's work is still draining, a new start must
		// not run beside it, and a second stop must wait until it ends.
		if server.Watch.ensureWorkspaceWatch(t.Context(), p) {
			close(reg.release)
			t.Fatal("new start bound watch while prior stop was still draining")
		}
		secondStopErrCh := make(chan error, 1)
		go func() {
			secondStopErrCh <- server.Watch.StopProjectWatch(t.Context(), p.ID)
		}()
		select {
		case err := <-secondStopErrCh:
			close(reg.release)
			t.Fatalf("second StopProjectWatch returned before draining work ended (err=%v)", err)
		default:
		}
		close(reg.release)
		testutil.FailErr(t, "second stop project watch", <-secondStopErrCh)
		if repochange.Coverage(root).Watching {
			t.Fatal("root watch remained open after second StopProjectWatch")
		}
		server.Watch.ScheduleSourceWatch(t.Context(), p.ID)
		waitWatchJobDrained(t, server.Watch, p.ID)
		if !repochange.Coverage(root).Watching {
			t.Fatal("new start after second StopProjectWatch did not watch folder again")
		}
	})
}
