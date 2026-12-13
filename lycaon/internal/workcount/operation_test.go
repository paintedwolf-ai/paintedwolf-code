package workcount

import (
	"context"
	"sync"
	"testing"
	"time"
)

// Waits and polls count under the operation labelling the context; shared
// work detached from it, and work under no operation, count as background.
func TestWaitsAndPollsCountUnderTheirOperation(t *testing.T) {
	ctx := Operation(context.Background(), "operation-label-test")
	if got := OperationOf(ctx); got != "operation-label-test" {
		t.Fatalf("labelled context names %q", got)
	}
	if got := OperationOf(Detached(ctx)); got != Background {
		t.Fatalf("detached context names %q, want %q", got, Background)
	}
	if got := OperationOf(context.Background()); got != Background {
		t.Fatalf("unlabelled context names %q, want %q", got, Background)
	}
	labelled, detached := blockingWaits.Count("operation-label-test.lease"), blockingWaits.Count(Background+".lease")
	before := Sequence()
	Waited(ctx, WaitLease)
	Waited(Detached(ctx), WaitLease)
	if blockingWaits.Count("operation-label-test.lease")-labelled != 1 || blockingWaits.Count(Background+".lease")-detached != 1 {
		t.Fatal("a labelled and a detached lease wait were not counted under their operations")
	}
	if got := Sequence() - before; got != 2 {
		t.Fatalf("two waits advanced the sequence by %d", got)
	}
	Polled(ctx, "sleeping-loop")
	if got := pollIterations.Count("operation-label-test.sleeping-loop"); got != 1 {
		t.Fatalf("one sleeping recheck counted %d", got)
	}
}

// heldLock is a lock another holder keeps: every try fails.
type heldLock struct{ blocked int }

func (l *heldLock) TryLock() bool  { return false }
func (l *heldLock) Lock()          { l.blocked++ }
func (l *heldLock) TryRLock() bool { return false }
func (l *heldLock) RLock()         { l.blocked++ }

// Only a lock another holder kept busy counts as a wait.
func TestCountedLocksCountOnlyContention(t *testing.T) {
	ctx := Operation(context.Background(), "lock-contention-test")
	key := "lock-contention-test." + string(WaitLock)
	var mu sync.Mutex
	LockCounted(ctx, &mu)
	mu.Unlock()
	var rw sync.RWMutex
	RLockCounted(ctx, &rw)
	rw.RUnlock()
	if got := blockingWaits.Count(key); got != 0 {
		t.Fatalf("free locks counted %d waits", got)
	}
	held := &heldLock{}
	LockCounted(ctx, held)
	RLockCounted(ctx, held)
	if got := blockingWaits.Count(key); got != 2 || held.blocked != 2 {
		t.Fatalf("two contended locks counted %d waits and blocked %d times, want 2", got, held.blocked)
	}
}

// A poll wake is a periodic wake that also counts as work of its operation.
func TestPollWakesCountAsOperationWork(t *testing.T) {
	poll := StartPoll(Operation(context.Background(), "poll-wake-test"), "poll-wake-loop", 10*time.Millisecond)
	defer poll.Stop()
	wakes, before := periodicWakes.Count("poll-wake-loop"), Sequence()
	poll.Wake()
	if got := pollIterations.Count("poll-wake-test.poll-wake-loop"); got != 1 {
		t.Fatalf("one poll wake counted %d iterations", got)
	}
	if periodicWakes.Count("poll-wake-loop")-wakes != 1 {
		t.Fatal("a poll wake was not counted as a wake of its loop")
	}
	if Sequence() == before {
		t.Fatal("a poll wake did not advance the sequence")
	}
}

// Declarations keep the largest bound per operation and kind.
func TestDeclaredWaitsKeepTheLargestBound(t *testing.T) {
	DeclareWait("declared-wait-test", WaitWatcherSettle, 1)
	DeclareWait("declared-wait-test", WaitWatcherSettle, 2)
	DeclareWait("declared-wait-test", WaitWatcherSettle, 1)
	if got := DeclaredWaits()["declared-wait-test.watcher_settle"]; got != 2 {
		t.Fatalf("declared bound %d, want 2", got)
	}
}
