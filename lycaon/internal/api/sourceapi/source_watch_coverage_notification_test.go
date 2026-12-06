package sourceapi

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"sync"
	"testing"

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

func TestWatchCoverageNotificationCoversRootFailureSeedingLimitRecoveryDedupeAndScope(t *testing.T) {
	sink := &recordingSourceSink{}
	t.Cleanup(sourcefeed.Bind(sink))

	var mu sync.Mutex
	covByRoot := map[string]repochange.WatchCoverage{}
	setCov := func(root string, c repochange.WatchCoverage) {
		mu.Lock()
		defer mu.Unlock()
		covByRoot[root] = c
	}
	getCov := func(root string) repochange.WatchCoverage {
		mu.Lock()
		defer mu.Unlock()
		return covByRoot[root]
	}

	server := newSourceHandlerFixture(t, func(d *Deps) {
		d.WatchNeedsSeed = func(string) bool { return false }
		d.CatalogSnapshot = func(context.Context, string, []sourcecatalog.Root) (sourcecatalog.Snapshot, error) {
			return sourcecatalog.Snapshot{}, nil
		}
	})
	server.Watch.CoverageForRoot = getCov

	rootA := t.TempDir()
	rootB := t.TempDir()
	projA, err := projecttest.CreateWithRoot(t.Context(), server.Watch.ProjectRegistry, rootA)
	testutil.FailErr(t, "create project A", err)
	projB, err := projecttest.CreateWithRoot(t.Context(), server.Watch.ProjectRegistry, rootB)
	testutil.FailErr(t, "create project B", err)

	// 1. Root enrollment failure (ENOSPC on root: Watching=true, Truncated=1, WatchLimit=true)
	//    must emit one project-scoped resync event for projA only.
	setCov(rootA, repochange.WatchCoverage{Root: rootA, Watching: true, Truncated: 1, WatchLimit: true})
	setCov(rootB, repochange.WatchCoverage{Root: rootB, Watching: true, Complete: true})
	if !server.Watch.publishWatchCoverageChanges(t.Context(), projA) {
		t.Fatal("expected resync notification on initial root enrollment ENOSPC")
	}
	// Healthy initial state on projB must NOT emit a redundant resync.
	if server.Watch.publishWatchCoverageChanges(t.Context(), projB) {
		t.Fatal("unexpected resync notification for healthy initial project B")
	}
	events := sink.snapshot()
	if len(events) != 1 {
		t.Fatalf("got %d events, want 1", len(events))
	}
	if events[0].ProjectID != projA.ID || events[0].WorkspaceID != projA.WorkspaceID() || !events[0].Resync {
		t.Fatalf("unexpected event scope/resync: %+v", events[0])
	}

	// 2. Duplicate unchanged degraded coverage must NOT spam notifications.
	if server.Watch.publishWatchCoverageChanges(t.Context(), projA) {
		t.Fatal("expected duplicate unchanged degraded coverage to be suppressed")
	}
	if got := len(sink.snapshot()); got != 1 {
		t.Fatalf("duplicate coverage emitted event: got %d, want 1", got)
	}

	// 3. Background seeding hits ENOSPC on additional subdirectories (Truncated 1 -> 56):
	//    meaningful transition must emit a scoped resync event.
	setCov(rootA, repochange.WatchCoverage{Root: rootA, Watching: true, Truncated: 56, WatchLimit: true})
	if !server.Watch.publishWatchCoverageChanges(t.Context(), projA) {
		t.Fatal("expected resync notification when background seeding hit watch limit")
	}
	if got := len(sink.snapshot()); got != 2 {
		t.Fatalf("got %d events after seeding ENOSPC, want 2", got)
	}

	// 4. Recovery back to live (Truncated=0, WatchLimit=false):
	//    meaningful transition must emit a scoped resync event so UI clears the banner.
	setCov(rootA, repochange.WatchCoverage{Root: rootA, Watching: true, Complete: true, Truncated: 0, WatchLimit: false})
	if !server.Watch.publishWatchCoverageChanges(t.Context(), projA) {
		t.Fatal("expected resync notification on recovery to live coverage")
	}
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
	if server.Watch.publishWatchCoverageChanges(t.Context(), projA) {
		t.Fatal("expected unchanged recovered live coverage to be suppressed")
	}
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
	if server.Watch.publishWatchCoverageChanges(t.Context(), proj) {
		t.Fatal("expected false when sink publication fails")
	}
	if got := len(sink.snapshot()); got != 0 {
		t.Fatalf("failed publish recorded %d events, want 0", got)
	}

	// 2. Canceled context must NOT commit coverage.
	sink.setHook(nil)
	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	if server.Watch.publishWatchCoverageChanges(canceledCtx, proj) {
		t.Fatal("expected false for canceled context")
	}
	if got := len(sink.snapshot()); got != 0 {
		t.Fatalf("canceled publish recorded %d events, want 0", got)
	}

	// 3. Next identical degraded observation must retry and succeed once.
	if !server.Watch.publishWatchCoverageChanges(t.Context(), proj) {
		t.Fatal("expected retry on identical degraded coverage after failure/cancel")
	}
	if got := len(sink.snapshot()); got != 1 {
		t.Fatalf("got %d events after retry, want 1", got)
	}

	// 4. Subsequent identical degraded observation is now suppressed.
	if server.Watch.publishWatchCoverageChanges(t.Context(), proj) {
		t.Fatal("expected committed degraded coverage to suppress duplicate")
	}
	if got := len(sink.snapshot()); got != 1 {
		t.Fatalf("got %d events after dedupe, want 1", got)
	}
}

func TestWatchCoverageNotificationPrunesOnDetachStopAndEmitsOnReopen(t *testing.T) {
	sink := &recordingSourceSink{}
	t.Cleanup(sourcefeed.Bind(sink))

	rootA := t.TempDir()
	rootB := t.TempDir()
	degradedA := repochange.WatchCoverage{Root: rootA, Watching: true, Truncated: 2, WatchLimit: true}
	liveB := repochange.WatchCoverage{Root: rootB, Watching: true, Complete: true}

	server := newSourceHandlerFixture(t, func(d *Deps) {
		d.WatchNeedsSeed = func(string) bool { return false }
		d.CatalogSnapshot = func(context.Context, string, []sourcecatalog.Root) (sourcecatalog.Snapshot, error) {
			return sourcecatalog.Snapshot{}, nil
		}
	})
	server.Watch.CoverageForRoot = func(root string) repochange.WatchCoverage {
		if filepath.Clean(root) == filepath.Clean(rootA) {
			return degradedA
		}
		return liveB
	}

	proj, err := projecttest.CreateWithRoot(t.Context(), server.Watch.ProjectRegistry, rootA)
	testutil.FailErr(t, "create project", err)
	projBoth := *proj
	projBoth.Roots = append([]project.Root(nil), proj.Roots...)
	projBoth.Roots = append(projBoth.Roots, project.Root{ID: "root-b", Path: rootB})

	if !server.Watch.publishWatchCoverageChanges(t.Context(), &projBoth) {
		t.Fatal("expected initial degraded notice for rootA")
	}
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
	if !server.Watch.publishWatchCoverageChanges(t.Context(), &projBoth) {
		t.Fatal("expected reopened previously degraded rootA to emit notice")
	}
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
	if !server.Watch.publishWatchCoverageChanges(t.Context(), &projBoth) {
		t.Fatal("expected reopened stopped project to emit first degraded notice")
	}
	if got := len(sink.snapshot()); got != 3 {
		t.Fatalf("got %d events after project reopen, want 3", got)
	}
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

	done1 := make(chan bool, 1)
	done2 := make(chan bool, 1)
	go func() { done1 <- server.Watch.publishWatchCoverageChanges(t.Context(), proj) }()
	<-firstEntered
	go func() { done2 <- server.Watch.publishWatchCoverageChanges(t.Context(), proj) }()
	close(releaseFirst)

	res1, res2 := <-done1, <-done2
	if !res1 || res2 {
		t.Fatalf("expected exactly first concurrent identical call to publish (got %v, %v)", res1, res2)
	}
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

	go func() { done1 <- server.Watch.publishWatchCoverageChanges(t.Context(), proj) }()
	<-inFlight
	setCov(repochange.WatchCoverage{Root: root, Watching: true, Complete: true})
	go func() { done2 <- server.Watch.publishWatchCoverageChanges(t.Context(), proj) }()
	close(releaseInFlight)

	if !(<-done1) || !(<-done2) {
		t.Fatal("expected degraded update and subsequent recovery to both publish in order")
	}
	if got := len(sink.snapshot()); got != 3 {
		t.Fatalf("got %d events after ordered recovery, want 3", got)
	}
	// Final committed state must be live (so another live check is silent).
	sink.setHook(nil)
	if server.Watch.publishWatchCoverageChanges(t.Context(), proj) {
		t.Fatal("stale goroutine clobbered live state")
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

	go func() { done1 <- server.Watch.publishWatchCoverageChanges(t.Context(), proj) }()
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
		d.WatchNeedsSeed = func(string) bool {
			return getCov(root).Truncated > 0
		}
		d.CatalogSnapshot = func(context.Context, string, []sourcecatalog.Root) (sourcecatalog.Snapshot, error) {
			// Simulate capacity restored when seeding runs on reopen.
			setCov(repochange.WatchCoverage{Root: root, Watching: true, Complete: true, Truncated: 0, WatchLimit: false})
			select {
			case reseeded <- struct{}{}:
			default:
			}
			return sourcecatalog.Snapshot{}, nil
		}
	})
	server.Watch.CoverageForRoot = getCov

	proj, err := projecttest.CreateWithRoot(t.Context(), server.Watch.ProjectRegistry, root)
	testutil.FailErr(t, "create project", err)
	t.Cleanup(func() { _ = server.Watch.StopProjectWatch(context.Background(), proj.ID) })

	// 1. Initial degraded observation emits watch-limit resync.
	if !server.Watch.publishWatchCoverageChanges(t.Context(), proj) {
		t.Fatal("expected initial degraded watch-limit resync")
	}
	if got := len(sink.snapshot()); got != 1 {
		t.Fatalf("got %d events, want 1", got)
	}

	// 2. User reopens a file in-session via Editor.OnDocumentOpened -> schedules
	//    degraded watch recovery, re-seeds to live, and emits recovery resync.
	if server.Editor.OnDocumentOpened == nil {
		t.Fatal("expected sourceapi.New to wire Editor.OnDocumentOpened")
	}
	server.Editor.OnDocumentOpened(t.Context(), proj)
	<-reseeded

	// Wait for the recovery resync event to be published after seeding completes.
	testutil.WaitFor(t, "recovery resync published after reopen", func() bool {
		return len(sink.snapshot()) == 2
	})
	events := sink.snapshot()
	if events[1].ProjectID != proj.ID || !events[1].Resync {
		t.Fatalf("unexpected recovery resync event: %+v", events[1])
	}

	// 3. Once coverage is live, ScheduleDegradedWatchRecovery is a zero-work no-op.
	if server.Watch.ScheduleDegradedWatchRecovery(t.Context(), proj) {
		t.Fatal("expected ScheduleDegradedWatchRecovery to return false on healthy live project")
	}
}
