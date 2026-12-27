package sourceapi

import (
	"context"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/project/projecttest"
	"github.com/lycaon/lycaon/internal/sourcebranch"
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

type pausingRegistry struct {
	project.Registry
	mu        sync.Mutex
	pauseOn   int
	calls     int
	entered   chan struct{}
	release   chan struct{}
	enterOnce sync.Once
}

func (r *pausingRegistry) Get(ctx context.Context, id string) (*project.Project, error) {
	r.mu.Lock()
	r.calls++
	pause := r.pauseOn > 0 && r.calls == r.pauseOn
	r.mu.Unlock()
	if pause {
		r.enterOnce.Do(func() { close(r.entered) })
		<-r.release
	}
	return r.Registry.Get(ctx, id)
}

func TestStopProjectWatchPreventsQueuedScheduleFromRebinding(t *testing.T) {
	server := newSourceHandlerFixture(t)
	root := t.TempDir()
	p, err := projecttest.CreateWithRoot(t.Context(), server.Watch.ProjectRegistry, root)
	testutil.FailErr(t, "create project", err)

	reg := &pausingRegistry{
		Registry: server.Watch.ProjectRegistry,
		pauseOn:  2, // 1st Get is in ScheduleSourceWatch; 2nd Get is in the queued EnsureSourceWatch goroutine.
		entered:  make(chan struct{}),
		release:  make(chan struct{}),
	}
	server.Watch.ProjectRegistry = reg

	server.Watch.ScheduleSourceWatch(t.Context(), p.ID)
	select {
	case <-reg.entered:
	case <-t.Context().Done():
		t.Fatal("queued ScheduleSourceWatch did not enter")
	}

	stopDone := make(chan error, 1)
	go func() {
		stopDone <- server.Watch.StopProjectWatch(t.Context(), p.ID)
	}()

	close(reg.release)
	testutil.FailErr(t, "stop project watch", <-stopDone)
	server.Views.background.Wait(t.Context())
	if repochange.Coverage(root).Watching {
		t.Fatal("queued ScheduleSourceWatch bound watch after StopProjectWatch")
	}
}

func TestScheduleSourceWatchDuringCanceledStopStartsOnceStopEnds(t *testing.T) {
	entered, cancelled, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var seedCalls sync.Mutex
	callCount := 0
	secondBound := make(chan struct{})
	server := newSourceHandlerFixture(t, func(d *Deps) {
		d.WatchNeedsSeed = func(string) bool { return true }
		d.CatalogSnapshot = func(ctx context.Context, _ string, _ []sourcecatalog.Root) (sourcecatalog.Snapshot, error) {
			seedCalls.Lock()
			callCount++
			n := callCount
			seedCalls.Unlock()
			if n == 1 {
				close(entered)
				<-ctx.Done()
				close(cancelled)
				<-release
				return sourcecatalog.Snapshot{}, ctx.Err()
			}
			if n == 2 {
				close(secondBound)
			}
			return sourcecatalog.Snapshot{}, nil
		}
	})
	root := t.TempDir()
	p, err := projecttest.CreateWithRoot(t.Context(), server.Watch.ProjectRegistry, root)
	testutil.FailErr(t, "create project", err)

	server.Watch.ScheduleSourceWatch(t.Context(), p.ID)
	select {
	case <-entered:
	case <-t.Context().Done():
		t.Fatal("initial watch seed did not enter")
	}

	// Cancel SuspendProjectWatch while the first watch installation is still ending.
	cancelCtx, cancel := context.WithCancel(t.Context())
	cancel()
	resume, _ := server.Watch.SuspendProjectWatch(cancelCtx, p.ID)
	select {
	case <-cancelled:
	case <-t.Context().Done():
		t.Fatal("suspend did not cancel in-flight watch work")
	}

	// Caller aborts removal: resumes watch and schedules a start while the stop is still draining.
	resume()
	server.Watch.ScheduleSourceWatch(t.Context(), p.ID)

	// Let the canceled stop finish; the remembered start must run automatically.
	close(release)
	select {
	case <-secondBound:
	case <-t.Context().Done():
		t.Fatal("watch start requested during canceled stop was not carried out after stop ended")
	}
	if server.Watch.ensureWorkspaceWatch(t.Context(), p) {
		t.Fatal("remembered watch start did not bind project watch")
	}
}

func TestScheduleSourceWatchCoalescesNewStartAfterSupersededAttempt(t *testing.T) {
	server := newSourceHandlerFixture(t)
	root := t.TempDir()
	p, err := projecttest.CreateWithRoot(t.Context(), server.Watch.ProjectRegistry, root)
	testutil.FailErr(t, "create project", err)

	reg := &pausingRegistry{
		Registry: server.Watch.ProjectRegistry,
		pauseOn:  2, // Pause inside the first ScheduleSourceWatch goroutine's EnsureSourceWatch.
		entered:  make(chan struct{}),
		release:  make(chan struct{}),
	}
	server.Watch.ProjectRegistry = reg

	// Start #1 pauses before binding.
	server.Watch.ScheduleSourceWatch(t.Context(), p.ID)
	select {
	case <-reg.entered:
	case <-t.Context().Done():
		t.Fatal("first ScheduleSourceWatch did not enter")
	}

	// StopProjectWatch supersedes start #1; start #2 then coalesces onto the
	// still-active job with the newer stop sequence.
	testutil.FailErr(t, "stop project watch", server.Watch.StopProjectWatch(t.Context(), p.ID))
	server.Watch.ScheduleSourceWatch(t.Context(), p.ID)

	// Release #1: its superseded attempt returns exists=false, but the job must
	// loop for #2's newer stop sequence and bind the project watch.
	close(reg.release)
	server.Views.background.Wait(t.Context())
	if server.Watch.ensureWorkspaceWatch(t.Context(), p) {
		t.Fatal("coalesced ScheduleSourceWatch after StopProjectWatch was dropped without binding")
	}
}
