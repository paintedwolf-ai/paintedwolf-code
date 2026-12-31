package sourceapi

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/project/projecttest"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/sourcefeed"
	"github.com/lycaon/lycaon/internal/sourcesnapshot"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestSecondProjectBindingAndSubscriberResyncPreserveCoveredPhysicalObservations(t *testing.T) {
	repochangetest.Acquire(t)
	inventory := &countingInventory{}
	server := newSourceHandlerFixture(t, func(d *Deps) {
		d.WatchNeedsSeed = func(string) bool { return false }
		d.SourceInventory = inventory
	})

	sharedDir, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve physical checkout path", err)
	testutil.FailErr(t, "mkdir src", os.MkdirAll(filepath.Join(sharedDir, "src"), 0o755))
	testutil.FailErr(t, "write main.go", os.WriteFile(filepath.Join(sharedDir, "src/main.go"), []byte("package main\n"), 0o600))

	projA, err := projecttest.CreateWithRoot(t.Context(), server.Watch.ProjectRegistry, sharedDir)
	testutil.FailErr(t, "create projA", err)
	t.Cleanup(func() { _ = sourcefeed.StopProjectWatch(context.Background(), projA.ID) })

	projB, err := projecttest.CreateWithRoot(t.Context(), server.Watch.ProjectRegistry, sharedDir)
	testutil.FailErr(t, "create projB", err)
	t.Cleanup(func() { _ = sourcefeed.StopProjectWatch(context.Background(), projB.ID) })

	// Bind Project A first to establish complete physical watcher coverage on sharedDir.
	if !server.Watch.ensureWorkspaceWatch(t.Context(), projA) {
		t.Fatal("projA watch failed to bind")
	}
	repochange.SeedExistingWatch(t.Context(), sharedDir, []repochange.WatchDirectory{
		{Path: sharedDir, EntryCount: 1},
		{Path: filepath.Join(sharedDir, "src"), EntryCount: 1},
	})
	server.Views.background.Wait(context.Background())
	testutil.WaitFor(t, "sharedDir watcher complete", func() bool {
		return repochange.Coverage(sharedDir).Complete && repochange.DirWatched(sharedDir, ".")
	})

	snapDir := t.TempDir()
	snapStore := sourcesnapshot.New(
		testdbfixture.Open(t, "snap.db"),
		sourceblob.New(filepath.Join(snapDir, "blobs")),
		filepath.Join(snapDir, "obs.db"),
		nil,
	)
	t.Cleanup(func() { _ = snapStore.Close() })

	snapA, err := snapStore.Ensure(t.Context(), sourcesnapshot.Request{
		Roots: []sourcesnapshot.Root{{Path: sharedDir}},
	})
	testutil.FailErr(t, "projA snapshot ensure", err)
	baselineSurveys := measureUnchangedSnapshotBaseline(t, snapStore, sharedDir, snapA.ID)

	cat := sourcecatalog.New()
	t.Cleanup(func() { testutil.FailErr(t, "drain catalog", cat.Drain(context.Background())) })
	rootA := sourcecatalog.Root{ID: projA.Roots[0].ID, Path: sharedDir}
	rootB := sourcecatalog.Root{ID: projB.Roots[0].ID, Path: sharedDir}
	testutil.FailErr(t, "projA await navigation", cat.Directories.AwaitNavigation(t.Context(), projA.ID, rootA))

	var resyncEvents int
	var eventsMu sync.Mutex
	t.Cleanup(repochange.RegisterObserver(func(_ context.Context, ev repochange.Event) {
		if ev.Kind != repochange.WorktreeChanged {
			return
		}
		for _, ch := range ev.Changes {
			if ch.Kind == repochange.WorktreeChangeResync {
				eventsMu.Lock()
				resyncEvents++
				eventsMu.Unlock()
			}
		}
	}))

	epochBeforeB := repochange.CurrentEpoch(sharedDir)
	snapBeforeB := snapStore.Metrics()
	catBeforeB := cat.Directories.Metrics()
	invBeforeB := inventory.count()

	// Bind Project B on the already-covered checkout and replay resync-only subscriber notifications.
	if !server.Watch.ensureWorkspaceWatch(t.Context(), projB) {
		t.Fatal("projB watch failed to bind")
	}
	for range 3 {
		server.Watch.observeWorkspaceChanges(t.Context(), projB, sourcefeed.ExternalBatch{Resync: true})
	}
	testutil.FailErr(t, "wait watch work", server.Watch.Wait(t.Context()))
	server.Views.background.Wait(context.Background())

	// Subscriber inventory reconciled for projB without invalidating covered physical observations.
	if inventory.count() <= invBeforeB {
		t.Fatalf("subscriber inventory did not reconcile on projB bind/resync: %d -> %d", invBeforeB, inventory.count())
	}
	eventsMu.Lock()
	gotResyncs := resyncEvents
	eventsMu.Unlock()
	if gotResyncs != 0 {
		t.Fatalf("binding second project on covered checkout emitted %d physical resync events, want 0", gotResyncs)
	}
	if repochange.CurrentEpoch(sharedDir) != epochBeforeB {
		t.Fatal("covered physical epoch advanced on second project bind or subscriber resync")
	}

	snapB, err := snapStore.Ensure(t.Context(), sourcesnapshot.Request{
		Roots: []sourcesnapshot.Root{{Path: sharedDir}},
	})
	testutil.FailErr(t, "projB snapshot ensure", err)
	if snapB.ID != snapA.ID {
		t.Fatalf("second project snapshot ID = %s, want %s", snapB.ID, snapA.ID)
	}
	if snapB.Quality != sourcesnapshot.CaptureExact {
		t.Fatalf("second project snapshot quality = %q, want %q", snapB.Quality, sourcesnapshot.CaptureExact)
	}
	if gotSurveys := snapStore.Metrics().Surveys - snapBeforeB.Surveys; gotSurveys != baselineSurveys {
		t.Fatalf("second project ensure ran %d physical surveys, want %d (matching unchanged baseline)", gotSurveys, baselineSurveys)
	}

	testutil.FailErr(t, "projB await navigation", cat.Directories.AwaitNavigation(t.Context(), projB.ID, rootB))
	if afterCat := cat.Directories.Metrics(); afterCat.PhysicalDirectoryReads != catBeforeB.PhysicalDirectoryReads || afterCat.BoundaryEncodes != catBeforeB.BoundaryEncodes {
		t.Fatalf("projB navigation did duplicate physical/encode work: %+v -> %+v", catBeforeB, afterCat)
	}
	if uncovered := uncoveredWorkspaceRoots(nil); uncovered != nil {
		t.Fatalf("uncoveredWorkspaceRoots(nil) = %v, want nil", uncovered)
	}
}

func measureUnchangedSnapshotBaseline(t *testing.T, snapStore *sourcesnapshot.Store, sharedDir, wantID string) int64 {
	t.Helper()
	wantStatus := repochange.SettleUnproven
	var wantSurveys int64 = 1
	if repochange.PlatformBarrierOrdered {
		wantStatus = repochange.SettleQuiet
		wantSurveys = 0
	}
	if gotStatus := repochange.SettleRootStatus(t.Context(), sharedDir, 5*time.Second); gotStatus != wantStatus {
		t.Fatalf("SettleRootStatus(sharedDir) = %v, want %v", gotStatus, wantStatus)
	}
	before := snapStore.Metrics()
	snap, err := snapStore.Ensure(t.Context(), sourcesnapshot.Request{
		Roots: []sourcesnapshot.Root{{Path: sharedDir}},
	})
	testutil.FailErr(t, "projA unchanged baseline snapshot ensure", err)
	if snap.ID != wantID {
		t.Fatalf("unchanged projA baseline snapshot ID = %s, want %s", snap.ID, wantID)
	}
	if snap.Quality != sourcesnapshot.CaptureExact {
		t.Fatalf("unchanged projA baseline snapshot quality = %q, want %q", snap.Quality, sourcesnapshot.CaptureExact)
	}
	surveys := snapStore.Metrics().Surveys - before.Surveys
	if surveys != wantSurveys {
		t.Fatalf("unchanged baseline ensure ran %d physical surveys, want %d (ordered=%v)", surveys, wantSurveys, repochange.PlatformBarrierOrdered)
	}
	return surveys
}
