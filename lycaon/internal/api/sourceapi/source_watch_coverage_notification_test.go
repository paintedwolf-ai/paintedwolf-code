package sourceapi

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/project/projecttest"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/sourcefeed"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type recordingSourceSink struct {
	mu      sync.Mutex
	events  []wire.SourceChangesEvent
	onEvent func(ctx context.Context, event wire.SourceChangesEvent) error
}

func (r *recordingSourceSink) SourceChanged(ctx context.Context, event wire.SourceChangesEvent) error {
	r.mu.Lock()
	hook := r.onEvent
	r.mu.Unlock()
	if hook != nil {
		if err := hook(ctx, event); err != nil {
			return err
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, event)
	return nil
}

func (r *recordingSourceSink) SourceChangedTx(_ context.Context, _ *sql.Tx, event wire.SourceChangesEvent) error {
	return r.SourceChanged(context.Background(), event)
}

func (*recordingSourceSink) Deliver() {}

func (r *recordingSourceSink) setHook(fn func(ctx context.Context, event wire.SourceChangesEvent) error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.onEvent = fn
}

func (r *recordingSourceSink) snapshot() []wire.SourceChangesEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]wire.SourceChangesEvent, len(r.events))
	copy(out, r.events)
	return out
}

// projectWatchCall is one bind or unbind a Watch asked for: Ensure carries the
// root paths, Stop carries none.
type projectWatchCall struct {
	op    string
	roots []string
}

// recordingProjectWatches stands in for the physical watcher, whose own
// flushes publish to the same sink, so coverage tests see only coverage events.
type recordingProjectWatches struct {
	mu    sync.Mutex
	bound map[string][]string
	calls []projectWatchCall
}

func (r *recordingProjectWatches) Ensure(ctx context.Context, _ *sourcefeed.WatchLifetime, projectID, _ string, roots []sourcefeed.RootSpec, _ sourcefeed.ExternalObserver) bool {
	paths := make([]string, 0, len(roots))
	for _, root := range roots {
		paths = append(paths, filepath.Clean(root.Path))
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, projectWatchCall{op: "ensure", roots: paths})
	if ctx.Err() != nil || len(paths) == 0 {
		return false
	}
	if r.bound == nil {
		r.bound = map[string][]string{}
	}
	if previous, ok := r.bound[projectID]; ok && slices.Equal(previous, paths) {
		return false
	}
	r.bound[projectID] = paths
	return true
}

func (r *recordingProjectWatches) Stop(_ context.Context, projectID string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, projectWatchCall{op: "stop"})
	delete(r.bound, projectID)
	return nil
}

func (r *recordingProjectWatches) requireCalls(t *testing.T, want ...projectWatchCall) {
	t.Helper()
	r.mu.Lock()
	got := slices.Clone(r.calls)
	r.mu.Unlock()
	if !slices.EqualFunc(got, want, func(a, b projectWatchCall) bool {
		return a.op == b.op && slices.Equal(a.roots, b.roots)
	}) {
		t.Fatalf("project watch calls = %+v, want %+v", got, want)
	}
}

func ensureCall(roots ...string) projectWatchCall {
	paths := make([]string, 0, len(roots))
	for _, root := range roots {
		paths = append(paths, filepath.Clean(root))
	}
	return projectWatchCall{op: "ensure", roots: paths}
}

var stopCall = projectWatchCall{op: "stop"}

// awaitSourceEvents waits until the sink holds exactly want events for
// projectID; other projects' watchers share the process-wide sink and are
// ignored. An extra event fails at once, and a missing one fails at the
// shared wait deadline, each reporting the events seen.
func awaitSourceEvents(t *testing.T, step string, sink *recordingSourceSink, projectID string, want int) []wire.SourceChangesEvent {
	t.Helper()
	ctx := t.Context()
	if deadline, ok := testutil.WaitDeadline(t); ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, deadline)
		defer cancel()
	}
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		var events []wire.SourceChangesEvent
		for _, event := range sink.snapshot() {
			if event.ProjectID == projectID {
				events = append(events, event)
			}
		}
		if len(events) > want {
			t.Fatalf("%s: got %d events for project %s, want %d: %+v", step, len(events), projectID, want, events)
		}
		if len(events) == want {
			return events
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			t.Fatalf("%s: got %d events for project %s before the test deadline, want %d: %+v", step, len(events), projectID, want, events)
		}
	}
}

// linkedRoot returns a directory reached through a symlink, so the root path the
// registry resolves differs from the path the test created on every platform.
func linkedRoot(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	testutil.FailErr(t, "create root", os.Mkdir(target, 0o750))
	link := filepath.Join(dir, "link")
	testutil.FailErr(t, "link root", os.Symlink(target, link))
	return link
}

func publishWatchCoverageForTest(ctx context.Context, w *Watch, p *project.Project) {
	if p == nil || len(p.Roots) == 0 || ctx.Err() != nil {
		return
	}
	w.watchBindingMu.Lock()
	if w.suspendedWatches[p.ID] > 0 {
		w.watchBindingMu.Unlock()
		return
	}
	current, err := w.ProjectRegistry.Get(ctx, p.ID)
	if err != nil || current == nil || current.RootsGeneration != p.RootsGeneration {
		w.watchBindingMu.Unlock()
		return
	}
	state, boundGen := w.bindWatchCoverageState(p.ID, p.Roots)
	w.watchBindingMu.Unlock()
	w.publishWatchCoverageChangesForState(ctx, p, state, boundGen)
}

func TestWatchCoverageNotificationCoversRootFailureSeedingLimitRecoveryDedupeAndScope(t *testing.T) {
	sink := &recordingSourceSink{}
	t.Cleanup(sourcefeed.Bind(sink))

	coverage := &rootCoverages{}

	server := newSourceHandlerFixture(t, func(d *Deps) {
		d.WatchNeedsSeed = func(string) bool { return false }
		d.CatalogSnapshot = func(context.Context, string, []sourcecatalog.Root) (sourcecatalog.Snapshot, error) {
			return sourcecatalog.Snapshot{}, nil
		}
	})
	server.Watch.CoverageForRoot = coverage.get

	projA, err := projecttest.CreateWithRoot(t.Context(), server.Watch.ProjectRegistry, linkedRoot(t))
	testutil.FailErr(t, "create project A", err)
	projB, err := projecttest.CreateWithRoot(t.Context(), server.Watch.ProjectRegistry, linkedRoot(t))
	testutil.FailErr(t, "create project B", err)
	rootA, rootB := projA.Roots[0].Path, projB.Roots[0].Path

	// 1. Root enrollment failure (ENOSPC on root: Watching=true, Truncated=1, WatchLimit=true)
	//    must emit one project-scoped resync event for projA only.
	coverage.set(rootA, repochange.WatchCoverage{Root: rootA, Watching: true, Truncated: 1, WatchLimit: true})
	coverage.set(rootB, repochange.WatchCoverage{Root: rootB, Watching: true, Complete: true})
	publishWatchCoverageForTest(t.Context(), server.Watch, projA)
	// Healthy initial state on projB must NOT emit a redundant resync.
	publishWatchCoverageForTest(t.Context(), server.Watch, projB)
	events := sink.snapshot()
	if len(events) != 1 {
		t.Fatalf("got %d events, want 1", len(events))
	}
	if events[0].ProjectID != projA.ID || events[0].WorkspaceID != projA.WorkspaceID() || !events[0].Resync {
		t.Fatalf("unexpected event scope/resync: %+v", events[0])
	}

	// 2. Duplicate unchanged degraded coverage must NOT spam notifications.
	publishWatchCoverageForTest(t.Context(), server.Watch, projA)
	if got := len(sink.snapshot()); got != 1 {
		t.Fatalf("duplicate coverage emitted event: got %d, want 1", got)
	}

	// 3. Background seeding hits ENOSPC on additional subdirectories (Truncated 1 -> 56):
	//    meaningful transition must emit a scoped resync event.
	coverage.set(rootA, repochange.WatchCoverage{Root: rootA, Watching: true, Truncated: 56, WatchLimit: true})
	publishWatchCoverageForTest(t.Context(), server.Watch, projA)
	if got := len(sink.snapshot()); got != 2 {
		t.Fatalf("got %d events after seeding ENOSPC, want 2", got)
	}

	// 4. Recovery back to live (Truncated=0, WatchLimit=false):
	//    meaningful transition must emit a scoped resync event so UI clears the banner.
	coverage.set(rootA, repochange.WatchCoverage{Root: rootA, Watching: true, Complete: true, Truncated: 0, WatchLimit: false})
	publishWatchCoverageForTest(t.Context(), server.Watch, projA)
	events = sink.snapshot()
	if len(events) != 3 {
		t.Fatalf("got %d events after recovery, want 3", len(events))
	}
	for _, ev := range events {
		if ev.ProjectID != projA.ID {
			t.Fatalf("cross-project scope leak: got event for %q, want only %q", ev.ProjectID, projA.ID)
		}
	}

	// 5. Subsequent unchanged live coverage must remain silent (no spam).
	publishWatchCoverageForTest(t.Context(), server.Watch, projA)
	if got := len(sink.snapshot()); got != 3 {
		t.Fatalf("unchanged live coverage emitted event: got %d, want 3", got)
	}
}

func TestWatchCoverageNotificationRetriesAfterDeliveryErrorOrCancel(t *testing.T) {
	sink := &recordingSourceSink{}
	t.Cleanup(sourcefeed.Bind(sink))

	root := t.TempDir()
	degraded := repochange.WatchCoverage{Root: root, Watching: true, Truncated: 1, WatchLimit: true}
	server := newSourceHandlerFixture(t, func(d *Deps) {
		d.WatchNeedsSeed = func(string) bool { return false }
		d.CatalogSnapshot = func(context.Context, string, []sourcecatalog.Root) (sourcecatalog.Snapshot, error) {
			return sourcecatalog.Snapshot{}, nil
		}
	})
	server.Watch.CoverageForRoot = func(string) repochange.WatchCoverage { return degraded }

	proj, err := projecttest.CreateWithRoot(t.Context(), server.Watch.ProjectRegistry, root)
	testutil.FailErr(t, "create project", err)

	// 1. Transient sink error must NOT commit coverage.
	sink.setHook(func(context.Context, wire.SourceChangesEvent) error {
		return errors.New("transient sink outage")
	})
	publishWatchCoverageForTest(t.Context(), server.Watch, proj)
	if got := len(sink.snapshot()); got != 0 {
		t.Fatalf("failed publish recorded %d events, want 0", got)
	}

	// 2. Canceled context must NOT commit coverage.
	sink.setHook(nil)
	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	publishWatchCoverageForTest(canceledCtx, server.Watch, proj)
	if got := len(sink.snapshot()); got != 0 {
		t.Fatalf("canceled publish recorded %d events, want 0", got)
	}

	// 3. Next identical degraded observation must retry and succeed once.
	publishWatchCoverageForTest(t.Context(), server.Watch, proj)
	if got := len(sink.snapshot()); got != 1 {
		t.Fatalf("got %d events after retry, want 1", got)
	}

	// 4. Subsequent identical degraded observation is now suppressed.
	publishWatchCoverageForTest(t.Context(), server.Watch, proj)
	if got := len(sink.snapshot()); got != 1 {
		t.Fatalf("got %d events after dedupe, want 1", got)
	}
}

func TestWatchCoverageNotificationPrunesOnDetachStopAndEmitsOnReopen(t *testing.T) {
	sink := &recordingSourceSink{}
	t.Cleanup(sourcefeed.Bind(sink))

	server := newSourceHandlerFixture(t, func(d *Deps) {
		d.WatchNeedsSeed = func(string) bool { return false }
		d.CatalogSnapshot = func(context.Context, string, []sourcecatalog.Root) (sourcecatalog.Snapshot, error) {
			return sourcecatalog.Snapshot{}, nil
		}
	})
	watches := &recordingProjectWatches{}
	server.Watch.BindProjectWatch = watches

	proj, err := projecttest.CreateWithRoot(t.Context(), server.Watch.ProjectRegistry, linkedRoot(t))
	testutil.FailErr(t, "create project", err)
	rootA := proj.Roots[0].Path
	rootB, err := project.ResolveExistingDir(t.TempDir())
	testutil.FailErr(t, "resolve root B", err)
	degradedA := repochange.WatchCoverage{Root: rootA, Watching: true, Truncated: 2, WatchLimit: true}
	liveB := repochange.WatchCoverage{Root: rootB, Watching: true, Complete: true}
	server.Watch.CoverageForRoot = func(root string) repochange.WatchCoverage {
		if filepath.Clean(root) == filepath.Clean(rootA) {
			return degradedA
		}
		return liveB
	}
	projBoth := *proj
	projBoth.Roots = append([]project.Root(nil), proj.Roots...)
	projBoth.Roots = append(projBoth.Roots, project.Root{ID: "root-b", Path: rootB})

	publishWatchCoverageForTest(t.Context(), server.Watch, &projBoth)
	if got := len(sink.snapshot()); got != 1 {
		t.Fatalf("got %d events, want 1", got)
	}

	// Partial root detach via RebindProjectWatch (drop rootA, keep rootB) must prune rootA.
	projOnlyB := *proj
	projOnlyB.Roots = []project.Root{{ID: "root-b", Path: rootB}}
	testutil.FailErr(t, "rebind drop rootA", server.Watch.RebindProjectWatch(t.Context(), &projOnlyB))

	server.Watch.sourceWatchMu.Lock()
	state := server.Watch.watchCoverage[proj.ID]
	_, hasRootA := state.roots[filepath.Clean(rootA)]
	server.Watch.sourceWatchMu.Unlock()
	if hasRootA {
		t.Fatal("expected detached rootA to be pruned from watchCoverage map")
	}

	// Reattaching previously degraded rootA must emit its first degraded notice again.
	publishWatchCoverageForTest(t.Context(), server.Watch, &projBoth)
	if got := len(sink.snapshot()); got != 2 {
		t.Fatalf("got %d events after rootA reopen, want 2", got)
	}

	// Full project stop/park must remove the entire project entry from watchCoverage.
	testutil.FailErr(t, "stop project watch", server.Watch.StopProjectWatch(t.Context(), proj.ID))
	server.Watch.sourceWatchMu.Lock()
	_, hasProject := server.Watch.watchCoverage[proj.ID]
	server.Watch.sourceWatchMu.Unlock()
	if hasProject {
		t.Fatal("expected stopped project to be deleted from watchCoverage map")
	}

	// Reopening the stopped project while still degraded must emit its first notice cleanly.
	publishWatchCoverageForTest(t.Context(), server.Watch, &projBoth)
	if got := len(sink.snapshot()); got != 3 {
		t.Fatalf("got %d events after project reopen, want 3", got)
	}
	watches.requireCalls(t, ensureCall(rootB), stopCall)
}

func TestWatchCoverageNotificationSerializesConcurrentAndOutOfOrderObservations(t *testing.T) {
	sink := &recordingSourceSink{}
	t.Cleanup(sourcefeed.Bind(sink))

	root := t.TempDir()
	var covMu sync.Mutex
	currentCov := repochange.WatchCoverage{Root: root, Watching: true, Truncated: 1, WatchLimit: true}
	setCov := func(c repochange.WatchCoverage) {
		covMu.Lock()
		defer covMu.Unlock()
		currentCov = c
	}
	getCov := func(string) repochange.WatchCoverage {
		covMu.Lock()
		defer covMu.Unlock()
		return currentCov
	}

	server := newSourceHandlerFixture(t, func(d *Deps) {
		d.WatchNeedsSeed = func(string) bool { return false }
		d.CatalogSnapshot = func(context.Context, string, []sourcecatalog.Root) (sourcecatalog.Snapshot, error) {
			return sourcecatalog.Snapshot{}, nil
		}
	})
	server.Watch.CoverageForRoot = getCov

	proj, err := projecttest.CreateWithRoot(t.Context(), server.Watch.ProjectRegistry, root)
	testutil.FailErr(t, "create project", err)

	// Part A: Two concurrent calls observing the same degraded state must serialize
	// and emit only a single resync event.
	firstEntered := make(chan struct{})
	releaseFirst := make(chan struct{})
	var hookOnce sync.Once
	sink.setHook(func(context.Context, wire.SourceChangesEvent) error {
		hookOnce.Do(func() {
			close(firstEntered)
			<-releaseFirst
		})
		return nil
	})

	done1 := make(chan struct{}, 1)
	done2 := make(chan struct{}, 1)
	go func() {
		publishWatchCoverageForTest(t.Context(), server.Watch, proj)
		done1 <- struct{}{}
	}()
	<-firstEntered
	go func() {
		publishWatchCoverageForTest(t.Context(), server.Watch, proj)
		done2 <- struct{}{}
	}()
	close(releaseFirst)

	<-done1
	<-done2
	if got := len(sink.snapshot()); got != 1 {
		t.Fatalf("concurrent identical observations emitted %d events, want 1", got)
	}

	// Part B: While a degraded update (Truncated=5) is in flight, coverage recovers to live
	// and a second goroutine arrives. The serialized path must emit both transitions in order
	// and commit live as the final state (no stale clobber).
	setCov(repochange.WatchCoverage{Root: root, Watching: true, Truncated: 5, WatchLimit: true})
	inFlight := make(chan struct{})
	releaseInFlight := make(chan struct{})
	var flightOnce sync.Once
	sink.setHook(func(context.Context, wire.SourceChangesEvent) error {
		flightOnce.Do(func() {
			close(inFlight)
			<-releaseInFlight
		})
		return nil
	})

	go func() {
		publishWatchCoverageForTest(t.Context(), server.Watch, proj)
		done1 <- struct{}{}
	}()
	<-inFlight
	setCov(repochange.WatchCoverage{Root: root, Watching: true, Complete: true})
	go func() {
		publishWatchCoverageForTest(t.Context(), server.Watch, proj)
		done2 <- struct{}{}
	}()
	close(releaseInFlight)

	<-done1
	<-done2
	if got := len(sink.snapshot()); got != 3 {
		t.Fatalf("got %d events after ordered recovery, want 3", got)
	}
	// Final committed state must be live (so another live check is silent).
	sink.setHook(nil)
	publishWatchCoverageForTest(t.Context(), server.Watch, proj)
	if got := len(sink.snapshot()); got != 3 {
		t.Fatalf("stale goroutine clobbered live state: got %d events, want 3", got)
	}

	// Part C: Concurrent StopProjectWatch while a publish is in flight must not allow
	// the finishing publish to resurrect the cleared entry.
	setCov(repochange.WatchCoverage{Root: root, Watching: true, Truncated: 9, WatchLimit: true})
	detachFlight := make(chan struct{})
	releaseDetachFlight := make(chan struct{})
	var detachOnce sync.Once
	sink.setHook(func(context.Context, wire.SourceChangesEvent) error {
		detachOnce.Do(func() {
			close(detachFlight)
			<-releaseDetachFlight
		})
		return nil
	})

	go func() {
		publishWatchCoverageForTest(t.Context(), server.Watch, proj)
		done1 <- struct{}{}
	}()
	<-detachFlight
	testutil.FailErr(t, "stop during in-flight publish", server.Watch.StopProjectWatch(t.Context(), proj.ID))
	close(releaseDetachFlight)
	<-done1

	server.Watch.sourceWatchMu.Lock()
	_, resurrected := server.Watch.watchCoverage[proj.ID]
	server.Watch.sourceWatchMu.Unlock()
	if resurrected {
		t.Fatal("in-flight publish resurrected cleared watchCoverage entry after StopProjectWatch")
	}
}

func TestWatchCoveragePostSeedAbortsWhenDetachedOrSuspendedMidSeed(t *testing.T) {
	cases := []struct {
		name            string
		initialDegraded bool
		partialDetach   bool
		suspend         bool
	}{
		{name: "root_detach_mid_seed_from_healthy", initialDegraded: false},
		{name: "root_detach_mid_seed_from_degraded", initialDegraded: true},
		{name: "project_suspend_mid_seed_from_healthy", initialDegraded: false, suspend: true},
		{name: "partial_root_detach_mid_seed_from_healthy", initialDegraded: false, partialDetach: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sink := &recordingSourceSink{}
			t.Cleanup(sourcefeed.Bind(sink))

			coverage := &rootCoverages{}

			entered := make(chan struct{})
			release := make(chan struct{})
			var pauseOnce sync.Once
			var needsSeed atomic.Bool
			needsSeed.Store(true)

			server := newSourceHandlerFixture(t, func(d *Deps) {
				d.SourceInventory = &countingInventory{}
				d.WatchNeedsSeed = func(string) bool { return needsSeed.Load() }
				d.CatalogSnapshot = func(ctx context.Context, _ string, _ []sourcecatalog.Root) (sourcecatalog.Snapshot, error) {
					pauseOnce.Do(func() {
						close(entered)
						select {
						case <-release:
						case <-ctx.Done():
						}
					})
					return sourcecatalog.Snapshot{}, nil
				}
			})
			server.Watch.CoverageForRoot = coverage.get
			watches := &recordingProjectWatches{}
			server.Watch.BindProjectWatch = watches

			proj, err := projecttest.CreateWithRoot(t.Context(), server.Watch.ProjectRegistry, linkedRoot(t))
			testutil.FailErr(t, "create project", err)
			rootA := proj.Roots[0].Path

			var rootB string
			targetProj := proj
			if tc.partialDetach {
				rootB, err = project.ResolveExistingDir(t.TempDir())
				testutil.FailErr(t, "resolve root B", err)
				coverage.set(rootB, repochange.WatchCoverage{Root: rootB, Watching: true, Complete: true})
				projWithTwo := *proj
				projWithTwo.Roots = append([]project.Root(nil), proj.Roots...)
				projWithTwo.Roots = append(projWithTwo.Roots, project.Root{ID: "root-b", Path: rootB})
				targetProj = &projWithTwo
			}

			wantBeforeRelease := 0
			if tc.initialDegraded {
				coverage.set(rootA, repochange.WatchCoverage{Root: rootA, Watching: true, Truncated: 1, WatchLimit: true})
				wantBeforeRelease = 1
			} else {
				coverage.set(rootA, repochange.WatchCoverage{Root: rootA, Watching: true, Complete: true})
			}

			done := make(chan struct{})
			go func() {
				defer close(done)
				if tc.partialDetach {
					server.Watch.ensureWorkspaceWatch(t.Context(), targetProj)
				} else {
					server.Watch.EnsureSourceWatch(t.Context(), proj.ID)
				}
			}()

			select {
			case <-entered:
			case <-t.Context().Done():
				t.Fatal("timed out waiting for CatalogSnapshot barrier")
			}

			if got := len(sink.snapshot()); got != wantBeforeRelease {
				t.Fatalf("got %d pre-seed events, want %d", got, wantBeforeRelease)
			}

			// Simulate seeding-era watch-limit transition, then detach/suspend mid-seed.
			degraded := repochange.WatchCoverage{Root: rootA, Watching: true, Truncated: 56, WatchLimit: true}
			coverage.set(rootA, degraded)

			restore := func() {}
			switch {
			case tc.suspend:
				resume, suspendErr := server.Watch.SuspendProjectWatch(t.Context(), proj.ID)
				testutil.FailErr(t, "suspend project mid-seed", suspendErr)
				restore = resume
			case tc.partialDetach:
				onlyB := *proj
				onlyB.Roots = []project.Root{{ID: "root-b", Path: rootB}}
				testutil.FailErr(t, "partial detach rootA mid-seed", server.Watch.RebindProjectWatch(t.Context(), &onlyB))
			default:
				detached := &project.Project{ID: proj.ID, Roots: nil}
				testutil.FailErr(t, "detach rootA mid-seed", server.Watch.RebindProjectWatch(t.Context(), detached))
			}

			beforeRelease := len(sink.snapshot())
			close(release)
			select {
			case <-done:
			case <-t.Context().Done():
				t.Fatal("timed out waiting for in-flight EnsureSourceWatch to finish")
			}

			// Old producer must NOT publish to the old workspace and must NOT recreate/reinsert rootA.
			if got := len(sink.snapshot()); got != beforeRelease {
				t.Fatalf("stale in-flight EnsureSourceWatch emitted event: got %d total, want %d", got, beforeRelease)
			}
			server.Watch.sourceWatchMu.Lock()
			state := server.Watch.watchCoverage[proj.ID]
			hasRootA := state != nil && state.roots != nil && func() bool {
				_, ok := state.roots[filepath.Clean(rootA)]
				return ok
			}()
			server.Watch.sourceWatchMu.Unlock()
			if tc.partialDetach {
				if hasRootA {
					t.Fatal("stale in-flight ensureWorkspaceWatch reinserted detached rootA into watchCoverage")
				}
			} else if state != nil {
				t.Fatal("stale in-flight EnsureSourceWatch recreated cleared watchCoverage entry")
			}

			// Reattach/resume in the unchanged degraded state MUST deliver the workspace resync notification.
			restore()
			needsSeed.Store(false)
			if tc.partialDetach {
				server.Watch.ensureWorkspaceWatch(t.Context(), targetProj)
			} else {
				server.Watch.EnsureSourceWatch(t.Context(), proj.ID)
			}
			events := sink.snapshot()
			if len(events) != beforeRelease+1 {
				t.Fatalf("reattached/resumed degraded root emitted %d total events, want %d", len(events), beforeRelease+1)
			}
			last := events[len(events)-1]
			if last.ProjectID != proj.ID || last.WorkspaceID != targetProj.WorkspaceID() || !last.Resync {
				t.Fatalf("unexpected reattach/resume resync event: %+v", last)
			}
			if tc.partialDetach {
				watches.requireCalls(t, ensureCall(rootA, rootB), ensureCall(rootB), ensureCall(rootA, rootB))
			} else {
				watches.requireCalls(t, ensureCall(rootA), stopCall, ensureCall(rootA))
			}
		})
	}
}

func TestWatchCoverageNotificationRecoversInSessionOnFileReopen(t *testing.T) {
	sink := &recordingSourceSink{}
	t.Cleanup(sourcefeed.Bind(sink))

	root := t.TempDir()
	var covMu sync.Mutex
	currentCov := repochange.WatchCoverage{Root: root, Watching: true, Truncated: 56, WatchLimit: true}
	reseeded := make(chan struct{}, 1)
	setCov := func(c repochange.WatchCoverage) {
		covMu.Lock()
		defer covMu.Unlock()
		currentCov = c
	}
	getCov := func(string) repochange.WatchCoverage {
		covMu.Lock()
		defer covMu.Unlock()
		return currentCov
	}

	server := newSourceHandlerFixture(t, func(d *Deps) {
		d.SourceInventory = &countingInventory{}
		d.WatchNeedsSeed = func(string) bool {
			return getCov(root).Truncated > 0
		}
		d.CatalogSnapshot = func(context.Context, string, []sourcecatalog.Root) (sourcecatalog.Snapshot, error) {
			setCov(repochange.WatchCoverage{Root: root, Watching: true, Complete: true, Truncated: 0, WatchLimit: false})
			select {
			case reseeded <- struct{}{}:
			default:
			}
			return sourcecatalog.Snapshot{}, nil
		}
	})
	server.Watch.CoverageForRoot = getCov
	watches := &recordingProjectWatches{}
	server.Watch.BindProjectWatch = watches

	proj, err := projecttest.CreateWithRoot(t.Context(), server.Watch.ProjectRegistry, root)
	testutil.FailErr(t, "create project", err)
	t.Cleanup(func() {
		_ = server.Watch.StopProjectWatch(context.Background(), proj.ID)
		server.Views.background.Wait(context.Background())
	})

	// 1. Initial degraded observation emits watch-limit resync.
	publishWatchCoverageForTest(t.Context(), server.Watch, proj)
	awaitSourceEvents(t, "initial watch-limit resync", sink, proj.ID, 1)

	// 2. User reopens a file in-session via Editor.OnDocumentOpened -> schedules
	//    degraded watch recovery, re-seeds to live, and emits recovery resync.
	if server.Editor.OnDocumentOpened == nil {
		t.Fatal("expected sourceapi.New to wire Editor.OnDocumentOpened")
	}
	server.Editor.OnDocumentOpened(t.Context(), proj)
	select {
	case <-reseeded:
	case <-t.Context().Done():
		t.Fatal("timed out waiting for reopen-triggered watch reseed")
	}

	events := awaitSourceEvents(t, "recovery resync published after reopen", sink, proj.ID, 2)
	if events[1].ProjectID != proj.ID || events[1].WorkspaceID != proj.WorkspaceID() || !events[1].Resync {
		t.Fatalf("unexpected recovery resync event: %+v", events[1])
	}

	// 3. Once coverage is live, ScheduleDegradedWatchRecovery is a zero-work no-op.
	if server.Watch.ScheduleDegradedWatchRecovery(t.Context(), proj) {
		t.Fatal("expected ScheduleDegradedWatchRecovery to return false on healthy live project")
	}

	// 4. Suspended or stale-generation projects must NOT trigger redundant recovery scheduling.
	setCov(repochange.WatchCoverage{Root: root, Watching: true, Truncated: 12, WatchLimit: true})
	resume, err := server.Watch.SuspendProjectWatch(t.Context(), proj.ID)
	testutil.FailErr(t, "suspend project", err)
	if server.Watch.ScheduleDegradedWatchRecovery(t.Context(), proj) {
		t.Fatal("expected ScheduleDegradedWatchRecovery to return false while project watch is suspended")
	}
	resume()

	staleProj := *proj
	staleProj.RootsGeneration++
	if server.Watch.ScheduleDegradedWatchRecovery(t.Context(), &staleProj) {
		t.Fatal("expected ScheduleDegradedWatchRecovery to return false for stale RootsGeneration")
	}
}

// rootCoverages is a concurrency-safe CoverageForRoot fake keyed by root path.
type rootCoverages struct {
	mu    sync.Mutex
	roots map[string]repochange.WatchCoverage
}

func (c *rootCoverages) set(root string, coverage repochange.WatchCoverage) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.roots == nil {
		c.roots = map[string]repochange.WatchCoverage{}
	}
	c.roots[root] = coverage
}

func (c *rootCoverages) get(root string) repochange.WatchCoverage {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.roots[root]
}
