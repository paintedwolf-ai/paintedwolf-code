package sourceapi

import (
	"context"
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

type staleSeedReattachMode int

const (
	staleSeedFailedDeliveryRetry staleSeedReattachMode = iota
	staleSeedPendingRecovery
	staleSeedCommittedRecovery
	staleSeedDetachWithoutReopen
)

type staleSeedReattachFixture struct {
	t             *testing.T
	sink          *recordingSourceSink
	watch         *Watch
	proj          *project.Project
	targetProj    *project.Project
	partialDetach bool
	rootA         string
	rootB         string
	liveA         repochange.WatchCoverage
	liveADTO      wire.SourceWatchCoverage
	degradedA     repochange.WatchCoverage
	degradedADTO  wire.SourceWatchCoverage
	liveBDTO      wire.SourceWatchCoverage
	covMu         sync.Mutex
	covByRoot     map[string]repochange.WatchCoverage
	finishSeed    func()
	oldState      *projectWatchCoverage
	oldGen        uint64
	eventsCount   int
}

func (f *staleSeedReattachFixture) setCov(root string, c repochange.WatchCoverage) {
	f.covMu.Lock()
	defer f.covMu.Unlock()
	f.covByRoot[root] = c
}

func (f *staleSeedReattachFixture) getCov(root string) repochange.WatchCoverage {
	f.covMu.Lock()
	defer f.covMu.Unlock()
	return f.covByRoot[root]
}

func (f *staleSeedReattachFixture) requireDelta(wantDelta int) {
	f.t.Helper()
	f.eventsCount = requireResyncEventDelta(
		f.t, f.sink, f.eventsCount, wantDelta, f.proj.ID, f.targetProj.WorkspaceID(),
	)
}

func (f *staleSeedReattachFixture) requireRetainedRootB(roots map[string]wire.SourceWatchCoverage) {
	f.t.Helper()
	if f.partialDetach {
		requireRootCoverage(f.t, roots, f.rootB, f.liveBDTO)
	}
}

func watchCoverageSnapshot(w *Watch, projectID string) (*projectWatchCoverage, uint64, map[string]wire.SourceWatchCoverage) {
	w.sourceWatchMu.Lock()
	defer w.sourceWatchMu.Unlock()
	state := w.watchCoverage[projectID]
	if state == nil {
		return nil, 0, nil
	}
	roots := make(map[string]wire.SourceWatchCoverage, len(state.roots))
	for k, v := range state.roots {
		roots[k] = v
	}
	return state, state.generation, roots
}

func requireResyncEventDelta(t *testing.T, sink *recordingSourceSink, before, wantDelta int, projectID, workspaceID string) int {
	t.Helper()
	events := sink.snapshot()
	wantTotal := before + wantDelta
	if len(events) != wantTotal {
		t.Fatalf("got %d total events (delta %d), want %d (delta %d): %+v", len(events), len(events)-before, wantTotal, wantDelta, events)
	}
	for _, ev := range events[before:] {
		if ev.ProjectID != projectID || ev.WorkspaceID != workspaceID || !ev.Resync {
			t.Fatalf("unexpected resync event %+v, want project=%q workspace=%q resync=true", ev, projectID, workspaceID)
		}
	}
	return len(events)
}

func requireRootCoverage(t *testing.T, roots map[string]wire.SourceWatchCoverage, root string, want wire.SourceWatchCoverage) {
	t.Helper()
	got, ok := roots[filepath.Clean(root)]
	if !ok {
		t.Fatalf("missing recorded coverage for root %q in %+v", root, roots)
	}
	if got != want {
		t.Fatalf("root %q coverage=%+v, want %+v", root, got, want)
	}
}

func requireRootAbsent(t *testing.T, roots map[string]wire.SourceWatchCoverage, root string) {
	t.Helper()
	if got, ok := roots[filepath.Clean(root)]; ok {
		t.Fatalf("unexpected recorded coverage for root %q: %+v", root, got)
	}
}

func newStaleSeedReattachFixture(t *testing.T, partialDetach bool) *staleSeedReattachFixture {
	t.Helper()
	f := &staleSeedReattachFixture{
		t:             t,
		sink:          &recordingSourceSink{},
		partialDetach: partialDetach,
		covByRoot:     map[string]repochange.WatchCoverage{},
	}
	t.Cleanup(sourcefeed.Bind(f.sink))

	entered := make(chan struct{})
	release := make(chan struct{})
	var pauseOnce sync.Once
	server := newSourceHandlerFixture(t, func(d *Deps) {
		d.SourceInventory = &countingInventory{}
		d.WatchNeedsSeed = func(string) bool { return true }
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
	f.watch = server.Watch
	f.watch.CoverageForRoot = f.getCov

	proj, err := projecttest.CreateWithRoot(t.Context(), f.watch.ProjectRegistry, linkedRoot(t))
	testutil.FailErr(t, "create project", err)
	f.proj = proj
	f.targetProj = proj
	f.rootA = proj.Roots[0].Path
	f.liveA = repochange.WatchCoverage{Root: f.rootA, Watching: true, Complete: true}
	f.liveADTO = SourceWatchCoverageDTO(f.liveA)
	f.degradedA = repochange.WatchCoverage{Root: f.rootA, Watching: true, Truncated: 56, WatchLimit: true}
	f.degradedADTO = SourceWatchCoverageDTO(f.degradedA)
	f.setCov(f.rootA, f.liveA)

	if partialDetach {
		rootB, err := project.ResolveExistingDir(t.TempDir())
		testutil.FailErr(t, "resolve root B", err)
		liveB := repochange.WatchCoverage{Root: rootB, Watching: true, Complete: true}
		f.rootB = rootB
		f.liveBDTO = SourceWatchCoverageDTO(liveB)
		f.setCov(rootB, liveB)
		projWithTwo := *proj
		projWithTwo.Roots = append([]project.Root(nil), proj.Roots...)
		projWithTwo.Roots = append(projWithTwo.Roots, project.Root{ID: "root-b", Path: rootB})
		f.targetProj = &projWithTwo
	}

	// Bind first so first-bind resync is separated from coverage notifications.
	f.eventsCount = bindCoverageFixture(t, f.watch, f.targetProj, f.sink)
	t.Cleanup(func() {
		testutil.FailErr(t, "stop watch", f.watch.StopProjectWatch(context.Background(), f.proj.ID))
	})

	done := make(chan struct{})
	go func() {
		defer close(done)
		f.watch.ensureWorkspaceWatch(t.Context(), f.targetProj)
	}()
	f.finishSeed = sync.OnceFunc(func() {
		close(release)
		<-done
	})
	// Register after StopProjectWatch so LIFO cleanup releases and joins any
	// parked snapshot before tearing down watches even if setup fails early.
	t.Cleanup(f.finishSeed)

	select {
	case <-entered:
	case <-done:
		t.Fatal("watch returned without entering CatalogSnapshot")
	}

	f.requireDelta(0)
	oldState, oldGen, oldRoots := watchCoverageSnapshot(f.watch, f.proj.ID)
	if oldState == nil {
		t.Fatal("expected initial watch coverage state to be bound")
	}
	f.oldState = oldState
	f.oldGen = oldGen
	requireRootCoverage(t, oldRoots, f.rootA, f.liveADTO)
	f.requireRetainedRootB(oldRoots)
	return f
}

func (f *staleSeedReattachFixture) detachMidSeed() {
	f.t.Helper()
	if f.partialDetach {
		onlyB := *f.proj
		onlyB.Roots = []project.Root{{ID: "root-b", Path: f.rootB}}
		testutil.FailErr(f.t, "partial detach rootA mid-seed", f.watch.RebindProjectWatch(f.t.Context(), &onlyB))
		detachedState, detachedGen, detachedRoots := watchCoverageSnapshot(f.watch, f.proj.ID)
		if detachedState != f.oldState {
			f.t.Fatal("partial detach replaced project coverage state instead of retaining it")
		}
		if detachedGen <= f.oldGen {
			f.t.Fatalf("partial detach generation=%d, want > %d", detachedGen, f.oldGen)
		}
		requireRootAbsent(f.t, detachedRoots, f.rootA)
		f.requireRetainedRootB(detachedRoots)
		return
	}
	detached := &project.Project{ID: f.proj.ID, Roots: nil}
	testutil.FailErr(f.t, "detach rootA mid-seed", f.watch.RebindProjectWatch(f.t.Context(), detached))
	if detachedState, _, _ := watchCoverageSnapshot(f.watch, f.proj.ID); detachedState != nil {
		f.t.Fatal("full detach retained project coverage state")
	}
}

func (f *staleSeedReattachFixture) reattachAndPublishDegraded(failDelivery bool) map[string]wire.SourceWatchCoverage {
	f.t.Helper()
	// Reattach the original generated root and exercise replacement coverage
	// directly through the production publication path before releasing the stale seed.
	f.eventsCount = bindCoverageFixture(f.t, f.watch, f.targetProj, f.sink)
	f.setCov(f.rootA, f.degradedA)
	if failDelivery {
		f.sink.setHook(func(context.Context, wire.SourceChangesEvent) error {
			return errors.New("transient replacement delivery failure")
		})
	}
	publishWatchCoverageForTest(f.t.Context(), f.watch, f.targetProj)

	newState, newGen, newRoots := watchCoverageSnapshot(f.watch, f.proj.ID)
	if f.partialDetach {
		if newState != f.oldState {
			f.t.Fatal("partial reattach replaced retained coverage state")
		}
		if newGen <= f.oldGen {
			f.t.Fatalf("partial reattach generation=%d, want > %d", newGen, f.oldGen)
		}
		f.requireRetainedRootB(newRoots)
	} else if newState == nil || newState == f.oldState {
		f.t.Fatal("full reattach did not bind a new coverage state identity")
	}
	return newRoots
}

func (f *staleSeedReattachFixture) verifyDetachWithoutReopen() {
	f.t.Helper()
	f.setCov(f.rootA, f.degradedA)
	f.finishSeed()
	f.requireDelta(0)
	requireDetachedCoverage(f.t, f.watch, f.proj.ID, f.rootA, f.rootB)
	if f.partialDetach {
		_, _, roots := watchCoverageSnapshot(f.watch, f.proj.ID)
		f.requireRetainedRootB(roots)
	}
}

func (f *staleSeedReattachFixture) verifyFailedDeliveryRetry() {
	f.t.Helper()
	newRoots := f.reattachAndPublishDegraded(true)
	f.requireDelta(0)
	requireRootAbsent(f.t, newRoots, f.rootA)

	// Permit delivery before releasing the stale seed so an obsolete check
	// would visibly consume the replacement's pending retry.
	f.sink.setHook(nil)
	f.finishSeed()
	f.requireDelta(0)
	_, _, afterStaleRoots := watchCoverageSnapshot(f.watch, f.proj.ID)
	requireRootAbsent(f.t, afterStaleRoots, f.rootA)
	f.requireRetainedRootB(afterStaleRoots)

	// Explicitly drive the replacement retry, then confirm live recovery.
	publishWatchCoverageForTest(f.t.Context(), f.watch, f.targetProj)
	f.requireDelta(1)
	_, _, afterRetryRoots := watchCoverageSnapshot(f.watch, f.proj.ID)
	requireRootCoverage(f.t, afterRetryRoots, f.rootA, f.degradedADTO)
	publishWatchCoverageForTest(f.t.Context(), f.watch, f.targetProj)
	f.requireDelta(0)

	f.setCov(f.rootA, f.liveA)
	publishWatchCoverageForTest(f.t.Context(), f.watch, f.targetProj)
	f.requireDelta(1)
}

func (f *staleSeedReattachFixture) verifyPendingRecovery() {
	f.t.Helper()
	newRoots := f.reattachAndPublishDegraded(false)
	f.requireDelta(1)
	requireRootCoverage(f.t, newRoots, f.rootA, f.degradedADTO)

	// Move rootA to live before the stale seed returns, without publishing yet.
	f.setCov(f.rootA, f.liveA)
	f.finishSeed()
	f.requireDelta(0)
	_, _, afterStaleRoots := watchCoverageSnapshot(f.watch, f.proj.ID)
	requireRootCoverage(f.t, afterStaleRoots, f.rootA, f.degradedADTO)
	f.requireRetainedRootB(afterStaleRoots)

	// Explicitly drive current recovery, then assert via a subsequent live change.
	publishWatchCoverageForTest(f.t.Context(), f.watch, f.targetProj)
	f.requireDelta(1)
	_, _, recoveredRoots := watchCoverageSnapshot(f.watch, f.proj.ID)
	requireRootCoverage(f.t, recoveredRoots, f.rootA, f.liveADTO)
	f.verifyFollowUpLiveTransition(7)
}

func (f *staleSeedReattachFixture) verifyCommittedRecovery() {
	f.t.Helper()
	newRoots := f.reattachAndPublishDegraded(false)
	f.requireDelta(1)
	requireRootCoverage(f.t, newRoots, f.rootA, f.degradedADTO)

	// Commit current recovery first, then release stale seed and require no duplicate.
	f.setCov(f.rootA, f.liveA)
	publishWatchCoverageForTest(f.t.Context(), f.watch, f.targetProj)
	f.requireDelta(1)
	_, _, recoveredRoots := watchCoverageSnapshot(f.watch, f.proj.ID)
	requireRootCoverage(f.t, recoveredRoots, f.rootA, f.liveADTO)

	f.finishSeed()
	f.requireDelta(0)
	_, _, afterStaleRoots := watchCoverageSnapshot(f.watch, f.proj.ID)
	requireRootCoverage(f.t, afterStaleRoots, f.rootA, f.liveADTO)
	f.requireRetainedRootB(afterStaleRoots)
	f.verifyFollowUpLiveTransition(9)
}

func (f *staleSeedReattachFixture) verifyFollowUpLiveTransition(truncated int) {
	f.t.Helper()
	followUp := repochange.WatchCoverage{Root: f.rootA, Watching: true, Truncated: truncated, WatchLimit: true}
	f.setCov(f.rootA, followUp)
	publishWatchCoverageForTest(f.t.Context(), f.watch, f.targetProj)
	f.requireDelta(1)
	f.setCov(f.rootA, f.liveA)
	publishWatchCoverageForTest(f.t.Context(), f.watch, f.targetProj)
	f.requireDelta(1)
}

func (f *staleSeedReattachFixture) verifyFinalLiveAndDrain() {
	f.t.Helper()
	_, _, finalRoots := watchCoverageSnapshot(f.watch, f.proj.ID)
	requireRootCoverage(f.t, finalRoots, f.rootA, f.liveADTO)
	f.requireRetainedRootB(finalRoots)
	publishWatchCoverageForTest(f.t.Context(), f.watch, f.targetProj)
	f.requireDelta(0)
	f.drain()
}

func (f *staleSeedReattachFixture) drain() {
	f.t.Helper()
	f.watch.background.Wait(f.t.Context())
	testutil.FailErr(f.t, "drain watch workers", f.watch.Wait(f.t.Context()))
}

func TestWatchCoverageStaleSeedIgnoredAfterReattachBeforeReturn(t *testing.T) {
	cases := []struct {
		name          string
		partialDetach bool
		mode          staleSeedReattachMode
	}{
		{name: "full_detach/failed_delivery_retry_after_stale_return", partialDetach: false, mode: staleSeedFailedDeliveryRetry},
		{name: "partial_detach/failed_delivery_retry_after_stale_return", partialDetach: true, mode: staleSeedFailedDeliveryRetry},
		{name: "full_detach/pending_recovery_after_stale_return", partialDetach: false, mode: staleSeedPendingRecovery},
		{name: "partial_detach/pending_recovery_after_stale_return", partialDetach: true, mode: staleSeedPendingRecovery},
		{name: "full_detach/committed_recovery_before_stale_return", partialDetach: false, mode: staleSeedCommittedRecovery},
		{name: "partial_detach/committed_recovery_before_stale_return", partialDetach: true, mode: staleSeedCommittedRecovery},
		{name: "full_detach/detach_without_reopen_control", partialDetach: false, mode: staleSeedDetachWithoutReopen},
		{name: "partial_detach/detach_without_reopen_control", partialDetach: true, mode: staleSeedDetachWithoutReopen},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runStaleSeedReattachCase(t, tc.partialDetach, tc.mode)
		})
	}
}

func runStaleSeedReattachCase(t *testing.T, partialDetach bool, mode staleSeedReattachMode) {
	t.Helper()
	f := newStaleSeedReattachFixture(t, partialDetach)
	f.detachMidSeed()

	switch mode {
	case staleSeedFailedDeliveryRetry:
		f.verifyFailedDeliveryRetry()
		f.verifyFinalLiveAndDrain()
	case staleSeedPendingRecovery:
		f.verifyPendingRecovery()
		f.verifyFinalLiveAndDrain()
	case staleSeedCommittedRecovery:
		f.verifyCommittedRecovery()
		f.verifyFinalLiveAndDrain()
	case staleSeedDetachWithoutReopen:
		f.verifyDetachWithoutReopen()
		f.drain()
	}
}
