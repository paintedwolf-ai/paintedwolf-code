package pythonruntime

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lycaon/lycaon/internal/policycode"
)

// A guest call that reaches the host after the run's context ended stops the
// run as cancelled, never as a refused effect.
func TestNativeHostCallAfterContextEndsLatchesCancellation(t *testing.T) {
	expired, cancelExpired := context.WithDeadline(context.Background(), time.Unix(0, 0))
	defer cancelExpired()
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	spent, end := context.WithCancelCause(context.Background())
	end(context.DeadlineExceeded)
	for name, tc := range map[string]struct {
		ctx    context.Context
		reason string
	}{
		"deadline": {ctx: expired, reason: "execution timed out"},
		"run time": {ctx: spent, reason: "execution timed out"},
		"canceled": {ctx: canceled, reason: "execution canceled"},
	} {
		t.Run(name, func(t *testing.T) {
			latch := NewStopLatch(nil)
			host := newNativeWASIHost(tc.ctx, nil, nil, nil, nil, nil, nil, nil, latch, nil, nil)
			if action, _ := host.dispatch(nil, wasiOpClockTimeGet, nil); action != wasiActionHostStop {
				t.Fatalf("action = %d, want a host stop", action)
			}
			stop := latch.Stop()
			if stop == nil || stop.Code != policycode.PythonCancelled || stop.Reason != tc.reason {
				t.Fatalf("stop = %+v, want %s (%s)", stop, policycode.PythonCancelled, tc.reason)
			}
		})
	}
}

func TestWaitGuestSleepReportsTimeoutAndCancelReasons(t *testing.T) {
	t.Run("before sleep", func(t *testing.T) {
		expired, cancelExpired := context.WithDeadline(context.Background(), time.Unix(0, 0))
		defer cancelExpired()
		canceled, cancel := context.WithCancel(context.Background())
		cancel()
		spent, end := context.WithCancelCause(context.Background())
		end(context.DeadlineExceeded)
		for name, tc := range map[string]struct {
			ctx    context.Context
			reason string
		}{
			"deadline": {ctx: expired, reason: "execution timed out"},
			"run time": {ctx: spent, reason: "execution timed out"},
			"canceled": {ctx: canceled, reason: "execution canceled"},
		} {
			t.Run(name, func(t *testing.T) {
				latch := NewStopLatch(nil)
				waitGuestSleep(tc.ctx, latch, time.Second)
				stop := latch.Stop()
				if stop == nil || stop.Code != policycode.PythonCancelled || stop.Reason != tc.reason {
					t.Fatalf("stop = %+v, want %s (%s)", stop, policycode.PythonCancelled, tc.reason)
				}
			})
		}
	})

	t.Run("during sleep", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			end    func(context.CancelCauseFunc)
			reason string
		}{
			{name: "run time", end: func(cancel context.CancelCauseFunc) { cancel(context.DeadlineExceeded) }, reason: "execution timed out"},
			{name: "canceled", end: func(cancel context.CancelCauseFunc) { cancel(context.Canceled) }, reason: "execution canceled"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					ctx, cancel := context.WithCancelCause(context.Background())
					defer cancel(nil)
					latch := NewStopLatch(nil)
					done := make(chan struct{})
					go func() {
						defer close(done)
						waitGuestSleep(ctx, latch, 5*time.Second)
					}()
					synctest.Wait()
					tc.end(cancel)
					<-done
					stop := latch.Stop()
					if stop == nil || stop.Code != policycode.PythonCancelled || stop.Reason != tc.reason {
						t.Fatalf("stop = %+v, want %s (%s)", stop, policycode.PythonCancelled, tc.reason)
					}
				})
			})
		}
	})
}
