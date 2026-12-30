package sourcecatalog

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Refreshing promises a newer generation. A pass that has published its last
// generation is still running, but nothing newer is coming unless its epoch
// asked for another pass.
func TestRefreshingMeansANewerGenerationIsPending(t *testing.T) {
	root := Root{ID: "r", Path: t.TempDir()}
	pass := func() *storeCore {
		core := &storeCore{root: root, building: true}
		core.status = TreeStatus{State: StateWarming}
		return core
	}
	published := TreeStatus{State: StateReady, Revision: 1, Complete: true}

	running := pass()
	if !running.refreshingLocked() {
		t.Fatal("a pass that has not published its last generation is refreshing")
	}

	settled := pass()
	settled.publishFinalLocked(published, repochange.CurrentEpoch(root.Path))
	if settled.refreshingLocked() {
		t.Fatal("the pass's own final generation reported a newer one behind it")
	}

	overtaken := pass()
	epoch := repochange.CurrentEpoch(root.Path)
	repochangetest.Touch(t, root.Path)
	overtaken.publishFinalLocked(published, epoch)
	if !overtaken.refreshingLocked() {
		t.Fatal("a write that overtook the pass must ask for a newer generation")
	}

	changed := pass()
	changed.publishFinalLocked(published, repochange.CurrentEpoch(root.Path))
	changed.recordChanges([]string{"a.go"})
	if !changed.refreshingLocked() {
		t.Fatal("a change after publication must ask for a newer generation")
	}
}

// tailStore publishes each pass's final generation, then holds the pass in its
// tail (the index WAL checkpoint) until the test releases it.
type tailStore struct {
	storeCore
	passes      chan repochange.Epoch
	tail        chan struct{}
	releaseTail func()
}

func newTailStore(t *testing.T) *tailStore {
	t.Helper()
	s := &tailStore{passes: make(chan repochange.Epoch, 4), tail: make(chan struct{})}
	s.releaseTail = sync.OnceFunc(func() { close(s.tail) })
	s.root = Root{ID: "r", Path: t.TempDir()}
	s.status = TreeStatus{State: StateReady, Revision: 1, Complete: true}
	t.Cleanup(func() {
		s.releaseTail()
		if done := s.passDone(); done != nil {
			<-done
		}
	})
	return s
}

func (s *tailStore) schema() string                           { return "" }
func (s *tailStore) workKey() string                          { return "tail" }
func (s *tailStore) scopeChanges(c []string) ([]string, bool) { return c, true }
func (s *tailStore) contentBuilds() []*contentBuild           { return nil }
func (s *tailStore) partial() bool                            { return false }

func (s *tailStore) reconcile(_ context.Context, epoch repochange.Epoch) error {
	s.takeWork(repochange.Epoch{})
	s.mu.Lock()
	s.publishFinalLocked(TreeStatus{State: StateReady, Revision: s.status.Revision + 1, Complete: true, ValidatedAt: time.Now()}, epoch)
	s.mu.Unlock()
	s.passes <- epoch
	<-s.tail
	return nil
}

func (s *tailStore) passDone() chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.done
}

// startTailPass starts a pass and returns once it has published its final
// generation and entered its tail.
func startTailPass(t *testing.T, s *tailStore) repochange.Epoch {
	t.Helper()
	s.full = true
	if _, err := openStore(t.Context(), s, 0, &TreeStores{}); err != nil {
		t.Fatalf("open store: %v", err)
	}
	return <-s.passes
}

// finishTail releases the tail and waits for reconciliation to end.
func finishTail(t *testing.T, s *tailStore) {
	t.Helper()
	s.releaseTail()
	select {
	case <-s.passDone():
	case <-t.Context().Done():
		t.Fatal("reconciliation did not end")
	}
}

// A write that lands after a pass settled, while the pass still runs its tail,
// is newer than the published generation: a read reports it as refreshing and
// the running pass builds it before it exits.
func TestWriteDuringSettledPassTailRequestsNewerGeneration(t *testing.T) {
	s := newTailStore(t)
	first := startTailPass(t, s)

	repochangetest.Touch(t, s.root.Path)
	status, err := openStore(t.Context(), s, 0, &TreeStores{})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	if !status.Refreshing {
		t.Fatalf("status after write = %+v, want refreshing behind the settled generation", status)
	}

	finishTail(t, s)
	if len(s.passes) != 1 {
		t.Fatalf("the write reached %d passes, want 1", len(s.passes))
	}
	if second := <-s.passes; second.Value <= first.Value || !repochange.EpochCurrent(s.root.Path, second) {
		t.Fatalf("second pass observed epoch %d after first %d, want the current epoch", second.Value, first.Value)
	}
	status, err = openStore(t.Context(), s, 0, &TreeStores{})
	if err != nil || status.Refreshing || status.Revision != 3 {
		t.Fatalf("status after second pass = %+v, %v; want revision 3 settled", status, err)
	}
}

// A change the index does not represent, delivered while a settled pass runs its
// tail, leaves the published generation current: no second pass follows.
func TestUnrepresentedChangeDuringSettledPassTailKeepsGeneration(t *testing.T) {
	s := newTailStore(t)
	c := &Catalog{Trees: &TreeStores{trees: map[string]projectionStore{"tail": s}}}
	startTailPass(t, s)

	repochangetest.Touch(t, s.root.Path)
	c.Trees.adoptTreeEpoch(s.root.Path)
	status, err := openStore(t.Context(), s, 0, &TreeStores{})
	if err != nil || status.Refreshing {
		t.Fatalf("status after unrepresented change = %+v, %v; want the settled generation current", status, err)
	}
	finishTail(t, s)
	if len(s.passes) != 0 {
		t.Fatalf("an unrepresented change started %d more passes", len(s.passes))
	}
	status, err = openStore(t.Context(), s, 0, &TreeStores{})
	if err != nil || status.Refreshing {
		t.Fatalf("status after the pass ended = %+v, %v; want no pass for an unrepresented change", status, err)
	}
}

func waitDeadlineCtx(t testing.TB) context.Context {
	t.Helper()
	ctx := t.Context()
	if deadline, ok := testutil.WaitDeadline(t); ok {
		var stop context.CancelFunc
		ctx, stop = context.WithDeadline(ctx, deadline)
		t.Cleanup(stop)
	}
	return ctx
}

func awaitWaiterEntered(t testing.TB, what string, waiting <-chan struct{}, done <-chan error) {
	t.Helper()
	ctx := waitDeadlineCtx(t)
	select {
	case <-waiting:
	case err := <-done:
		t.Fatalf("%s returned early (%v) before entering wait", what, err)
	case <-ctx.Done():
		t.Fatalf("%s did not enter wait before deadline: %v", what, ctx.Err())
	}
}

func awaitErr(t testing.TB, what string, done <-chan error) error {
	t.Helper()
	ctx := waitDeadlineCtx(t)
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		t.Fatalf("%s did not finish before deadline: %v", what, ctx.Err())
		return ctx.Err()
	}
}

func startHeldFailureNotification(t testing.TB) (*TreeStores, *indexStore, func()) {
	t.Helper()
	trees := &TreeStores{trees: map[string]projectionStore{}}
	notifyEntered := make(chan struct{})
	releaseNotify := make(chan struct{})
	var notifyOnce, releaseOnce sync.Once
	unblockNotify := func() { releaseOnce.Do(func() { close(releaseNotify) }) }
	t.Cleanup(unblockNotify)
	t.Cleanup(trees.ObserveCoverage(func(change CoverageChange) {
		if change.Status.Error == "" {
			return
		}
		notifyOnce.Do(func() { close(notifyEntered) })
		<-releaseNotify
	}))

	missingRoot := Root{ID: "missing", Path: t.TempDir() + "/does-not-exist"}
	s := &indexStore{
		storeCore: storeCore{
			projectID: "p",
			root:      missingRoot,
			full:      true,
			status:    TreeStatus{State: StateWarming},
		},
		stores: trees,
	}
	trees.trees["index\x00"+rootKey("p", missingRoot)] = s
	s.mu.Lock()
	s.startRefresh(t.Context(), s, nil, repochange.CurrentEpoch(missingRoot.Path))
	done := s.done
	s.mu.Unlock()
	t.Cleanup(func() {
		unblockNotify()
		<-done
	})

	testutil.AwaitClosed(t, "failed pass entered coverage notification", notifyEntered)
	return trees, s, unblockNotify
}

func TestWaitIndexIdleObservesBuildCompletionAndCancellation(t *testing.T) {
	var nilTrees *TreeStores
	if err := nilTrees.WaitIndexIdle(t.Context()); err != nil {
		t.Fatalf("nil WaitIndexIdle = %v, want nil", err)
	}

	t.Run("waits for active pass and honors cancellation", func(t *testing.T) {
		s := newTailStore(t)
		trees := &TreeStores{trees: map[string]projectionStore{"tail": s}}
		startTailPass(t, s)

		canceled, cancel := context.WithCancel(t.Context())
		cancel()
		if err := trees.WaitIndexIdle(canceled); !errors.Is(err, context.Canceled) {
			t.Fatalf("WaitIndexIdle with canceled ctx = %v, want context.Canceled", err)
		}

		waiting := make(chan struct{})
		var waitOnce sync.Once
		idle := make(chan error, 1)
		finished := make(chan struct{})
		go func() {
			defer close(finished)
			idle <- trees.waitIndexIdle(t.Context(), func() { waitOnce.Do(func() { close(waiting) }) })
		}()
		t.Cleanup(func() {
			s.releaseTail()
			<-finished
		})
		awaitWaiterEntered(t, "WaitIndexIdle", waiting, idle)
		select {
		case err := <-idle:
			t.Fatalf("WaitIndexIdle returned (%v) while build was still active", err)
		default:
		}

		s.releaseTail()
		if err := awaitErr(t, "WaitIndexIdle after build completion", idle); err != nil {
			t.Fatalf("WaitIndexIdle after build completion = %v, want nil", err)
		}
	})

	t.Run("waits through delayed failure coverage notification", func(t *testing.T) {
		trees, _, unblockNotify := startHeldFailureNotification(t)

		waiting := make(chan struct{})
		var waitOnce sync.Once
		idle := make(chan error, 1)
		finished := make(chan struct{})
		go func() {
			defer close(finished)
			idle <- trees.waitIndexIdle(t.Context(), func() { waitOnce.Do(func() { close(waiting) }) })
		}()
		t.Cleanup(func() {
			unblockNotify()
			<-finished
		})
		awaitWaiterEntered(t, "WaitIndexIdle", waiting, idle)
		select {
		case err := <-idle:
			t.Fatalf("WaitIndexIdle returned (%v) before failure coverage notification completed", err)
		default:
		}

		unblockNotify()
		if err := awaitErr(t, "WaitIndexIdle after failure notification", idle); err != nil {
			t.Fatalf("WaitIndexIdle after failure notification = %v, want nil", err)
		}
	})

	t.Run("root retirement during delayed failure notification waits without panicking", func(t *testing.T) {
		trees, s, unblockNotify := startHeldFailureNotification(t)

		retired := make(chan error, 1)
		finished := make(chan struct{})
		go func() {
			defer close(finished)
			retired <- trees.ReleaseTreeRoot(t.Context(), s.root.Path)
		}()
		t.Cleanup(func() {
			unblockNotify()
			<-finished
		})
		testutil.WaitFor(t, "retirement removed store from map while waiting on notification", func() bool {
			trees.mu.Lock()
			defer trees.mu.Unlock()
			return len(trees.trees) == 0
		})
		select {
		case err := <-retired:
			t.Fatalf("ReleaseTreeRoot returned (%v) before failure coverage notification completed", err)
		default:
		}

		unblockNotify()
		if err := awaitErr(t, "ReleaseTreeRoot after failure notification", retired); err != nil {
			t.Fatalf("ReleaseTreeRoot after failure notification = %v, want nil", err)
		}
	})

	t.Run("drain during delayed failure notification waits without panicking", func(t *testing.T) {
		trees, s, unblockNotify := startHeldFailureNotification(t)

		drained := make(chan error, 1)
		finished := make(chan struct{})
		go func() {
			defer close(finished)
			drained <- trees.Drain(t.Context())
		}()
		t.Cleanup(func() {
			unblockNotify()
			<-finished
		})
		testutil.WaitFor(t, "Drain marked store drained while waiting on notification", func() bool {
			s.mu.Lock()
			defer s.mu.Unlock()
			return s.pins.drained
		})
		select {
		case err := <-drained:
			t.Fatalf("Drain returned (%v) before failure coverage notification completed", err)
		default:
		}

		unblockNotify()
		if err := awaitErr(t, "Drain after failure notification", drained); err != nil {
			t.Fatalf("Drain after failure notification = %v, want nil", err)
		}
	})
}
