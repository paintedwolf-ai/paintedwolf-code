package sourcecatalog

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/backgroundwork"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workcount"
)

func newSettlementTestCatalog() *Catalog {
	catalog := New()
	catalog.Trees.broker = backgroundwork.New(map[backgroundwork.Resource]backgroundwork.Limits{
		backgroundwork.ResourceMetadata: {Total: 2, PerLane: 1},
	})
	return catalog
}

func TestObserveServesMovingGenerationWhileReconciling(t *testing.T) {
	t.Parallel()
	rootPath := t.TempDir()
	catalog := newSettlementTestCatalog()
	var builds atomic.Int32
	refreshStarted := make(chan struct{})
	releaseRefresh := make(chan struct{})
	catalog.build = func(ctx context.Context, roots []Root, _ walkPolicy) (Snapshot, error) {
		switch builds.Add(1) {
		case 1:
			repochange.Notify(ctx, repochange.Event{
				ProjectDir: roots[0].Path,
				Kind:       repochange.WorktreeChanged,
				Source:     repochange.SourceMutation,
			})
		case 2:
			close(refreshStarted)
			select {
			case <-releaseRefresh:
			case <-ctx.Done():
				return Snapshot{}, ctx.Err()
			}
		}
		return Snapshot{State: StateReady, Roots: append([]Root(nil), roots...)}, nil
	}

	roots := []Root{{ID: "root", Path: rootPath}}
	snapshot, err := catalog.Snapshot(t.Context(), "project", roots)
	if err != nil {
		testutil.FailErr(t, "build moving generation", err)
	}
	if !snapshot.Moving || len(snapshot.Epochs) != 0 || builds.Load() != 1 {
		t.Fatalf("snapshot = {moving:%t epochs:%d builds:%d}", snapshot.Moving, len(snapshot.Epochs), builds.Load())
	}

	current, err := catalog.Observe(t.Context(), "project", roots)
	if err != nil {
		testutil.FailErr(t, "observe moving generation", err)
	}
	if !current.Moving || !current.Refreshing {
		t.Fatalf("current = {moving:%t refreshing:%t}", current.Moving, current.Refreshing)
	}
	select {
	case <-refreshStarted:
	case <-t.Context().Done():
		t.Fatal("background reconciliation did not start")
	}
	close(releaseRefresh)
	pinned, err := catalog.Snapshot(t.Context(), "project", roots)
	if err != nil {
		testutil.FailErr(t, "join reconciliation", err)
	}
	if pinned.Moving || len(pinned.Epochs) == 0 || builds.Load() != 2 {
		t.Fatalf("pinned = {moving:%t epochs:%d builds:%d}", pinned.Moving, len(pinned.Epochs), builds.Load())
	}
}

func TestObserveJoinsKnownInvalidationOnce(t *testing.T) {
	t.Parallel()
	rootPath := t.TempDir()
	catalog := newSettlementTestCatalog()
	var builds atomic.Int32
	buildStarted := make(chan struct{})
	releaseBuild := make(chan struct{})
	var releaseOnce sync.Once
	closeRelease := func() { releaseOnce.Do(func() { close(releaseBuild) }) }
	t.Cleanup(closeRelease)
	catalog.build = func(ctx context.Context, roots []Root, _ walkPolicy) (Snapshot, error) {
		if builds.Add(1) == 2 {
			repochange.Notify(ctx, repochange.Event{
				ProjectDir: roots[0].Path,
				Kind:       repochange.WorktreeChanged,
				Source:     repochange.SourceMutation,
			})
			close(buildStarted)
			select {
			case <-releaseBuild:
			case <-ctx.Done():
				return Snapshot{}, ctx.Err()
			}
		}
		return Snapshot{State: StateReady, Roots: append([]Root(nil), roots...)}, nil
	}

	roots := []Root{{ID: "root", Path: rootPath}}
	_, err := catalog.Snapshot(t.Context(), "project", roots)
	testutil.FailErr(t, "build initial generation", err)
	catalog.InvalidateRoot(rootPath)

	type obsResult struct {
		snap Snapshot
		err  error
	}
	obsCh := make(chan obsResult, 1)
	go func() {
		snap, err := catalog.Observe(t.Context(), "project", roots)
		obsCh <- obsResult{snap, err}
	}()

	select {
	case <-buildStarted:
	case res := <-obsCh:
		t.Fatalf("Observe returned before build 2 started: snap={state:%s moving:%t epochs:%d builds:%d} err=%v",
			res.snap.State, res.snap.Moving, len(res.snap.Epochs), builds.Load(), res.err)
	case <-t.Context().Done():
		t.Fatal("build 2 did not start")
	}
	closeRelease()

	res := <-obsCh
	testutil.FailErr(t, "observe invalidated generation", res.err)
	if !res.snap.Moving || len(res.snap.Epochs) != 0 || builds.Load() != 2 {
		t.Fatalf("snapshot = {moving:%t epochs:%d builds:%d}", res.snap.Moving, len(res.snap.Epochs), builds.Load())
	}
}

func singleSlotBroker() *backgroundwork.Broker {
	return backgroundwork.New(map[backgroundwork.Resource]backgroundwork.Limits{backgroundwork.ResourceMetadata: {Total: 1}})
}

// brokeredCatalog returns a catalog admitting its builds through broker, with
// its build count.
func brokeredCatalog(broker *backgroundwork.Broker) (*Catalog, *atomic.Int32) {
	catalog := New()
	catalog.Trees.broker = broker
	var builds atomic.Int32
	catalog.build = func(_ context.Context, roots []Root, _ walkPolicy) (Snapshot, error) {
		builds.Add(1)
		return Snapshot{State: StateReady, Roots: append([]Root(nil), roots...)}, nil
	}
	return catalog, &builds
}

func holdMetadata(t *testing.T, broker *backgroundwork.Broker) func() {
	t.Helper()
	release, err := broker.Acquire(t.Context(), backgroundwork.Request{Resources: []backgroundwork.Resource{backgroundwork.ResourceMetadata}})
	testutil.FailErr(t, "hold the metadata slot", err)
	t.Cleanup(release)
	return release
}

// queueRefresh starts catalog's detached refresh of root under a fresh
// operation and waits until the refresh queues for admission.
func queueRefresh(t *testing.T, catalog *Catalog, root Root) {
	t.Helper()
	operation := "queued-refresh:" + t.Name() + ":" + root.Path
	if current := catalog.Current(workcount.Operation(t.Context(), operation), "project", []Root{root}); !current.Refreshing {
		t.Fatalf("%s started no refresh", root.Path)
	}
	awaitLeaseWait(t, operation)
}

// awaitLeaseWait waits until a broker request made under operation has queued.
func awaitLeaseWait(t *testing.T, operation string) {
	t.Helper()
	waits := workcount.For("blocking_waits")
	testutil.WaitFor(t, operation+" queued for admission", func() bool {
		return waits.Count(operation+"."+string(workcount.WaitLease)) > 0
	})
}

func TestObserveClaimsItsOwnBuildWhenAdmissionRefusesTheJoinedRefresh(t *testing.T) {
	t.Parallel()
	broker := singleSlotBroker()
	catalog, builds := brokeredCatalog(broker)
	root := Root{ID: "root", Path: t.TempDir()}
	_, err := catalog.Snapshot(t.Context(), "project", []Root{root})
	testutil.FailErr(t, "build initial generation", err)
	hold := holdMetadata(t, broker)
	catalog.InvalidateRoot(root.Path)

	operation := "observe-refused-refresh:" + root.Path
	type observation struct {
		snapshot Snapshot
		err      error
	}
	observed := make(chan observation, 1)
	go func() {
		snapshot, err := catalog.Observe(workcount.Operation(t.Context(), operation), "project", []Root{root})
		observed <- observation{snapshot, err}
	}()
	awaitLeaseWait(t, operation)
	// Another catalog's refresh of the same root at a newer epoch supersedes
	// the queued refresh Observe joined.
	repochange.Notify(t.Context(), repochange.Event{ProjectDir: root.Path, Kind: repochange.WorktreeChanged, Source: repochange.SourceMutation})
	newer, _ := brokeredCatalog(broker)
	queueRefresh(t, newer, root)
	hold()

	result := testutil.Receive(t, "observe result", observed)
	testutil.FailErr(t, "observe invalidated generation", result.err)
	// Observe returns only after the build it waited on, so the count is final.
	if got := builds.Load(); got != 2 || result.snapshot.State != StateReady {
		t.Fatalf("observe served {state:%s builds:%d}, want the rebuilt generation after 2 builds", result.snapshot.State, got)
	}
}

func TestDetachedRefreshIsNotSupersededByAnotherDirectoryWithTheSameRootID(t *testing.T) {
	t.Parallel()
	broker := singleSlotBroker()
	catalog, builds := brokeredCatalog(broker)
	root := Root{ID: "root", Path: t.TempDir()}
	_, err := catalog.Snapshot(t.Context(), "project", []Root{root})
	testutil.FailErr(t, "build initial generation", err)
	hold := holdMetadata(t, broker)
	catalog.InvalidateRoot(root.Path)
	queueRefresh(t, catalog, root)

	// Epochs count per directory, so another directory's newer epoch says
	// nothing about this root's queued refresh.
	other := Root{ID: root.ID, Path: t.TempDir()}
	for range repochange.CurrentEpoch(root.Path).Value + 1 {
		repochange.Notify(t.Context(), repochange.Event{ProjectDir: other.Path, Kind: repochange.WorktreeChanged, Source: repochange.SourceMutation})
	}
	otherCatalog, otherBuilds := brokeredCatalog(broker)
	queueRefresh(t, otherCatalog, other)
	hold()

	key := rootKey("project", root)
	testutil.WaitFor(t, "both refreshes settle", func() bool {
		return !catalog.refreshing(key) && !otherCatalog.refreshing(rootKey("project", other))
	})
	if builds.Load() != 2 || otherBuilds.Load() != 1 {
		t.Fatalf("refreshes {builds:%d other builds:%d}, want both admitted and built", builds.Load(), otherBuilds.Load())
	}
}

func TestObserveRetriesSupersededInvalidatedBuild(t *testing.T) {
	t.Parallel()
	rootPath := t.TempDir()
	catalog := newSettlementTestCatalog()
	var builds atomic.Int32
	attemptStarted := make(chan struct{})
	releaseAttempt := make(chan struct{})
	var releaseOnce sync.Once
	closeRelease := func() { releaseOnce.Do(func() { close(releaseAttempt) }) }
	t.Cleanup(closeRelease)
	observeJoined := make(chan struct{})
	var joinOnce sync.Once
	catalog.onJoinWait = func() {
		joinOnce.Do(func() { close(observeJoined) })
	}
	catalog.build = func(ctx context.Context, roots []Root, _ walkPolicy) (Snapshot, error) {
		switch builds.Add(1) {
		case 1:
			return Snapshot{State: StateReady, Roots: append([]Root(nil), roots...), Entries: []Entry{{Path: "v1.go"}}}, nil
		case 2:
			close(attemptStarted)
			select {
			case <-releaseAttempt:
			case <-ctx.Done():
				return Snapshot{}, ctx.Err()
			}
			return Snapshot{}, backgroundwork.ErrSuperseded
		default:
			return Snapshot{State: StateReady, Roots: append([]Root(nil), roots...), Entries: []Entry{{Path: "v2.go"}}}, nil
		}
	}

	roots := []Root{{ID: "root", Path: rootPath}}
	first, err := catalog.Snapshot(t.Context(), "project", roots)
	testutil.FailErr(t, "build initial generation", err)
	if len(first.Entries) != 1 || first.Entries[0].Path != "v1.go" {
		t.Fatalf("initial entries = %v, want [v1.go]", first.Entries)
	}
	catalog.InvalidateRoot(rootPath)

	type obsResult struct {
		snap Snapshot
		err  error
	}
	obsCh := make(chan obsResult, 1)
	go func() {
		snap, err := catalog.Observe(t.Context(), "project", roots)
		obsCh <- obsResult{snap, err}
	}()

	select {
	case <-attemptStarted:
	case res := <-obsCh:
		t.Fatalf("Observe returned before invalidated build started: snap={state:%s entries:%v builds:%d} err=%v",
			res.snap.State, res.snap.Entries, builds.Load(), res.err)
	case <-t.Context().Done():
		t.Fatal("invalidated build did not start")
	}
	select {
	case <-observeJoined:
	case res := <-obsCh:
		t.Fatalf("Observe returned before joining invalidated build: snap={state:%s entries:%v builds:%d} err=%v",
			res.snap.State, res.snap.Entries, builds.Load(), res.err)
	case <-t.Context().Done():
		t.Fatal("Observe did not join invalidated build")
	}
	closeRelease()

	res := <-obsCh
	testutil.FailErr(t, "observe after superseded invalidated build", res.err)
	if builds.Load() != 3 || len(res.snap.Entries) != 1 || res.snap.Entries[0].Path != "v2.go" {
		t.Fatalf("observe after superseded build = {builds:%d entries:%v}, want builds=3 entries=[v2.go]", builds.Load(), res.snap.Entries)
	}
}

func TestSettlementBoundsReuseWithoutCompleteWatcherCoverage(t *testing.T) {
	t.Parallel()
	rootPath := t.TempDir()
	if err := os.WriteFile(filepath.Join(rootPath, "first.txt"), []byte("one"), 0o600); err != nil {
		testutil.FailErr(t, "write first source", err)
	}

	now := time.Date(2026, time.August, 22, 12, 0, 0, 0, time.UTC)
	catalog := newSettlementTestCatalog()
	catalog.now = func() time.Time { return now }
	root := Root{ID: "root", Path: rootPath}
	first, err := catalog.Snapshot(context.Background(), "project", []Root{root})
	if err != nil {
		testutil.FailErr(t, "build first snapshot", err)
	}
	if len(first.Entries) != 1 {
		t.Fatalf("first entries = %d, want 1", len(first.Entries))
	}
	if _, settled := catalog.CurrentSettled(context.Background(), "project", []Root{root}); !settled {
		t.Fatal("new snapshot should be reusable inside incomplete-coverage TTL")
	}

	if err := os.WriteFile(filepath.Join(rootPath, "second.txt"), []byte("two"), 0o600); err != nil {
		testutil.FailErr(t, "write late source", err)
	}
	now = now.Add(incompleteCoverageTTL + time.Millisecond)
	if _, settled := catalog.CurrentSettled(context.Background(), "project", []Root{root}); settled {
		t.Fatal("snapshot past incomplete-coverage TTL reported fresh")
	}
	second, err := catalog.Snapshot(context.Background(), "project", []Root{root})
	if err != nil {
		testutil.FailErr(t, "reconcile late source", err)
	}
	if len(second.Entries) != 2 {
		t.Fatalf("reconciled entries = %d, want 2", len(second.Entries))
	}
}

func TestSettlementKeepsRevisionWhenTreeIsUnchanged(t *testing.T) {
	t.Parallel()
	rootPath := t.TempDir()
	if err := os.WriteFile(filepath.Join(rootPath, "source.txt"), []byte("one"), 0o600); err != nil {
		testutil.FailErr(t, "write source", err)
	}

	now := time.Date(2026, time.August, 22, 12, 0, 0, 0, time.UTC)
	catalog := newSettlementTestCatalog()
	catalog.now = func() time.Time { return now }
	root := Root{ID: "root", Path: rootPath}
	first, err := catalog.Snapshot(context.Background(), "project", []Root{root})
	testutil.FailErr(t, "build first snapshot", err)

	now = now.Add(incompleteCoverageTTL + time.Millisecond)
	second, err := catalog.Observe(context.Background(), "project", []Root{root})
	testutil.FailErr(t, "revalidate source", err)
	if second.Revision != first.Revision {
		t.Fatalf("revalidated revision = %d, want %d", second.Revision, first.Revision)
	}
}

func TestObserveWithinReturnsAnExpiredWaitWithoutAGeneration(t *testing.T) {
	t.Parallel()
	catalog := newSettlementTestCatalog()
	buildStarted := make(chan struct{})
	releaseBuild := make(chan struct{})
	var builds atomic.Int32
	catalog.build = func(ctx context.Context, roots []Root, _ walkPolicy) (Snapshot, error) {
		builds.Add(1)
		close(buildStarted)
		select {
		case <-releaseBuild:
		case <-ctx.Done():
			return Snapshot{}, ctx.Err()
		}
		return Snapshot{State: StateReady, Roots: append([]Root(nil), roots...)}, nil
	}
	roots := []Root{{ID: "root", Path: t.TempDir()}}

	_, _, err := catalog.ObserveWithin(t.Context(), "project", roots, 50*time.Millisecond)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("ObserveWithin error = %v, want an expired wait", err)
	}
	select {
	case <-buildStarted:
	case <-t.Context().Done():
		t.Fatal("the build did not start")
	}

	close(releaseBuild)
	snapshot, fresh, err := catalog.ObserveWithin(t.Context(), "project", roots, 5*time.Second)
	if err != nil {
		testutil.FailErr(t, "observe after the build", err)
	}
	if snapshot.State != StateReady || !fresh || builds.Load() != 1 {
		t.Fatalf("observe = {state:%s fresh:%t builds:%d}; the expired wait must not cancel or repeat the build", snapshot.State, fresh, builds.Load())
	}
}

func TestObserveWithinServesTheCompleteGenerationWhileItIsStale(t *testing.T) {
	t.Parallel()
	rootPath := t.TempDir()
	catalog := newSettlementTestCatalog()
	var builds atomic.Int32
	rebuildStarted := make(chan struct{})
	releaseRebuild := make(chan struct{})
	catalog.build = func(ctx context.Context, roots []Root, _ walkPolicy) (Snapshot, error) {
		if builds.Add(1) > 1 {
			select {
			case <-rebuildStarted:
			default:
				close(rebuildStarted)
			}
			select {
			case <-releaseRebuild:
			case <-ctx.Done():
				return Snapshot{}, ctx.Err()
			}
		}
		return Snapshot{State: StateReady, Roots: append([]Root(nil), roots...)}, nil
	}
	roots := []Root{{ID: "root", Path: rootPath}}
	first, err := catalog.Snapshot(t.Context(), "project", roots)
	if err != nil {
		testutil.FailErr(t, "build the first generation", err)
	}
	if first.State != StateReady || first.Moving {
		t.Fatalf("first generation = {state:%s moving:%t}", first.State, first.Moving)
	}

	repochange.Notify(t.Context(), repochange.Event{
		ProjectDir: rootPath,
		Kind:       repochange.WorktreeChanged,
		Source:     repochange.SourceMutation,
	})
	served, fresh, err := catalog.ObserveWithin(t.Context(), "project", roots, 50*time.Millisecond)
	if err != nil {
		testutil.FailErr(t, "observe while stale", err)
	}
	if served.State != StateReady || fresh {
		t.Fatalf("stale observe = {state:%s fresh:%t}, want the complete generation reported stale", served.State, fresh)
	}
	select {
	case <-rebuildStarted:
	case <-t.Context().Done():
		t.Fatal("the replacing build did not start")
	}

	close(releaseRebuild)
	current, fresh, err := catalog.ObserveWithin(t.Context(), "project", roots, 5*time.Second)
	if err != nil {
		testutil.FailErr(t, "observe after the rebuild", err)
	}
	if current.State != StateReady || !fresh {
		t.Fatalf("after rebuild = {state:%s fresh:%t}", current.State, fresh)
	}
}

func TestObserveExhaustedAdmissionPreservesFreshnessTruth(t *testing.T) {
	t.Parallel()

	t.Run("with_prior_complete_generation", func(t *testing.T) {
		t.Parallel()
		rootPath := t.TempDir()
		catalog := newSettlementTestCatalog()
		var initialDone atomic.Bool
		var failedAttempts atomic.Int32
		catalog.build = func(_ context.Context, roots []Root, _ walkPolicy) (Snapshot, error) {
			if initialDone.CompareAndSwap(false, true) {
				return Snapshot{State: StateReady, Roots: append([]Root(nil), roots...), Entries: []Entry{{Path: "v1.go"}}}, nil
			}
			failedAttempts.Add(1)
			return Snapshot{}, backgroundwork.ErrSuperseded
		}

		roots := []Root{{ID: "root", Path: rootPath}}
		first, err := catalog.Snapshot(t.Context(), "project", roots)
		testutil.FailErr(t, "build initial generation", err)
		if len(first.Entries) != 1 || first.Entries[0].Path != "v1.go" {
			t.Fatalf("initial entries = %v, want [v1.go]", first.Entries)
		}
		catalog.InvalidateRoot(rootPath)

		failedAttempts.Store(0)
		_, err = catalog.Snapshot(t.Context(), "project", roots)
		if !errors.Is(err, ErrRefreshUnresolved) || !errors.Is(err, backgroundwork.ErrSuperseded) {
			t.Fatalf("Snapshot exhausted error = %v, want ErrRefreshUnresolved wrapping ErrSuperseded", err)
		}
		if got := failedAttempts.Load(); got != maxRootBuildAttempts {
			t.Fatalf("Snapshot exhausted attempts = %d, want %d", got, maxRootBuildAttempts)
		}

		failedAttempts.Store(0)
		_, err = catalog.Observe(t.Context(), "project", roots)
		if !errors.Is(err, ErrRefreshUnresolved) || !errors.Is(err, backgroundwork.ErrSuperseded) {
			t.Fatalf("Observe exhausted error = %v, want ErrRefreshUnresolved wrapping ErrSuperseded", err)
		}

		failedAttempts.Store(0)
		served, current, err := catalog.ObserveWithin(t.Context(), "project", roots, time.Hour)
		if err != nil {
			testutil.FailErr(t, "ObserveWithin exhausted with prior complete generation", err)
		}
		if current {
			t.Fatal("ObserveWithin exhausted reported current=true for stale v1.go")
		}
		if served.State != StateReady || len(served.Entries) != 1 || served.Entries[0].Path != "v1.go" {
			t.Fatalf("ObserveWithin exhausted = {state:%s entries:%v}, want StateReady [v1.go]", served.State, served.Entries)
		}
		if got := failedAttempts.Load(); got < maxRootBuildAttempts || got > maxRootBuildAttempts+1 {
			t.Fatalf("ObserveWithin exhausted attempts = %d, want %d..%d", got, maxRootBuildAttempts, maxRootBuildAttempts+1)
		}
	})

	t.Run("without_prior_generation_cold", func(t *testing.T) {
		t.Parallel()
		rootPath := t.TempDir()
		catalog := newSettlementTestCatalog()
		var attempts atomic.Int32
		catalog.build = func(_ context.Context, _ []Root, _ walkPolicy) (Snapshot, error) {
			attempts.Add(1)
			return Snapshot{}, backgroundwork.ErrAcquireTimeout
		}

		roots := []Root{{ID: "root", Path: rootPath}}
		snap, err := catalog.Observe(t.Context(), "project", roots)
		if !errors.Is(err, ErrRefreshUnresolved) || !errors.Is(err, backgroundwork.ErrAcquireTimeout) {
			t.Fatalf("cold Observe exhausted error = %v, want ErrRefreshUnresolved wrapping ErrAcquireTimeout", err)
		}
		if snap.State != StateWarming || len(snap.Roots) != 1 || snap.Roots[0].ID != "root" {
			t.Fatalf("cold Observe exhausted snapshot = {state:%q roots:%v}, want StateWarming [root]", snap.State, snap.Roots)
		}

		attempts.Store(0)
		withinSnap, current, err := catalog.ObserveWithin(t.Context(), "project", roots, time.Hour)
		if current {
			t.Fatal("cold ObserveWithin exhausted reported current=true")
		}
		if !errors.Is(err, ErrRefreshUnresolved) || !errors.Is(err, backgroundwork.ErrAcquireTimeout) {
			t.Fatalf("cold ObserveWithin exhausted error = %v, want ErrRefreshUnresolved wrapping ErrAcquireTimeout", err)
		}
		if withinSnap.State != StateWarming || len(withinSnap.Roots) != 1 || withinSnap.Roots[0].ID != "root" {
			t.Fatalf("cold ObserveWithin exhausted snapshot = {state:%q roots:%v}, want StateWarming [root]", withinSnap.State, withinSnap.Roots)
		}
		if got := attempts.Load(); got < maxRootBuildAttempts || got > maxRootBuildAttempts+1 {
			t.Fatalf("cold ObserveWithin exhausted attempts = %d, want %d..%d", got, maxRootBuildAttempts, maxRootBuildAttempts+1)
		}
	})
}

func TestObserveSingleRootWalkFailurePreservesFailedSnapshot(t *testing.T) {
	t.Parallel()
	rootPath := t.TempDir()
	catalog := newSettlementTestCatalog()
	catalog.build = func(_ context.Context, roots []Root, _ walkPolicy) (Snapshot, error) {
		return Snapshot{Roots: append([]Root(nil), roots...)}, errors.New("walk permission denied")
	}

	roots := []Root{{ID: "root", Path: rootPath}}
	snap, err := catalog.Observe(t.Context(), "project", roots)
	if err == nil || errors.Is(err, ErrRefreshUnresolved) {
		t.Fatalf("failed Observe error = %v, want non-unresolved walk error", err)
	}
	if snap.State != StateFailed || snap.Error != "walk permission denied" || len(snap.Roots) != 1 || snap.Roots[0].ID != "root" {
		t.Fatalf("failed Observe snapshot = {state:%q error:%q roots:%v}, want StateFailed with root", snap.State, snap.Error, snap.Roots)
	}
}

func TestObserveMultiRootUnresolvedPreservesValidPeers(t *testing.T) {
	t.Parallel()
	rootAPath := t.TempDir()
	rootBPath := t.TempDir()
	rootCPath := t.TempDir()
	catalog := newSettlementTestCatalog()
	var aBuilds, bBuilds atomic.Int32
	catalog.build = func(_ context.Context, roots []Root, _ walkPolicy) (Snapshot, error) {
		switch roots[0].ID {
		case "rootA":
			if aBuilds.Add(1) == 1 {
				return Snapshot{State: StateReady, Roots: append([]Root(nil), roots...), Entries: []Entry{{RootID: "rootA", Path: "a1.go"}}}, nil
			}
			return Snapshot{State: StateReady, Roots: append([]Root(nil), roots...), Entries: []Entry{{RootID: "rootA", Path: "a2.go"}}}, nil
		case "rootB":
			if bBuilds.Add(1) == 1 {
				return Snapshot{State: StateReady, Roots: append([]Root(nil), roots...), Entries: []Entry{{RootID: "rootB", Path: "b1.go"}}}, nil
			}
			return Snapshot{}, backgroundwork.ErrSuperseded
		default:
			return Snapshot{}, backgroundwork.ErrSuperseded
		}
	}

	rootA := Root{ID: "rootA", Path: rootAPath}
	rootB := Root{ID: "rootB", Path: rootBPath}
	rootC := Root{ID: "rootC", Path: rootCPath}
	_, err := catalog.Snapshot(t.Context(), "project", []Root{rootA, rootB})
	testutil.FailErr(t, "build initial multi-root generation", err)
	catalog.InvalidateRoot(rootAPath)
	catalog.InvalidateRoot(rootBPath)

	_, err = catalog.Observe(t.Context(), "project", []Root{rootA, rootB})
	if !errors.Is(err, ErrRefreshUnresolved) || !errors.Is(err, backgroundwork.ErrSuperseded) {
		t.Fatalf("multi-root Observe exhausted error = %v, want ErrRefreshUnresolved wrapping ErrSuperseded", err)
	}

	served, current, err := catalog.ObserveWithin(t.Context(), "project", []Root{rootA, rootB}, time.Hour)
	if err != nil {
		testutil.FailErr(t, "multi-root ObserveWithin with prior complete generations", err)
	}
	if current {
		t.Fatal("multi-root ObserveWithin reported current=true when rootB was unresolved")
	}
	if served.State != StateReady || len(served.Entries) != 2 {
		t.Fatalf("multi-root ObserveWithin = {state:%s entries:%v}, want StateReady with 2 entries", served.State, served.Entries)
	}
	paths := map[string]bool{}
	for _, e := range served.Entries {
		paths[e.Path] = true
	}
	if !paths["a2.go"] || !paths["b1.go"] {
		t.Fatalf("multi-root ObserveWithin paths = %v, want a2.go and b1.go", paths)
	}

	obsMixed, err := catalog.Observe(t.Context(), "project", []Root{rootA, rootC})
	if !errors.Is(err, ErrRefreshUnresolved) || !errors.Is(err, backgroundwork.ErrSuperseded) {
		t.Fatalf("multi-root Observe with cold rootC error = %v, want ErrRefreshUnresolved wrapping ErrSuperseded", err)
	}
	if obsMixed.State != StateWarming {
		t.Fatalf("multi-root Observe with cold rootC state = %q, want %q", obsMixed.State, StateWarming)
	}
	if len(obsMixed.Entries) != 1 || obsMixed.Entries[0].RootID != "rootA" || obsMixed.Entries[0].Path != "a2.go" {
		t.Fatalf("multi-root Observe with cold rootC entries = %v, want valid peer rootA [a2.go]", obsMixed.Entries)
	}
	if _, ok := obsMixed.Epochs["rootA"]; !ok {
		t.Fatalf("multi-root Observe with cold rootC missing rootA epoch: %v", obsMixed.Epochs)
	}
	if _, ok := obsMixed.Epochs["rootC"]; ok {
		t.Fatalf("multi-root Observe with cold rootC unexpectedly pinned rootC epoch: %v", obsMixed.Epochs)
	}

	withinMixed, current, err := catalog.ObserveWithin(t.Context(), "project", []Root{rootA, rootC}, time.Hour)
	if current {
		t.Fatal("multi-root ObserveWithin with cold rootC reported current=true")
	}
	if !errors.Is(err, ErrRefreshUnresolved) || !errors.Is(err, backgroundwork.ErrSuperseded) {
		t.Fatalf("multi-root ObserveWithin with cold rootC error = %v, want ErrRefreshUnresolved wrapping ErrSuperseded", err)
	}
	if withinMixed.State != StateWarming {
		t.Fatalf("multi-root ObserveWithin with cold rootC state = %q, want %q", withinMixed.State, StateWarming)
	}
	if len(withinMixed.Entries) != 1 || withinMixed.Entries[0].RootID != "rootA" || withinMixed.Entries[0].Path != "a2.go" {
		t.Fatalf("multi-root ObserveWithin with cold rootC entries = %v, want valid peer rootA [a2.go]", withinMixed.Entries)
	}
	if _, ok := withinMixed.Epochs["rootA"]; !ok {
		t.Fatalf("multi-root ObserveWithin with cold rootC missing rootA epoch: %v", withinMixed.Epochs)
	}
	if _, ok := withinMixed.Epochs["rootC"]; ok {
		t.Fatalf("multi-root ObserveWithin with cold rootC unexpectedly pinned rootC epoch: %v", withinMixed.Epochs)
	}
}
