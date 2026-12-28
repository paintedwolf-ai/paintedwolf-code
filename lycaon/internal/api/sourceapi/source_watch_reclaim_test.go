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

	t.Run("same_generation_park_and_reclaim_during_held_seed", func(t *testing.T) {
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
	})

	t.Run("park_while_queued_job_held_before_binding", func(t *testing.T) {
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
	})

	t.Run("ordinary_same_lifetime_schedule_coalesces_without_advancing_epoch", func(t *testing.T) {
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

		// Repeated same-lifetime schedule requests must coalesce without incrementing lifecycle epoch.
		server.Watch.ScheduleSourceWatch(t.Context(), p.ID)
		server.Watch.ScheduleSourceWatch(t.Context(), p.ID)

		server.Watch.watchBindingMu.Lock()
		epoch := server.Watch.watchLifecycleEpoch[p.ID]
		server.Watch.watchBindingMu.Unlock()
		if epoch != 0 {
			t.Fatalf("watchLifecycleEpoch = %d, want 0 for ordinary same-lifetime schedules", epoch)
		}

		releaseSeed()
		waitWatchJobDrained(t, server.Watch, p.ID)

		if got := seedCalls.Load(); got != 1 {
			t.Fatalf("seed calls = %d, want 1 when unchanged same-lifetime schedules coalesce", got)
		}
		if !repochange.Coverage(p.Roots[0].Path).Watching {
			t.Fatal("expected watch to remain bound after coalesced same-lifetime schedules")
		}
	})

	t.Run("degraded_watch_recovery_does_not_reactivate_parked_project", func(t *testing.T) {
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
	})

	t.Run("root_attach_and_failed_delete_recovery_rebind_watches", func(t *testing.T) {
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
	})

	t.Run("independent_project_progresses_while_other_seed_is_held", func(t *testing.T) {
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
	})

	t.Run("retired_project_cleans_up_lifecycle_maps", func(t *testing.T) {
		server := newSourceHandlerFixture(t, func(d *Deps) {
			d.WatchNeedsSeed = func(string) bool { return false }
		})
		p, err := projecttest.CreateWithRoot(t.Context(), server.Watch.ProjectRegistry, t.TempDir())
		testutil.FailErr(t, "create watched project", err)
		t.Cleanup(func() { _ = sourcefeed.StopProjectWatch(context.Background(), p.ID) })

		server.Watch.ScheduleSourceWatch(t.Context(), p.ID)
		waitWatchJobDrained(t, server.Watch, p.ID)
		testutil.FailErr(t, "stop watch before retirement", server.Watch.StopProjectWatch(t.Context(), p.ID))

		server.Watch.watchBindingMu.Lock()
		_, hasStopped := server.Watch.watchStopped[p.ID]
		_, hasEpoch := server.Watch.watchLifecycleEpoch[p.ID]
		server.Watch.watchBindingMu.Unlock()
		if !hasStopped || !hasEpoch {
			t.Fatalf("expected stopped project lifecycle entries before delete, got stopped=%t epoch=%t", hasStopped, hasEpoch)
		}

		resume, err := server.Watch.SuspendProjectWatch(t.Context(), p.ID)
		testutil.FailErr(t, "suspend before delete", err)
		testutil.FailErr(t, "delete project", server.Watch.ProjectRegistry.Delete(t.Context(), p.ID))
		resume()
		testutil.FailErr(t, "stop retired project watch", server.Watch.StopProjectWatch(t.Context(), p.ID))
		server.Watch.ScheduleSourceWatch(t.Context(), p.ID)

		server.Watch.watchBindingMu.Lock()
		_, hasStoppedAfter := server.Watch.watchStopped[p.ID]
		_, hasEpochAfter := server.Watch.watchLifecycleEpoch[p.ID]
		server.Watch.watchBindingMu.Unlock()
		if hasStoppedAfter || hasEpochAfter {
			t.Fatalf("expected retired project lifecycle maps cleaned up, got stopped=%t epoch=%t", hasStoppedAfter, hasEpochAfter)
		}
	})

	t.Run("transient_registry_error_during_stop_does_not_reset_epoch_or_allow_stale_bind", func(t *testing.T) {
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

		// Queue activation at epoch 0 and hold it before bindWorkspaceWatchForEpoch.
		server.Watch.ScheduleSourceWatch(t.Context(), p.ID)
		<-entered

		// Inject a transient (non-ErrNotFound) registry error during StopProjectWatch
		// and during a follow-up ScheduleSourceWatch lookup failure.
		gated.setFailErr(errors.New("transient registry unavailable"))
		testutil.FailErr(t, "stop watch during transient lookup error", server.Watch.StopProjectWatch(t.Context(), p.ID))
		server.Watch.ScheduleSourceWatch(t.Context(), p.ID)

		// Clear the transient error and release the stale epoch-0 job.
		gated.setFailErr(nil)
		releaseGet()
		waitWatchJobDrained(t, server.Watch, p.ID)

		server.Watch.watchBindingMu.Lock()
		stopped := server.Watch.watchStopped[p.ID]
		epoch := server.Watch.watchLifecycleEpoch[p.ID]
		server.Watch.watchBindingMu.Unlock()
		if !stopped || epoch == 0 {
			t.Fatalf("transient lookup error cleared lifecycle fence: stopped=%t epoch=%d", stopped, epoch)
		}
		if repochange.Coverage(p.Roots[0].Path).Watching {
			t.Fatal("stale epoch-0 activation bound watch after StopProjectWatch hit transient registry error")
		}
	})
}
