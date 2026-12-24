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

func verifyFollowUpLiveTransition(
	t *testing.T,
	watch *Watch,
	sink *recordingSourceSink,
	targetProj *project.Project,
	rootA string,
	liveA repochange.WatchCoverage,
	setCov func(string, repochange.WatchCoverage),
	truncated int,
	eventsCount int,
) int {
	t.Helper()
	followUp := repochange.WatchCoverage{Root: rootA, Watching: true, Truncated: truncated, WatchLimit: true}
	setCov(rootA, followUp)
	publishWatchCoverageForTest(t.Context(), watch, targetProj)
	eventsCount = requireResyncEventDelta(t, sink, eventsCount, 1, targetProj.ID, targetProj.WorkspaceID())
	setCov(rootA, liveA)
	publishWatchCoverageForTest(t.Context(), watch, targetProj)
	return requireResyncEventDelta(t, sink, eventsCount, 1, targetProj.ID, targetProj.WorkspaceID())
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
	sink := &recordingSourceSink{}
	t.Cleanup(sourcefeed.Bind(sink))

	var covMu sync.Mutex
	covByRoot := map[string]repochange.WatchCoverage{}
	setCov := func(root string, c repochange.WatchCoverage) {
		covMu.Lock()
		defer covMu.Unlock()
		covByRoot[root] = c
	}
	getCov := func(root string) repochange.WatchCoverage {
		covMu.Lock()
		defer covMu.Unlock()
		return covByRoot[root]
	}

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
	server.Watch.CoverageForRoot = getCov

	proj, err := projecttest.CreateWithRoot(t.Context(), server.Watch.ProjectRegistry, linkedRoot(t))
	testutil.FailErr(t, "create project", err)
	rootA := proj.Roots[0].Path
	liveA := repochange.WatchCoverage{Root: rootA, Watching: true, Complete: true}
	liveADTO := SourceWatchCoverageDTO(liveA)
	degradedA := repochange.WatchCoverage{Root: rootA, Watching: true, Truncated: 56, WatchLimit: true}
	degradedADTO := SourceWatchCoverageDTO(degradedA)
	setCov(rootA, liveA)

	var rootB string
	var liveBDTO wire.SourceWatchCoverage
	targetProj := proj
	if partialDetach {
		rootB, err = project.ResolveExistingDir(t.TempDir())
		testutil.FailErr(t, "resolve root B", err)
		liveB := repochange.WatchCoverage{Root: rootB, Watching: true, Complete: true}
		liveBDTO = SourceWatchCoverageDTO(liveB)
		setCov(rootB, liveB)
		projWithTwo := *proj
		projWithTwo.Roots = append([]project.Root(nil), proj.Roots...)
		projWithTwo.Roots = append(projWithTwo.Roots, project.Root{ID: "root-b", Path: rootB})
		targetProj = &projWithTwo
	}

	// Bind first so first-bind resync is separated from coverage notifications.
	bindCoverageFixture(t, server.Watch, targetProj)
	t.Cleanup(func() {
		testutil.FailErr(t, "stop watch", server.Watch.StopProjectWatch(context.Background(), proj.ID))
	})

	done := make(chan struct{})
	go func() {
		defer close(done)
		server.Watch.ensureWorkspaceWatch(t.Context(), targetProj)
	}()
	finishSeed := sync.OnceFunc(func() {
		close(release)
		<-done
	})
	defer finishSeed()

	select {
	case <-entered:
	case <-done:
		t.Fatal("watch returned without entering CatalogSnapshot")
	}

	eventsCount := requireResyncEventDelta(t, sink, 0, 0, proj.ID, targetProj.WorkspaceID())
	oldState, oldGen, oldRoots := watchCoverageSnapshot(server.Watch, proj.ID)
	if oldState == nil {
		t.Fatal("expected initial watch coverage state to be bound")
	}
	requireRootCoverage(t, oldRoots, rootA, liveADTO)
	if partialDetach {
		requireRootCoverage(t, oldRoots, rootB, liveBDTO)
	}

	// Detach rootA while the original CatalogSnapshot is still blocked.
	if partialDetach {
		onlyB := *proj
		onlyB.Roots = []project.Root{{ID: "root-b", Path: rootB}}
		testutil.FailErr(t, "partial detach rootA mid-seed", server.Watch.RebindProjectWatch(t.Context(), &onlyB))
		detachedState, detachedGen, detachedRoots := watchCoverageSnapshot(server.Watch, proj.ID)
		if detachedState != oldState {
			t.Fatal("partial detach replaced project coverage state instead of retaining it")
		}
		if detachedGen <= oldGen {
			t.Fatalf("partial detach generation=%d, want > %d", detachedGen, oldGen)
		}
		requireRootAbsent(t, detachedRoots, rootA)
		requireRootCoverage(t, detachedRoots, rootB, liveBDTO)
	} else {
		detached := &project.Project{ID: proj.ID, Roots: nil}
		testutil.FailErr(t, "detach rootA mid-seed", server.Watch.RebindProjectWatch(t.Context(), detached))
		if detachedState, _, _ := watchCoverageSnapshot(server.Watch, proj.ID); detachedState != nil {
			t.Fatal("full detach retained project coverage state")
		}
	}

	if mode == staleSeedDetachWithoutReopen {
		setCov(rootA, degradedA)
		finishSeed()
		requireResyncEventDelta(t, sink, eventsCount, 0, proj.ID, targetProj.WorkspaceID())
		requireDetachedCoverage(t, server.Watch, proj.ID, rootA, rootB)
		if partialDetach {
			_, _, roots := watchCoverageSnapshot(server.Watch, proj.ID)
			requireRootCoverage(t, roots, rootB, liveBDTO)
		}
		server.Watch.background.Wait(t.Context())
		testutil.FailErr(t, "drain watch after detach control", server.Watch.Wait(t.Context()))
		return
	}

	// Reattach the original generated root and exercise replacement coverage
	// directly through the production publication path before releasing the stale seed.
	bindCoverageFixture(t, server.Watch, targetProj)
	setCov(rootA, degradedA)
	if mode == staleSeedFailedDeliveryRetry {
		sink.setHook(func(context.Context, wire.SourceChangesEvent) error {
			return errors.New("transient replacement delivery failure")
		})
	}
	publishWatchCoverageForTest(t.Context(), server.Watch, targetProj)

	newState, newGen, newRoots := watchCoverageSnapshot(server.Watch, proj.ID)
	if partialDetach {
		if newState != oldState {
			t.Fatal("partial reattach replaced retained coverage state")
		}
		if newGen <= oldGen {
			t.Fatalf("partial reattach generation=%d, want > %d", newGen, oldGen)
		}
		requireRootCoverage(t, newRoots, rootB, liveBDTO)
	} else if newState == nil || newState == oldState {
		t.Fatal("full reattach did not bind a new coverage state identity")
	}

	switch mode {
	case staleSeedFailedDeliveryRetry:
		eventsCount = requireResyncEventDelta(t, sink, eventsCount, 0, proj.ID, targetProj.WorkspaceID())
		requireRootAbsent(t, newRoots, rootA)

		// Permit delivery before releasing the stale seed so an obsolete check
		// would visibly consume the replacement's pending retry.
		sink.setHook(nil)
		finishSeed()
		eventsCount = requireResyncEventDelta(t, sink, eventsCount, 0, proj.ID, targetProj.WorkspaceID())
		_, _, afterStaleRoots := watchCoverageSnapshot(server.Watch, proj.ID)
		requireRootAbsent(t, afterStaleRoots, rootA)
		if partialDetach {
			requireRootCoverage(t, afterStaleRoots, rootB, liveBDTO)
		}

		// Explicitly drive the replacement retry, then confirm live recovery.
		publishWatchCoverageForTest(t.Context(), server.Watch, targetProj)
		eventsCount = requireResyncEventDelta(t, sink, eventsCount, 1, proj.ID, targetProj.WorkspaceID())
		_, _, afterRetryRoots := watchCoverageSnapshot(server.Watch, proj.ID)
		requireRootCoverage(t, afterRetryRoots, rootA, degradedADTO)
		publishWatchCoverageForTest(t.Context(), server.Watch, targetProj)
		eventsCount = requireResyncEventDelta(t, sink, eventsCount, 0, proj.ID, targetProj.WorkspaceID())

		setCov(rootA, liveA)
		publishWatchCoverageForTest(t.Context(), server.Watch, targetProj)
		eventsCount = requireResyncEventDelta(t, sink, eventsCount, 1, proj.ID, targetProj.WorkspaceID())

	case staleSeedPendingRecovery:
		eventsCount = requireResyncEventDelta(t, sink, eventsCount, 1, proj.ID, targetProj.WorkspaceID())
		requireRootCoverage(t, newRoots, rootA, degradedADTO)

		// Move rootA to live before the stale seed returns, without publishing yet.
		setCov(rootA, liveA)
		finishSeed()
		eventsCount = requireResyncEventDelta(t, sink, eventsCount, 0, proj.ID, targetProj.WorkspaceID())
		_, _, afterStaleRoots := watchCoverageSnapshot(server.Watch, proj.ID)
		requireRootCoverage(t, afterStaleRoots, rootA, degradedADTO)
		if partialDetach {
			requireRootCoverage(t, afterStaleRoots, rootB, liveBDTO)
		}

		// Explicitly drive current recovery, then assert via a subsequent live change.
		publishWatchCoverageForTest(t.Context(), server.Watch, targetProj)
		eventsCount = requireResyncEventDelta(t, sink, eventsCount, 1, proj.ID, targetProj.WorkspaceID())
		_, _, recoveredRoots := watchCoverageSnapshot(server.Watch, proj.ID)
		requireRootCoverage(t, recoveredRoots, rootA, liveADTO)

		eventsCount = verifyFollowUpLiveTransition(t, server.Watch, sink, targetProj, rootA, liveA, setCov, 7, eventsCount)

	case staleSeedCommittedRecovery:
		eventsCount = requireResyncEventDelta(t, sink, eventsCount, 1, proj.ID, targetProj.WorkspaceID())
		requireRootCoverage(t, newRoots, rootA, degradedADTO)

		// Commit current recovery first, then release stale seed and require no duplicate.
		setCov(rootA, liveA)
		publishWatchCoverageForTest(t.Context(), server.Watch, targetProj)
		eventsCount = requireResyncEventDelta(t, sink, eventsCount, 1, proj.ID, targetProj.WorkspaceID())
		_, _, recoveredRoots := watchCoverageSnapshot(server.Watch, proj.ID)
		requireRootCoverage(t, recoveredRoots, rootA, liveADTO)

		finishSeed()
		eventsCount = requireResyncEventDelta(t, sink, eventsCount, 0, proj.ID, targetProj.WorkspaceID())
		_, _, afterStaleRoots := watchCoverageSnapshot(server.Watch, proj.ID)
		requireRootCoverage(t, afterStaleRoots, rootA, liveADTO)
		if partialDetach {
			requireRootCoverage(t, afterStaleRoots, rootB, liveBDTO)
		}

		eventsCount = verifyFollowUpLiveTransition(t, server.Watch, sink, targetProj, rootA, liveA, setCov, 9, eventsCount)
	}

	_, _, finalRoots := watchCoverageSnapshot(server.Watch, proj.ID)
	requireRootCoverage(t, finalRoots, rootA, liveADTO)
	if partialDetach {
		requireRootCoverage(t, finalRoots, rootB, liveBDTO)
	}
	publishWatchCoverageForTest(t.Context(), server.Watch, targetProj)
	requireResyncEventDelta(t, sink, eventsCount, 0, proj.ID, targetProj.WorkspaceID())

	server.Watch.background.Wait(t.Context())
	testutil.FailErr(t, "drain watch workers", server.Watch.Wait(t.Context()))
}
