package loopwake

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestStopSleepTimersDisarmsArmedWaits(t *testing.T) {
	loop := NewLoopEngine()
	fired := make(chan struct{})
	st := loop.Waits.sleep.state("session-1")
	st.mu.Lock()
	st.timer = time.AfterFunc(time.Hour, func() { close(fired) })
	generation := st.timerGeneration
	st.mu.Unlock()

	loop.Waits.StopSleepTimers()

	st.mu.Lock()
	defer st.mu.Unlock()
	if st.timer != nil {
		t.Fatal("wait timer is still armed after shutdown")
	}
	if st.timerGeneration == generation {
		t.Fatal("shutdown left the timer generation unchanged, so a firing timer would still act")
	}
	var stopped *Waits
	stopped.StopSleepTimers()
}

func TestStopSleepTimersSealsRearming(t *testing.T) {
	loop := NewLoopEngine()
	waits := loop.Waits
	waits.EnterSleep(t.Context(), "session-1", time.Now().Add(time.Hour), "fixture", []WaitTrigger{WaitTriggerTimer}, nil, SleepMoverHost, SleepHoldExplicitWait)
	waits.StopSleepTimers()
	waits.EnterSleep(t.Context(), "session-2", time.Now().Add(time.Hour), "fixture", []WaitTrigger{WaitTriggerTimer}, nil, SleepMoverHost, SleepHoldExplicitWait)
	if _, armed := waits.sleep.Load("session-2"); armed {
		t.Fatal("shutdown admitted another wait")
	}
	if err := waits.WaitSleepTimers(t.Context()); err != nil {
		t.Fatalf("drain waits: %v", err)
	}
	waits.StopSleepTimers()
}

func TestStopSleepTimersCancelsAndDrainsFiringCallback(t *testing.T) {
	waits := NewLoopEngine().Waits
	entered, released, cancelled := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var (
		publications atomic.Int32
		mu           sync.Mutex
		leases       []WaitLease
	)
	waits.setDeps(WaitsDeps{PublishWaitLease: func(ctx context.Context, _ string, lease WaitLease) {
		mu.Lock()
		leases = append(leases, lease)
		mu.Unlock()
		if publications.Add(1) != 2 {
			return
		}
		close(entered)
		<-ctx.Done()
		close(cancelled)
		<-released
	}})
	waits.EnterSleep(t.Context(), "session-1", time.Now().Add(time.Millisecond), "fixture", []WaitTrigger{WaitTriggerTimer}, nil, SleepMoverHost, SleepHoldExplicitWait)
	testutil.AwaitClosed(t, "timer delivery callback entered", entered)
	waits.StopSleepTimers()
	testutil.AwaitClosed(t, "shutdown cancelled firing delivery", cancelled)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := waits.WaitSleepTimers(ctx); err == nil {
		t.Fatal("shutdown finished while callback still owns the host")
	}
	close(released)
	if err := waits.WaitSleepTimers(t.Context()); err != nil {
		t.Fatalf("drain callback: %v", err)
	}
	waits.EnterSleep(t.Context(), "session-2", time.Now().Add(time.Millisecond), "fixture", []WaitTrigger{WaitTriggerTimer}, nil, SleepMoverHost, SleepHoldExplicitWait)
	if publications.Load() != 2 {
		t.Fatal("stopped wait published another lease")
	}
	mu.Lock()
	gotLeases := append([]WaitLease(nil), leases...)
	mu.Unlock()
	if len(gotLeases) != 2 || !gotLeases[0].Active || gotLeases[1].Active || gotLeases[0].ActivityID == "" || gotLeases[0].ActivityID != gotLeases[1].ActivityID {
		t.Fatalf("expected opening then expiry for the same activity, got %+v", gotLeases)
	}
}
