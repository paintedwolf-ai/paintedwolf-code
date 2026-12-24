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

		if got := attempts.Load(); got < maxRootBuildAttempts || got > maxRootBuildAttempts+1 {
			t.Fatalf("cold Observe exhausted attempts = %d, want %d..%d", got, maxRootBuildAttempts, maxRootBuildAttempts+1)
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

	served, err := catalog.Observe(t.Context(), "project", []Root{rootA, rootB})
	if !errors.Is(err, ErrRefreshUnresolved) || !errors.Is(err, backgroundwork.ErrSuperseded) {
		t.Fatalf("multi-root Observe exhausted error = %v, want ErrRefreshUnresolved wrapping ErrSuperseded", err)
	}

	if served.State != StateReady || len(served.Entries) != 2 {
		t.Fatalf("multi-root Observe = {state:%s entries:%v}, want StateReady with 2 entries", served.State, served.Entries)
	}
	paths := map[string]bool{}
	for _, e := range served.Entries {
		paths[e.Path] = true
	}
	if !paths["a2.go"] || !paths["b1.go"] {
		t.Fatalf("multi-root Observe paths = %v, want a2.go and b1.go", paths)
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
}
