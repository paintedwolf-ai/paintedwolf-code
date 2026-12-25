package history

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestRunnerSingleFlight(t *testing.T) {
	r := NewRunner()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var runs atomic.Int32
	start := make(chan struct{})
	r.Trigger(ctx, "s1", func(context.Context) {
		<-start
		runs.Add(1)
	})
	r.Trigger(ctx, "s1", func(context.Context) {
		runs.Add(1)
	})
	close(start)
	waitForBaseline(t, r)
	if got := runs.Load(); got != 2 {
		t.Fatalf("runs = %d want 2 (initial + coalesced re-run)", got)
	}
}

func TestRunnerSurvivesCallerCancel(t *testing.T) {
	r := NewRunner()
	ctx, cancel := context.WithCancel(context.Background())
	canceled := make(chan struct{})
	done := make(chan struct{})
	r.Trigger(ctx, "s1", func(bg context.Context) {
		defer close(done)
		// The pass inspects its context only after the caller's has ended.
		<-canceled
		if bg.Err() != nil {
			t.Errorf("background ctx canceled: %v", bg.Err())
		}
	})
	cancel()
	close(canceled)
	testutil.AwaitClosed(t, "the background pass finishes", done)
	waitForBaseline(t, r)
}

func TestRunnerCancelSessionJoinsWorkAndDropsPending(t *testing.T) {
	r := NewRunner()
	started := make(chan struct{})
	finished := make(chan struct{})
	var runs atomic.Int32
	r.Trigger(context.Background(), "s1", func(ctx context.Context) {
		runs.Add(1)
		close(started)
		<-ctx.Done()
		close(finished)
	})
	<-started
	r.Trigger(context.Background(), "s1", func(context.Context) {
		runs.Add(1)
	})
	r.CancelSession("s1")
	select {
	case <-finished:
	default:
		t.Fatal("CancelSession returned before the pass finished")
	}
	if got := runs.Load(); got != 1 {
		t.Fatalf("runs = %d want 1; pending pass must be dropped", got)
	}
}

func TestCompactionExecutionSerializesManualAndBackground(t *testing.T) {
	r := NewRunner()
	entered := make(chan struct{})
	release := make(chan struct{})
	manualDone := make(chan error, 1)
	go func() {
		manualDone <- r.Execute(t.Context(), "session", func(context.Context) error {
			close(entered)
			<-release
			return nil
		})
	}()
	<-entered
	backgroundDone := make(chan struct{})
	r.Trigger(t.Context(), "session", func(ctx context.Context) {
		err := r.Execute(ctx, "session", func(context.Context) error {
			select {
			case <-release:
			default:
				t.Error("background overlapped manual compaction")
			}
			close(backgroundDone)
			return nil
		})
		if err != nil {
			t.Errorf("background execution: %v", err)
		}
	})
	close(release)
	if err := <-manualDone; err != nil {
		t.Fatalf("manual execution: %v", err)
	}
	waitForBaseline(t, r)
	select {
	case <-backgroundDone:
	default:
		t.Fatal("background execution lost")
	}
}

func TestCompactionExecutionCancellationJoinsManual(t *testing.T) {
	r := NewRunner()
	entered := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- r.Execute(t.Context(), "session", func(ctx context.Context) error {
			close(entered)
			<-ctx.Done()
			return ctx.Err()
		})
	}()
	<-entered
	r.CancelSession("session")
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("manual cancellation: %v", err)
	}
	if err := r.Execute(t.Context(), "session", func(context.Context) error { return nil }); err != nil {
		t.Fatalf("execute after cancellation: %v", err)
	}
	waitForBaseline(t, r)
}

func TestCompactionRunnerStopCancelsAndSealsAllPasses(t *testing.T) {
	r := NewRunner()
	entered := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- r.Execute(t.Context(), "manual", func(ctx context.Context) error {
			close(entered)
			<-ctx.Done()
			return ctx.Err()
		})
	}()
	<-entered
	background := make(chan struct{})
	r.Trigger(t.Context(), "background", func(ctx context.Context) {
		close(background)
		<-ctx.Done()
	})
	<-background
	r.Stop()
	if err := r.WaitContext(t.Context()); err != nil {
		t.Fatalf("drain stopped passes: %v", err)
	}
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("manual cancellation: %v", err)
	}
	r.Trigger(t.Context(), "later", func(context.Context) { t.Error("background admitted after stop") })
	if err := r.Execute(t.Context(), "later", func(context.Context) error { t.Error("manual admitted after stop"); return nil }); !errors.Is(err, context.Canceled) {
		t.Fatalf("admit after stop: %v", err)
	}
}

func TestRunnerWaitContextDrainsQueuedSynthesisReplacementAndRescheduledWork(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := NewRunner()
		firstRelease := make(chan struct{})
		nextRelease := make(chan struct{})
		followupRelease := make(chan struct{})
		secondSynthRelease := make(chan struct{})
		var completed atomic.Int32

		if !r.Synthesis.Start(t.Context(), "s1", func(context.Context) {
			<-firstRelease
			completed.Add(1)
		}) {
			t.Fatal("initial synthesis declined")
		}
		synctest.Wait()
		r.Synthesis.StartLatest(t.Context(), "s1", func(ctx context.Context) {
			<-nextRelease
			r.Trigger(ctx, "s1", func(bg context.Context) {
				<-followupRelease
				r.Synthesis.StartLatest(bg, "s1", func(context.Context) {
					<-secondSynthRelease
					completed.Add(1)
				})
				completed.Add(1)
			})
			completed.Add(1)
		})

		// Baseline Wait must not block on optional synthesis latency.
		waitForBaseline(t, r)

		drained := make(chan error, 1)
		go func() { drained <- r.WaitContext(t.Context()) }()
		synctest.Wait()
		select {
		case err := <-drained:
			t.Fatalf("WaitContext returned before initial synthesis finished: %v", err)
		default:
		}

		close(firstRelease)
		synctest.Wait()
		select {
		case err := <-drained:
			t.Fatalf("WaitContext returned before queued replacement finished: %v", err)
		default:
		}

		close(nextRelease)
		synctest.Wait()
		select {
		case err := <-drained:
			t.Fatalf("WaitContext returned before rescheduled compaction finished: %v", err)
		default:
		}

		close(followupRelease)
		synctest.Wait()
		select {
		case err := <-drained:
			t.Fatalf("WaitContext returned before follow-up synthesis finished: %v", err)
		default:
		}

		close(secondSynthRelease)
		synctest.Wait()
		testutil.FailErr(t, "drain compaction and synthesis", <-drained)
		if got := completed.Load(); got != 4 {
			t.Fatalf("completed stages = %d, want 4", got)
		}
	})
}

func TestRunnerWaitContextHonorsCancellationDuringRescheduledWork(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := NewRunner()
		synthRelease := make(chan struct{})
		followupRelease := make(chan struct{})

		if !r.Synthesis.Start(t.Context(), "s1", func(ctx context.Context) {
			<-synthRelease
			r.Trigger(ctx, "s1", func(context.Context) {
				<-followupRelease
			})
		}) {
			t.Fatal("synthesis declined")
		}
		synctest.Wait()

		waitCtx, cancel := context.WithCancel(t.Context())
		drained := make(chan error, 1)
		go func() { drained <- r.WaitContext(waitCtx) }()
		synctest.Wait()

		close(synthRelease)
		synctest.Wait()
		select {
		case err := <-drained:
			t.Fatalf("WaitContext returned before cancellation: %v", err)
		default:
		}

		cancel()
		synctest.Wait()
		if err := <-drained; !errors.Is(err, context.Canceled) {
			t.Fatalf("WaitContext after cancel = %v, want context.Canceled", err)
		}
		close(followupRelease)
		waitForBaseline(t, r)
	})
}
