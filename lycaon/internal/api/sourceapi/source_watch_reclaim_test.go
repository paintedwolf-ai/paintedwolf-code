package sourceapi

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/project/projecttest"
	"github.com/lycaon/lycaon/internal/projectliveness"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/sourcefeed"
	"github.com/lycaon/lycaon/internal/testutil"
)

type watchReclaimLifecycleHandler struct {
	activate func(context.Context, string) error
	park     func(context.Context, string) error
}

func (h watchReclaimLifecycleHandler) OnProjectActivate(ctx context.Context, projectID string) error {
	return h.activate(ctx, projectID)
}

func (h watchReclaimLifecycleHandler) OnProjectPark(ctx context.Context, projectID string) error {
	return h.park(ctx, projectID)
}

func waitWatchJobDrained(t *testing.T, w *Watch, projectID string) {
	t.Helper()
	testutil.WaitFor(t, "source watch job drained", func() bool {
		w.sourceWatchMu.Lock()
		defer w.sourceWatchMu.Unlock()
		return w.sourceWatchJobs[projectID] == nil
	})
}

type gatedProjectGetRegistry struct {
	project.Registry
	targetID  string
	blockCall int32
	heldErr   error
	calls     atomic.Int32
	entered   chan struct{}
	release   chan struct{}
	failMu    sync.Mutex
	failErr   error
}

func (r *gatedProjectGetRegistry) setFailErr(err error) {
	r.failMu.Lock()
	r.failErr = err
	r.failMu.Unlock()
}

func (r *gatedProjectGetRegistry) Get(ctx context.Context, id string) (*project.Project, error) {
	if id == r.targetID {
		if r.blockCall > 0 && r.calls.Add(1) == r.blockCall {
			close(r.entered)
			<-r.release
			if r.heldErr != nil {
				return nil, r.heldErr
			}
		}
		r.failMu.Lock()
		err := r.failErr
		r.failMu.Unlock()
		if err != nil {
			return nil, err
		}
	}
	return r.Registry.Get(ctx, id)
}

func newWatchReclaimTracker(w *Watch) *projectliveness.Tracker {
	return projectliveness.New(projectliveness.Config{
		ParkGrace: time.Hour,
		Handler: watchReclaimLifecycleHandler{
			activate: func(ctx context.Context, projectID string) error {
				w.ScheduleSourceWatch(ctx, projectID)
				return nil
			},
			park: func(ctx context.Context, projectID string) error {
				return w.StopProjectWatch(ctx, projectID)
			},
		},
	})
}

func TestWatchReclaimAndLifecycleFencing(t *testing.T) {
	releaseWatchers := repochange.AcquireWatcherLifetime()
	t.Cleanup(func() {
		testutil.FailErr(t, "release watcher lifetime", releaseWatchers(context.Background()))
	})

	t.Run("same_generation_park_and_reclaim_during_held_seed", testWatchReclaimSameGenDuringHeldSeed)
	t.Run("park_while_queued_job_held_before_binding", testWatchReclaimParkWhileQueuedJobHeld)
	t.Run("ordinary_same_lifetime_schedule_coalesces_without_advancing_epoch", testWatchReclaimSameLifetimeCoalesces)
	t.Run("degraded_watch_recovery_does_not_reactivate_parked_project", testWatchReclaimDegradedRecoveryStaysParked)
	t.Run("root_attach_and_failed_delete_recovery_rebind_watches", testWatchReclaimRootAttachAndFailedDelete)
	t.Run("independent_project_progresses_while_other_seed_is_held", testWatchReclaimIndependentProjectProgresses)
	t.Run("held_start_during_park_does_not_bind_afterwards", testWatchReclaimHeldStartDoesNotBind)
	t.Run("transient_registry_error_during_stop_does_not_allow_stale_bind", testWatchReclaimTransientRegistryErrorDuringStop)
	t.Run("parked_project_removing_one_of_two_folders_stays_unwatched_until_reopened", testWatchReclaimParkedRemoveFolderStaysUnwatched)
	t.Run("unparked_project_removing_last_folder_then_attaching_folder_watches", testWatchReclaimUnparkedRemoveLastThenAttach)
}

func testWatchReclaimSameGenDuringHeldSeed(t *testing.T) {
	seedEntered := make(chan struct{})
	seedRelease := make(chan struct{})
	var releaseOnce sync.Once
	releaseSeed := func() { releaseOnce.Do(func() { close(seedRelease) }) }
	defer releaseSeed()

	var seedCalls atomic.Int32
	server := newSourceHandlerFixture(t, func(d *Deps) {
		d.WatchNeedsSeed = func(string) bool { return true }
		d.CatalogSnapshot = func(ctx context.Context, projectID string, roots []sourcecatalog.Root) (sourcecatalog.Snapshot, error) {
			if seedCalls.Add(1) == 1 {
				close(seedEntered)
				<-seedRelease
			}
			return sourcecatalog.Snapshot{}, nil
		}
	})
	p, err := projecttest.CreateWithRoot(t.Context(), server.Watch.ProjectRegistry, t.TempDir())
	testutil.FailErr(t, "create watched project", err)
	t.Cleanup(func() { _ = sourcefeed.StopProjectWatch(context.Background(), p.ID) })

	tr := newWatchReclaimTracker(server.Watch)
	defer tr.Close()

	rel1 := tr.ClaimWorkspace(p.ID)
	server.Watch.ScheduleSourceWatch(t.Context(), p.ID)
	<-seedEntered
	testutil.FailErr(t, "await initial navigation", server.Watch.AwaitAttachedRootStructure(t.Context(), p.ID, p.Roots[0].Path))
	if !repochange.Coverage(p.Roots[0].Path).Watching {
		t.Fatal("expected watch to be bound before seed barrier")
	}

	rel1()
	if !tr.ParkNow(t.Context(), p.ID) {
		t.Fatal("expected ParkNow to park project")
	}
	if repochange.Coverage(p.Roots[0].Path).Watching {
		t.Fatal("expected StopProjectWatch to remove watch routing on park")
	}

	// Reclaim with unchanged RootsGeneration while original seed is still held.
	rel2 := tr.ClaimWorkspace(p.ID)
	defer rel2()
	releaseSeed()
	waitWatchJobDrained(t, server.Watch, p.ID)

	if tr.IsParked(p.ID) {
		t.Fatal("expected tracker to be active after reclaim")
	}
	if !repochange.Coverage(p.Roots[0].Path).Watching {
		t.Fatal("expected watch routing to be restored after same-generation reclaim during held seed")
	}
	if got := seedCalls.Load(); got != 2 {
		t.Fatalf("seed calls = %d, want 2 (initial + rebound after park/reclaim)", got)
	}
}

func testWatchReclaimParkWhileQueuedJobHeld(t *testing.T) {
	server := newSourceHandlerFixture(t, func(d *Deps) {
		d.WatchNeedsSeed = func(string) bool { return false }
	})
	p, err := projecttest.CreateWithRoot(t.Context(), server.Watch.ProjectRegistry, t.TempDir())
	testutil.FailErr(t, "create watched project", err)
	t.Cleanup(func() { _ = sourcefeed.StopProjectWatch(context.Background(), p.ID) })

	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseGet := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseGet()

	server.Watch.ProjectRegistry = &gatedProjectGetRegistry{
		Registry:  server.Watch.ProjectRegistry,
		targetID:  p.ID,
		blockCall: 2,
		entered:   entered,
		release:   release,
	}

	tr := newWatchReclaimTracker(server.Watch)
	defer tr.Close()

	rel1 := tr.ClaimWorkspace(p.ID)
	server.Watch.ScheduleSourceWatch(t.Context(), p.ID)
	<-entered

	rel1()
	if !tr.ParkNow(t.Context(), p.ID) {
		t.Fatal("expected ParkNow to park project")
	}
	releaseGet()
	waitWatchJobDrained(t, server.Watch, p.ID)

	if !tr.IsParked(p.ID) {
		t.Fatal("expected tracker to remain parked")
	}
	if repochange.Coverage(p.Roots[0].Path).Watching {
		t.Fatal("expected stale queued job held before binding not to bind watch after park")
	}
}

func testWatchReclaimSameLifetimeCoalesces(t *testing.T) {
	seedEntered := make(chan struct{})
	seedRelease := make(chan struct{})
	var releaseOnce sync.Once
	releaseSeed := func() { releaseOnce.Do(func() { close(seedRelease) }) }
	defer releaseSeed()

	var seedCalls atomic.Int32
	server := newSourceHandlerFixture(t, func(d *Deps) {
		d.WatchNeedsSeed = func(string) bool { return true }
		d.CatalogSnapshot = func(ctx context.Context, projectID string, roots []sourcecatalog.Root) (sourcecatalog.Snapshot, error) {
			if seedCalls.Add(1) == 1 {
				close(seedEntered)
				<-seedRelease
			}
			return sourcecatalog.Snapshot{}, nil
		}
	})
	p, err := projecttest.CreateWithRoot(t.Context(), server.Watch.ProjectRegistry, t.TempDir())
	testutil.FailErr(t, "create watched project", err)
	t.Cleanup(func() { _ = sourcefeed.StopProjectWatch(context.Background(), p.ID) })

	server.Watch.ScheduleSourceWatch(t.Context(), p.ID)
	<-seedEntered

	// Repeated same-lifetime schedule requests must coalesce without re-seeding.
	server.Watch.ScheduleSourceWatch(t.Context(), p.ID)
	server.Watch.ScheduleSourceWatch(t.Context(), p.ID)

	releaseSeed()
	waitWatchJobDrained(t, server.Watch, p.ID)

	if got := seedCalls.Load(); got != 1 {
		t.Fatalf("seed calls = %d, want 1 when unchanged same-lifetime schedules coalesce", got)
	}
	if !repochange.Coverage(p.Roots[0].Path).Watching {
		t.Fatal("expected watch to remain bound after coalesced same-lifetime schedules")
	}
}

func testWatchReclaimDegradedRecoveryStaysParked(t *testing.T) {
	seedEntered := make(chan struct{})
	seedRelease := make(chan struct{})
	var releaseOnce sync.Once
	releaseSeed := func() { releaseOnce.Do(func() { close(seedRelease) }) }
	defer releaseSeed()

	var seedCalls atomic.Int32
	server := newSourceHandlerFixture(t, func(d *Deps) {
		d.WatchNeedsSeed = func(string) bool { return true }
		d.CatalogSnapshot = func(ctx context.Context, projectID string, roots []sourcecatalog.Root) (sourcecatalog.Snapshot, error) {
			if seedCalls.Add(1) == 1 {
				close(seedEntered)
				<-seedRelease
			}
			return sourcecatalog.Snapshot{}, nil
		}
	})
	p, err := projecttest.CreateWithRoot(t.Context(), server.Watch.ProjectRegistry, t.TempDir())
	testutil.FailErr(t, "create watched project", err)
	t.Cleanup(func() { _ = sourcefeed.StopProjectWatch(context.Background(), p.ID) })

	server.Watch.ScheduleSourceWatch(t.Context(), p.ID)
	<-seedEntered
	testutil.FailErr(t, "await initial navigation", server.Watch.AwaitAttachedRootStructure(t.Context(), p.ID, p.Roots[0].Path))
	testutil.FailErr(t, "stop project watch", server.Watch.StopProjectWatch(t.Context(), p.ID))

	if server.Watch.ScheduleDegradedWatchRecovery(t.Context(), p) {
		t.Fatal("expected degraded recovery to return false while project watch is stopped during held seed")
	}
	releaseSeed()
	waitWatchJobDrained(t, server.Watch, p.ID)
	if repochange.Coverage(p.Roots[0].Path).Watching {
		t.Fatal("expected watch to stay stopped after degraded recovery attempt during held seed")
	}

	if server.Watch.ScheduleDegradedWatchRecovery(t.Context(), p) {
		t.Fatal("expected degraded recovery to return false while project watch remains stopped")
	}
	if repochange.Coverage(p.Roots[0].Path).Watching {
		t.Fatal("expected watch to stay stopped after degraded recovery attempt post-drain")
	}

	// Explicit activation clears the stopped state and restores watching.
	server.Watch.ScheduleSourceWatch(t.Context(), p.ID)
	waitWatchJobDrained(t, server.Watch, p.ID)
	if !repochange.Coverage(p.Roots[0].Path).Watching {
		t.Fatal("expected explicit ScheduleSourceWatch to reactivate stopped project")
	}
}

func testWatchReclaimRootAttachAndFailedDelete(t *testing.T) {
	seedEntered := make(chan struct{})
	seedRelease := make(chan struct{})
	var releaseOnce sync.Once
	releaseSeed := func() { releaseOnce.Do(func() { close(seedRelease) }) }
	defer releaseSeed()

	var seedCalls atomic.Int32
	server := newSourceHandlerFixture(t, func(d *Deps) {
		d.WatchNeedsSeed = func(string) bool { return true }
		d.CatalogSnapshot = func(ctx context.Context, projectID string, roots []sourcecatalog.Root) (sourcecatalog.Snapshot, error) {
			if seedCalls.Add(1) == 1 {
				close(seedEntered)
				<-seedRelease
			}
			return sourcecatalog.Snapshot{}, nil
		}
	})
	p, err := projecttest.CreateWithRoot(t.Context(), server.Watch.ProjectRegistry, t.TempDir())
	testutil.FailErr(t, "create watched project", err)
	t.Cleanup(func() { _ = sourcefeed.StopProjectWatch(context.Background(), p.ID) })

	server.Watch.ScheduleSourceWatch(t.Context(), p.ID)
	<-seedEntered
	testutil.FailErr(t, "await initial navigation", server.Watch.AwaitAttachedRootStructure(t.Context(), p.ID, p.Roots[0].Path))

	// Simulate project deletion starting (SuspendProjectWatch) and then failing (resume + ScheduleSourceWatch)
	// while the original seed is still held.
	resume, err := server.Watch.SuspendProjectWatch(t.Context(), p.ID)
	testutil.FailErr(t, "suspend watch for delete attempt", err)
	if repochange.Coverage(p.Roots[0].Path).Watching {
		t.Fatal("expected watch stopped during suspension")
	}
	if server.Watch.ScheduleDegradedWatchRecovery(t.Context(), p) {
		t.Fatal("expected degraded recovery to stay suppressed while suspended")
	}
	resume()
	server.Watch.ScheduleSourceWatch(t.Context(), p.ID)
	releaseSeed()
	waitWatchJobDrained(t, server.Watch, p.ID)

	if !repochange.Coverage(p.Roots[0].Path).Watching {
		t.Fatal("expected watch to rebind after failed-delete resume and ScheduleSourceWatch")
	}

	// Attach a second root and re-schedule; both roots must be watched.
	extraRoot := t.TempDir()
	_, err = server.Watch.ProjectRegistry.AttachRoot(t.Context(), p.ID, project.AttachRootParams{Path: extraRoot})
	testutil.FailErr(t, "attach second root", err)
	server.Watch.ScheduleSourceWatch(t.Context(), p.ID)
	waitWatchJobDrained(t, server.Watch, p.ID)

	if !repochange.Coverage(p.Roots[0].Path).Watching || !repochange.Coverage(extraRoot).Watching {
		t.Fatalf("expected both roots watched after attach: primary=%t extra=%t",
			repochange.Coverage(p.Roots[0].Path).Watching,
			repochange.Coverage(extraRoot).Watching)
	}
}

func testWatchReclaimIndependentProjectProgresses(t *testing.T) {
	seedEntered := make(chan struct{})
	seedRelease := make(chan struct{})
	var releaseOnce sync.Once
	releaseSeed := func() { releaseOnce.Do(func() { close(seedRelease) }) }
	defer releaseSeed()

	var targetID atomic.Value
	server := newSourceHandlerFixture(t, func(d *Deps) {
		d.WatchNeedsSeed = func(string) bool { return true }
		d.CatalogSnapshot = func(ctx context.Context, projectID string, roots []sourcecatalog.Root) (sourcecatalog.Snapshot, error) {
			if v, ok := targetID.Load().(string); ok && projectID == v {
				close(seedEntered)
				<-seedRelease
			}
			return sourcecatalog.Snapshot{}, nil
		}
	})
	pA, err := projecttest.CreateWithRoot(t.Context(), server.Watch.ProjectRegistry, t.TempDir())
	testutil.FailErr(t, "create project A", err)
	pB, err := projecttest.CreateWithRoot(t.Context(), server.Watch.ProjectRegistry, t.TempDir())
	testutil.FailErr(t, "create project B", err)
	t.Cleanup(func() {
		_ = sourcefeed.StopProjectWatch(context.Background(), pA.ID)
		_ = sourcefeed.StopProjectWatch(context.Background(), pB.ID)
	})
	targetID.Store(pA.ID)

	tr := newWatchReclaimTracker(server.Watch)
	defer tr.Close()

	relA := tr.ClaimWorkspace(pA.ID)
	defer relA()
	server.Watch.ScheduleSourceWatch(t.Context(), pA.ID)
	<-seedEntered

	// Project B activates, parks, and reclaims completely while project A's seed is still blocked.
	relB1 := tr.ClaimWorkspace(pB.ID)
	server.Watch.ScheduleSourceWatch(t.Context(), pB.ID)
	waitWatchJobDrained(t, server.Watch, pB.ID)
	if !repochange.Coverage(pB.Roots[0].Path).Watching {
		t.Fatal("expected project B watch active while project A seed is held")
	}

	relB1()
	if !tr.ParkNow(t.Context(), pB.ID) {
		t.Fatal("expected project B to park while project A seed is held")
	}
	if repochange.Coverage(pB.Roots[0].Path).Watching {
		t.Fatal("expected project B watch stopped on park")
	}

	relB2 := tr.ClaimWorkspace(pB.ID)
	defer relB2()
	waitWatchJobDrained(t, server.Watch, pB.ID)
	if !repochange.Coverage(pB.Roots[0].Path).Watching {
		t.Fatal("expected project B watch restored on reclaim while project A seed is still held")
	}

	releaseSeed()
	waitWatchJobDrained(t, server.Watch, pA.ID)
}

func testWatchReclaimHeldStartDoesNotBind(t *testing.T) {
	server := newSourceHandlerFixture(t, func(d *Deps) {
		d.WatchNeedsSeed = func(string) bool { return false }
	})
	p, err := projecttest.CreateWithRoot(t.Context(), server.Watch.ProjectRegistry, t.TempDir())
	testutil.FailErr(t, "create watched project", err)
	t.Cleanup(func() { _ = sourcefeed.StopProjectWatch(context.Background(), p.ID) })

	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseGet := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseGet()

	gated := &gatedProjectGetRegistry{
		Registry:  server.Watch.ProjectRegistry,
		targetID:  p.ID,
		blockCall: 2,
		entered:   entered,
		release:   release,
	}
	server.Watch.ProjectRegistry = gated

	// Queue activation and hold it before bindWorkspaceWatchForEpoch.
	server.Watch.ScheduleSourceWatch(t.Context(), p.ID)
	<-entered

	// Park the project while the earlier start is held, then release the stale start.
	testutil.FailErr(t, "park project while start held", server.Watch.StopProjectWatch(t.Context(), p.ID))
	releaseGet()
	waitWatchJobDrained(t, server.Watch, p.ID)

	if repochange.Coverage(p.Roots[0].Path).Watching {
		t.Fatal("held start bound watch after project was parked")
	}
}

func testWatchReclaimTransientRegistryErrorDuringStop(t *testing.T) {
	server := newSourceHandlerFixture(t, func(d *Deps) {
		d.WatchNeedsSeed = func(string) bool { return false }
	})
	p, err := projecttest.CreateWithRoot(t.Context(), server.Watch.ProjectRegistry, t.TempDir())
	testutil.FailErr(t, "create watched project", err)
	t.Cleanup(func() { _ = sourcefeed.StopProjectWatch(context.Background(), p.ID) })

	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseGet := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseGet()

	gated := &gatedProjectGetRegistry{
		Registry:  server.Watch.ProjectRegistry,
		targetID:  p.ID,
		blockCall: 2,
		entered:   entered,
		release:   release,
	}
	server.Watch.ProjectRegistry = gated

	// Queue activation and hold it before bindWorkspaceWatchForEpoch.
	server.Watch.ScheduleSourceWatch(t.Context(), p.ID)
	<-entered

	// Inject a transient (non-ErrNotFound) registry error during StopProjectWatch
	// and during a follow-up ScheduleSourceWatch lookup failure.
	gated.setFailErr(errors.New("transient registry unavailable"))
	testutil.FailErr(t, "stop watch during transient lookup error", server.Watch.StopProjectWatch(t.Context(), p.ID))
	server.Watch.ScheduleSourceWatch(t.Context(), p.ID)

	// Clear the transient error and release the stale job.
	gated.setFailErr(nil)
	releaseGet()
	waitWatchJobDrained(t, server.Watch, p.ID)

	if repochange.Coverage(p.Roots[0].Path).Watching {
		t.Fatal("stale activation bound watch after StopProjectWatch hit transient registry error")
	}
}

func testWatchReclaimParkedRemoveFolderStaysUnwatched(t *testing.T) {
	server := newSourceHandlerFixture(t, func(d *Deps) {
		d.WatchNeedsSeed = func(string) bool { return false }
	})
	root1 := t.TempDir()
	root2 := t.TempDir()
	p, err := projecttest.CreateWithRoot(t.Context(), server.Watch.ProjectRegistry, root1)
	testutil.FailErr(t, "create watched project", err)
	t.Cleanup(func() { _ = sourcefeed.StopProjectWatch(context.Background(), p.ID) })
	attached, err := server.Watch.ProjectRegistry.AttachRoot(t.Context(), p.ID, project.AttachRootParams{Path: root2})
	testutil.FailErr(t, "attach second root", err)
	p = attached.After
	root1Path := p.Roots[0].Path
	root2Path := p.Roots[1].Path
	root2ID := p.Roots[1].ID

	server.Watch.ScheduleSourceWatch(t.Context(), p.ID)
	waitWatchJobDrained(t, server.Watch, p.ID)
	if !repochange.Coverage(root1Path).Watching || !repochange.Coverage(root2Path).Watching {
		t.Fatalf("expected both folders watched before park: root1=%t root2=%t",
			repochange.Coverage(root1Path).Watching, repochange.Coverage(root2Path).Watching)
	}

	// Park the project, then remove one of its two folders.
	testutil.FailErr(t, "park project", server.Watch.StopProjectWatch(t.Context(), p.ID))
	if repochange.Coverage(root1Path).Watching || repochange.Coverage(root2Path).Watching {
		t.Fatalf("expected neither folder watched while parked: root1=%t root2=%t",
			repochange.Coverage(root1Path).Watching, repochange.Coverage(root2Path).Watching)
	}
	updated, err := server.Watch.ProjectRegistry.DetachRoot(t.Context(), p.ID, root2ID)
	testutil.FailErr(t, "detach second root while parked", err)
	testutil.FailErr(t, "rebind after detach while parked", server.Watch.RebindProjectWatch(t.Context(), updated.After))
	if repochange.Coverage(root1Path).Watching || repochange.Coverage(root2Path).Watching {
		t.Fatalf("removing one folder from parked project started a watcher: root1=%t root2=%t",
			repochange.Coverage(root1Path).Watching, repochange.Coverage(root2Path).Watching)
	}

	// Opening the project again watches the remaining folder.
	server.Watch.ScheduleSourceWatch(t.Context(), p.ID)
	waitWatchJobDrained(t, server.Watch, p.ID)
	if !repochange.Coverage(root1Path).Watching || repochange.Coverage(root2Path).Watching {
		t.Fatalf("reopening project after detach: root1=%t (want true) root2=%t (want false)",
			repochange.Coverage(root1Path).Watching, repochange.Coverage(root2Path).Watching)
	}
}

func testWatchReclaimUnparkedRemoveLastThenAttach(t *testing.T) {
	server := newSourceHandlerFixture(t, func(d *Deps) {
		d.WatchNeedsSeed = func(string) bool { return false }
	})
	root1 := t.TempDir()
	root2 := t.TempDir()
	p, err := projecttest.CreateWithRoot(t.Context(), server.Watch.ProjectRegistry, root1)
	testutil.FailErr(t, "create watched project", err)
	t.Cleanup(func() { _ = sourcefeed.StopProjectWatch(context.Background(), p.ID) })

	root1Path := p.Roots[0].Path
	server.Watch.ScheduleSourceWatch(t.Context(), p.ID)
	waitWatchJobDrained(t, server.Watch, p.ID)
	if !repochange.Coverage(root1Path).Watching {
		t.Fatal("expected initial folder watched")
	}

	// Remove the last folder while unparked, then attach a new folder.
	emptyProj, err := server.Watch.ProjectRegistry.DetachRoot(t.Context(), p.ID, p.Roots[0].ID)
	testutil.FailErr(t, "detach last root", err)
	testutil.FailErr(t, "rebind empty project", server.Watch.RebindProjectWatch(t.Context(), emptyProj.After))
	if repochange.Coverage(root1Path).Watching {
		t.Fatal("expected watch stopped when last folder removed")
	}

	reattached, err := server.Watch.ProjectRegistry.AttachRoot(t.Context(), p.ID, project.AttachRootParams{Path: root2})
	testutil.FailErr(t, "attach replacement root", err)
	testutil.FailErr(t, "rebind after attaching folder", server.Watch.RebindProjectWatch(t.Context(), reattached.After))
	if !repochange.Coverage(reattached.After.Roots[0].Path).Watching {
		t.Fatal("expected newly attached folder to be watched on unparked project")
	}
}

func TestWatchUnifiedStateParkedAndPendingStart(t *testing.T) {
	releaseWatchers := repochange.AcquireWatcherLifetime()
	t.Cleanup(func() {
		testutil.FailErr(t, "release watcher lifetime", releaseWatchers(context.Background()))
	})

	t.Run("parked_project_stays_unwatched_on_passive_ensure_calls", testWatchUnifiedParkedStaysUnwatched)
	t.Run("schedule_during_suspension_binds_after_resume", testWatchUnifiedScheduleDuringSuspension)
	t.Run("aborted_removal_with_async_drain_restores_watch", testWatchUnifiedAbortedRemovalAsyncDrain)
	t.Run("in_flight_schedule_get_racing_with_park_stays_parked", testWatchUnifiedInFlightGetRacingPark)
	t.Run("folders_changed_after_read_retries_and_binds", testWatchUnifiedFoldersChangedRetries)
	t.Run("transient_read_failure_retries_only_when_newer_generation_requested", testWatchUnifiedTransientReadFailure)
	t.Run("suspend_and_resume_between_admit_and_confirm_retries_and_binds", testWatchUnifiedSuspendResumeBetweenAdmitAndConfirm)
	t.Run("stop_project_watch_parks_and_suspends_atomically", testWatchUnifiedStopParksAndSuspendsAtomically)
	t.Run("overlapping_suspensions_keep_removed_until_last_resume", testWatchUnifiedOverlappingSuspensionsKeepRemoved)
	t.Run("begin_project_watch_work_creates_no_group_for_removed_project", testWatchUnifiedBeginWorkRefusesRemoved)
	t.Run("parked_schedule_suspended_during_get_binds_after_resume", testWatchUnifiedParkedScheduleSuspendedDuringGet)
	t.Run("queued_job_suspended_before_bind_binds_after_resume", testWatchUnifiedQueuedJobSuspendedBeforeBind)
}

func testWatchUnifiedParkedStaysUnwatched(t *testing.T) {
	server := newSourceHandlerFixture(t, func(d *Deps) {
		d.WatchNeedsSeed = func(string) bool { return false }
	})
	p, err := projecttest.CreateWithRoot(t.Context(), server.Watch.ProjectRegistry, t.TempDir())
	testutil.FailErr(t, "create watched project", err)
	t.Cleanup(func() { _ = sourcefeed.StopProjectWatch(context.Background(), p.ID) })

	server.Watch.ScheduleSourceWatch(t.Context(), p.ID)
	waitWatchJobDrained(t, server.Watch, p.ID)
	if !repochange.Coverage(p.Roots[0].Path).Watching {
		t.Fatal("expected project watched before parking")
	}

	testutil.FailErr(t, "park project", server.Watch.StopProjectWatch(t.Context(), p.ID))
	if repochange.Coverage(p.Roots[0].Path).Watching {
		t.Fatal("expected project unwatched after parking")
	}

	server.Watch.EnsureSourceWatch(t.Context(), p.ID)
	if repochange.Coverage(p.Roots[0].Path).Watching {
		t.Fatal("EnsureSourceWatch unparked a parked project")
	}

	if server.Watch.ensureWorkspaceWatch(t.Context(), p) || repochange.Coverage(p.Roots[0].Path).Watching {
		t.Fatal("ensureWorkspaceWatch unparked a parked project")
	}

	if server.Watch.ScheduleSourceWatchIfActive(t.Context(), p.ID) || repochange.Coverage(p.Roots[0].Path).Watching {
		t.Fatal("ScheduleSourceWatchIfActive unparked a parked project")
	}
}

func testWatchUnifiedScheduleDuringSuspension(t *testing.T) {
	server := newSourceHandlerFixture(t, func(d *Deps) {
		d.WatchNeedsSeed = func(string) bool { return false }
	})
	p, err := projecttest.CreateWithRoot(t.Context(), server.Watch.ProjectRegistry, t.TempDir())
	testutil.FailErr(t, "create watched project", err)
	t.Cleanup(func() { _ = sourcefeed.StopProjectWatch(context.Background(), p.ID) })

	resume, err := server.Watch.SuspendProjectWatch(t.Context(), p.ID)
	testutil.FailErr(t, "suspend project watch", err)

	// Request watch while suspended; it must not bind yet, and must not be lost.
	server.Watch.ScheduleSourceWatch(t.Context(), p.ID)
	waitWatchJobDrained(t, server.Watch, p.ID)
	if repochange.Coverage(p.Roots[0].Path).Watching {
		t.Fatal("expected project unwatched while still suspended")
	}

	resume()
	waitWatchJobDrained(t, server.Watch, p.ID)
	if !repochange.Coverage(p.Roots[0].Path).Watching {
		t.Fatal("watch request during suspension was lost after resume")
	}
}

func testWatchUnifiedAbortedRemovalAsyncDrain(t *testing.T) {
	server := newSourceHandlerFixture(t, func(d *Deps) {
		d.WatchNeedsSeed = func(string) bool { return false }
	})
	p, err := projecttest.CreateWithRoot(t.Context(), server.Watch.ProjectRegistry, t.TempDir())
	testutil.FailErr(t, "create watched project", err)
	t.Cleanup(func() { _ = sourcefeed.StopProjectWatch(context.Background(), p.ID) })

	server.Watch.ScheduleSourceWatch(t.Context(), p.ID)
	waitWatchJobDrained(t, server.Watch, p.ID)

	// Hold project watch work so SuspendProjectWatch returns with async drain pending.
	_, finishWork, err := server.Watch.beginProjectWatchWork(t.Context(), p.ID)
	testutil.FailErr(t, "begin project watch work", err)

	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	resume, suspendErr := server.Watch.SuspendProjectWatch(canceledCtx, p.ID)
	if suspendErr == nil {
		finishWork()
		t.Fatal("expected SuspendProjectWatch with canceled context to return drain error")
	}

	// Aborted removal calls resume and re-schedules while draining is still finishing.
	resume()
	server.Watch.ScheduleSourceWatchIfActive(t.Context(), p.ID)
	waitWatchJobDrained(t, server.Watch, p.ID)

	// Complete the draining work; the watch must bind once draining clears.
	finishWork()
	testutil.WaitFor(t, "watch bound after async drain", func() bool {
		return repochange.Coverage(p.Roots[0].Path).Watching
	})
	waitWatchJobDrained(t, server.Watch, p.ID)
}

func testWatchUnifiedInFlightGetRacingPark(t *testing.T) {
	server := newSourceHandlerFixture(t, func(d *Deps) {
		d.WatchNeedsSeed = func(string) bool { return false }
	})
	p, err := projecttest.CreateWithRoot(t.Context(), server.Watch.ProjectRegistry, t.TempDir())
	testutil.FailErr(t, "create watched project", err)
	t.Cleanup(func() { _ = sourcefeed.StopProjectWatch(context.Background(), p.ID) })

	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseGet := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseGet()

	gated := &gatedProjectGetRegistry{
		Registry:  server.Watch.ProjectRegistry,
		targetID:  p.ID,
		blockCall: 1,
		entered:   entered,
		release:   release,
	}
	server.Watch.ProjectRegistry = gated

	done := make(chan struct{})
	go func() {
		defer close(done)
		server.Watch.ScheduleSourceWatch(t.Context(), p.ID)
	}()
	<-entered

	// Park while the earlier ScheduleSourceWatch is still inside ProjectRegistry.Get.
	testutil.FailErr(t, "park project during in-flight ScheduleSourceWatch", server.Watch.StopProjectWatch(t.Context(), p.ID))
	releaseGet()
	<-done
	waitWatchJobDrained(t, server.Watch, p.ID)

	if repochange.Coverage(p.Roots[0].Path).Watching {
		t.Fatal("stale ScheduleSourceWatch unparked project parked while lookup was in flight")
	}
}

func testWatchUnifiedFoldersChangedRetries(t *testing.T) {
	server := newSourceHandlerFixture(t, func(d *Deps) {
		d.WatchNeedsSeed = func(string) bool { return false }
	})
	p, err := projecttest.CreateWithRoot(t.Context(), server.Watch.ProjectRegistry, t.TempDir())
	testutil.FailErr(t, "create watched project", err)
	t.Cleanup(func() { _ = sourcefeed.StopProjectWatch(context.Background(), p.ID) })

	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseGet := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseGet()

	// Call 1: scheduleSourceWatch Get; Call 2: ensureSourceWatchForEpoch Get (reads gen 1);
	// Call 3: bindWorkspaceWatchForEpoch Get (blocked while a second root is attached).
	baseReg := server.Watch.ProjectRegistry
	gated := &gatedProjectGetRegistry{
		Registry:  baseReg,
		targetID:  p.ID,
		blockCall: 3,
		entered:   entered,
		release:   release,
	}
	server.Watch.ProjectRegistry = gated

	server.Watch.ScheduleSourceWatch(t.Context(), p.ID)
	<-entered

	root2 := t.TempDir()
	_, err = baseReg.AttachRoot(t.Context(), p.ID, project.AttachRootParams{Path: root2, Label: "Second"})
	testutil.FailErr(t, "attach second root during bind", err)

	releaseGet()
	waitWatchJobDrained(t, server.Watch, p.ID)

	if !repochange.Coverage(p.Roots[0].Path).Watching || !repochange.Coverage(root2).Watching {
		t.Fatalf("expected both roots watched after generation change during bind (root1=%v root2=%v)",
			repochange.Coverage(p.Roots[0].Path).Watching, repochange.Coverage(root2).Watching)
	}
}

func testWatchUnifiedTransientReadFailure(t *testing.T) {
	t.Run("same_generation", func(t *testing.T) {
		testTransientWatchRead(t, false)
	})
	t.Run("newer_generation", func(t *testing.T) {
		testTransientWatchRead(t, true)
	})
}

func testWatchUnifiedSuspendResumeBetweenAdmitAndConfirm(t *testing.T) {
	server := newSourceHandlerFixture(t, func(d *Deps) {
		d.WatchNeedsSeed = func(string) bool { return false }
	})
	p, err := projecttest.CreateWithRoot(t.Context(), server.Watch.ProjectRegistry, t.TempDir())
	testutil.FailErr(t, "create watched project", err)
	t.Cleanup(func() { _ = sourcefeed.StopProjectWatch(context.Background(), p.ID) })

	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseGet := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseGet()

	gated := &gatedProjectGetRegistry{
		Registry:  server.Watch.ProjectRegistry,
		targetID:  p.ID,
		blockCall: 1,
		entered:   entered,
		release:   release,
	}
	server.Watch.ProjectRegistry = gated

	done := make(chan struct{})
	go func() {
		defer close(done)
		server.Watch.ScheduleSourceWatch(t.Context(), p.ID)
	}()
	<-entered

	// A suspension begins and ends while ScheduleSourceWatch is between admitWatchStart and confirmWatchStart.
	resume, err := server.Watch.SuspendProjectWatch(t.Context(), p.ID)
	testutil.FailErr(t, "suspend project watch", err)
	resume()

	releaseGet()
	<-done
	waitWatchJobDrained(t, server.Watch, p.ID)

	if !repochange.Coverage(p.Roots[0].Path).Watching {
		t.Fatal("expected ScheduleSourceWatch to retry and bind after suspend+resume between admit and confirm")
	}
}

func testWatchUnifiedStopParksAndSuspendsAtomically(t *testing.T) {
	server := newSourceHandlerFixture(t, func(d *Deps) {
		d.WatchNeedsSeed = func(string) bool { return false }
	})
	p, err := projecttest.CreateWithRoot(t.Context(), server.Watch.ProjectRegistry, t.TempDir())
	testutil.FailErr(t, "create watched project", err)
	t.Cleanup(func() { _ = sourcefeed.StopProjectWatch(context.Background(), p.ID) })

	// Hold active project watch work so StopProjectWatch blocks during drain after locking.
	workCtx, finishWork, err := server.Watch.beginProjectWatchWork(t.Context(), p.ID)
	testutil.FailErr(t, "begin project watch work", err)

	stopDone := make(chan error, 1)
	go func() {
		stopDone <- server.Watch.StopProjectWatch(t.Context(), p.ID)
	}()

	// Wait until StopProjectWatch has canceled the work group (which happens inside the atomic lock).
	<-workCtx.Done()

	// While StopProjectWatch is still draining, both parked AND suspended must already be set.
	server.Watch.watchBindingMu.Lock()
	st := server.Watch.watchStates[p.ID]
	parked := st != nil && st.parked
	suspended := st != nil && st.suspended > 0
	server.Watch.watchBindingMu.Unlock()
	if !parked || !suspended {
		finishWork()
		<-stopDone
		t.Fatalf("expected StopProjectWatch to set parked and suspended atomically (parked=%v suspended=%v)", parked, suspended)
	}

	// A waking ScheduleSourceWatch while draining must unpark and record pendingStart so it binds once drain finishes.
	server.Watch.ScheduleSourceWatch(t.Context(), p.ID)
	finishWork()
	testutil.FailErr(t, "StopProjectWatch", <-stopDone)
	waitWatchJobDrained(t, server.Watch, p.ID)

	if !repochange.Coverage(p.Roots[0].Path).Watching {
		t.Fatal("expected waking start during StopProjectWatch drain to bind once drain completed")
	}
}

func testWatchUnifiedOverlappingSuspensionsKeepRemoved(t *testing.T) {
	server := newSourceHandlerFixture(t, func(d *Deps) {
		d.WatchNeedsSeed = func(string) bool { return false }
	})
	p, err := projecttest.CreateWithRoot(t.Context(), server.Watch.ProjectRegistry, t.TempDir())
	testutil.FailErr(t, "create watched project", err)

	resume1, err := server.Watch.SuspendProjectWatch(t.Context(), p.ID)
	testutil.FailErr(t, "first suspend", err)
	resume2, err := server.Watch.SuspendProjectWatch(t.Context(), p.ID)
	testutil.FailErr(t, "second suspend", err)

	// Mark the project removed while both suspensions are active, then clear ProjectRegistry
	// so the second resume cannot re-observe ErrNotFound on its own.
	server.Watch.retireProjectWatchLifecycle(p.ID)
	server.Watch.ProjectRegistry = nil

	resume1()
	resume2()

	server.Watch.watchBindingMu.Lock()
	remaining := server.Watch.watchStates[p.ID]
	server.Watch.watchBindingMu.Unlock()
	if remaining != nil {
		t.Fatalf("expected watchStates entry to be removed when last overlapping suspension ended, got %+v", remaining)
	}
}

func testWatchUnifiedBeginWorkRefusesRemoved(t *testing.T) {
	server := newSourceHandlerFixture(t, func(d *Deps) {
		d.WatchNeedsSeed = func(string) bool { return false }
	})
	p, err := projecttest.CreateWithRoot(t.Context(), server.Watch.ProjectRegistry, t.TempDir())
	testutil.FailErr(t, "create watched project", err)

	testutil.FailErr(t, "delete project", server.Watch.ProjectRegistry.Delete(t.Context(), p.ID))
	server.Watch.retireProjectWatchLifecycle(p.ID)

	if _, finish, err := server.Watch.beginProjectWatchWork(t.Context(), p.ID); err == nil {
		finish()
		t.Fatal("expected beginProjectWatchWork to refuse a removed project")
	}
	server.Watch.watchBindingMu.Lock()
	group := server.Watch.projectWatchWork[p.ID]
	server.Watch.watchBindingMu.Unlock()
	if group != nil {
		t.Fatal("expected no projectWatchWork group to be created for a removed project")
	}
}

func testWatchUnifiedParkedScheduleSuspendedDuringGet(t *testing.T) {
	server := newSourceHandlerFixture(t, func(d *Deps) {
		d.WatchNeedsSeed = func(string) bool { return false }
	})
	p, err := projecttest.CreateWithRoot(t.Context(), server.Watch.ProjectRegistry, t.TempDir())
	testutil.FailErr(t, "create watched project", err)
	t.Cleanup(func() { _ = sourcefeed.StopProjectWatch(context.Background(), p.ID) })

	testutil.FailErr(t, "park project", server.Watch.StopProjectWatch(t.Context(), p.ID))

	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseGet := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseGet()

	server.Watch.ProjectRegistry = &gatedProjectGetRegistry{
		Registry:  server.Watch.ProjectRegistry,
		targetID:  p.ID,
		blockCall: 1,
		entered:   entered,
		release:   release,
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		server.Watch.ScheduleSourceWatch(t.Context(), p.ID)
	}()
	testutil.AwaitClosed(t, "schedule lookup entered", entered)

	// Suspend while Get is in flight and keep the suspension active when Get returns.
	resume, err := server.Watch.SuspendProjectWatch(t.Context(), p.ID)
	testutil.FailErr(t, "suspend parked project watch", err)

	releaseGet()
	testutil.AwaitClosed(t, "schedule returned", done)
	if repochange.Coverage(p.Roots[0].Path).Watching {
		t.Fatal("expected project unwatched while suspension is still active")
	}

	resume()
	waitWatchJobDrained(t, server.Watch, p.ID)
	if !repochange.Coverage(p.Roots[0].Path).Watching {
		t.Fatal("expected parked start deferred by active suspension to bind after resume")
	}
}

func testWatchUnifiedQueuedJobSuspendedBeforeBind(t *testing.T) {
	server := newSourceHandlerFixture(t, func(d *Deps) {
		d.WatchNeedsSeed = func(string) bool { return false }
	})
	p, err := projecttest.CreateWithRoot(t.Context(), server.Watch.ProjectRegistry, t.TempDir())
	testutil.FailErr(t, "create watched project", err)
	t.Cleanup(func() { _ = sourcefeed.StopProjectWatch(context.Background(), p.ID) })

	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseGet := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseGet()

	// Call 1: scheduleSourceWatch Get; Call 2: ensureSourceWatchForEpoch Get before bindWorkspaceWatchForEpoch.
	server.Watch.ProjectRegistry = &gatedProjectGetRegistry{
		Registry:  server.Watch.ProjectRegistry,
		targetID:  p.ID,
		blockCall: 2,
		entered:   entered,
		release:   release,
	}

	server.Watch.ScheduleSourceWatch(t.Context(), p.ID)
	testutil.AwaitClosed(t, "queued worker lookup entered", entered)

	// Suspend while the queued job is in Get and keep suspension active when Get returns.
	resume, err := server.Watch.SuspendProjectWatch(t.Context(), p.ID)
	testutil.FailErr(t, "suspend queued watch", err)

	releaseGet()
	waitWatchJobDrained(t, server.Watch, p.ID)
	if repochange.Coverage(p.Roots[0].Path).Watching {
		t.Fatal("expected project unwatched while suspension is still active")
	}

	resume()
	waitWatchJobDrained(t, server.Watch, p.ID)
	if !repochange.Coverage(p.Roots[0].Path).Watching {
		t.Fatal("expected queued job meeting active suspension in bindWorkspaceWatchForEpoch to bind after resume")
	}
}

func testTransientWatchRead(t *testing.T, requestNewer bool) {
	t.Helper()
	server := newSourceHandlerFixture(t, func(d *Deps) {
		d.WatchNeedsSeed = func(string) bool { return false }
	})
	watch := server.Watch
	reg := watch.ProjectRegistry
	p, err := projecttest.CreateWithRoot(t.Context(), reg, t.TempDir())
	testutil.FailErr(t, "create watched project", err)
	t.Cleanup(func() { _ = sourcefeed.StopProjectWatch(context.Background(), p.ID) })

	// The schedule lookup succeeds. Only the first worker read fails.
	gated := &gatedProjectGetRegistry{
		Registry:  reg,
		targetID:  p.ID,
		blockCall: 2,
		heldErr:   errors.New("transient registry error"),
		entered:   make(chan struct{}),
		release:   make(chan struct{}),
	}
	release := sync.OnceFunc(func() { close(gated.release) })
	defer release()
	watch.ProjectRegistry = gated
	watch.ScheduleSourceWatch(t.Context(), p.ID)
	testutil.AwaitClosed(t, "worker read held", gated.entered)

	// Both cases have two roots and two requests when the read fails.
	// Only the request after attachment has seen the new generation.
	if !requestNewer {
		watch.ScheduleSourceWatch(t.Context(), p.ID)
	}
	root2 := t.TempDir()
	_, err = reg.AttachRoot(t.Context(), p.ID, project.AttachRootParams{Path: root2, Label: "Second"})
	testutil.FailErr(t, "attach second root", err)
	if requestNewer {
		watch.ScheduleSourceWatch(t.Context(), p.ID)
	}
	release()
	waitWatchJobDrained(t, watch, p.ID)

	for _, root := range []string{p.Roots[0].Path, root2} {
		if got := repochange.Coverage(root).Watching; got != requestNewer {
			t.Fatalf("watching %q after failed read = %v, want %v", root, got, requestNewer)
		}
	}
}
