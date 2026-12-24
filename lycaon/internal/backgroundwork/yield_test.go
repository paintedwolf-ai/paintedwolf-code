package backgroundwork

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/lycaon/lycaon/internal/testutil"
)

type yieldSteps struct {
	admitted atomic.Int64
	done     chan error
}

func startYields(ctx context.Context, b *Broker, n int) *yieldSteps {
	s := &yieldSteps{done: make(chan error, n)}
	for range n {
		go func() {
			err := b.Yield(ctx, ResourceCPU)
			if err == nil {
				s.admitted.Add(1)
			}
			s.done <- err
		}()
	}
	return s
}

func TestYieldAdmitsProactiveStepsOnlyWithoutForegroundOrWithinShare(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := New(nil)
		testutil.FailErr(t, "idle yield", b.Yield(t.Context(), ResourceCPU))

		held := b.Foreground(ResourceCPU)
		steps := startYields(t.Context(), b, 3)
		synctest.Wait()
		if got := steps.admitted.Load(); got != 0 {
			t.Fatalf("%d proactive steps started while foreground work was pending, want 0", got)
		}

		for completed := 1; completed <= 2*ProactiveShare; completed++ {
			b.Foreground(ResourceCPU)()
			synctest.Wait()
			if got, want := steps.admitted.Load(), int64(completed/ProactiveShare); got != want {
				t.Fatalf("after %d foreground completions %d proactive steps started, want %d", completed, got, want)
			}
		}

		held()
		for range 3 {
			testutil.FailErr(t, "yield after foreground drained", <-steps.done)
		}
		if got := steps.admitted.Load(); got != 3 {
			t.Fatalf("%d proactive steps started after foreground drained, want 3", got)
		}
	})
}

func TestYieldBanksAtMostOneShareWithoutWaiters(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := New(nil)
		held := b.Foreground(ResourceCPU)
		for range 3 * ProactiveShare {
			b.Foreground(ResourceCPU)()
		}
		testutil.FailErr(t, "banked share", b.Yield(t.Context(), ResourceCPU))
		steps := startYields(t.Context(), b, 1)
		synctest.Wait()
		if got := steps.admitted.Load(); got != 0 {
			t.Fatalf("banked completions admitted %d extra proactive steps, want 0", got)
		}
		held()
		testutil.FailErr(t, "yield after drain", <-steps.done)

		// Draining ends the busy period, so its completions bank nothing.
		held = b.Foreground(ResourceCPU)
		defer held()
		steps = startYields(t.Context(), b, 1)
		synctest.Wait()
		if got := steps.admitted.Load(); got != 0 {
			t.Fatalf("a new busy period inherited %d proactive steps, want 0", got)
		}
		for range ProactiveShare {
			b.Foreground(ResourceCPU)()
		}
		testutil.FailErr(t, "earned share", <-steps.done)
	})
}

func TestYieldCancellationLeavesTheQueueAndKeepsShareOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := New(nil)
		held := b.Foreground(ResourceCPU)
		defer held()
		cancelled, cancel := context.WithCancel(t.Context())
		first := startYields(cancelled, b, 1)
		synctest.Wait()
		second := startYields(t.Context(), b, 1)
		synctest.Wait()
		cancel()
		if err := <-first.done; !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled yield returned %v, want context.Canceled", err)
		}
		for range ProactiveShare {
			b.Foreground(ResourceCPU)()
		}
		testutil.FailErr(t, "next waiter takes the share", <-second.done)
		if first.admitted.Load() != 0 || second.admitted.Load() != 1 {
			t.Fatalf("admitted cancelled=%d next=%d, want 0 and 1", first.admitted.Load(), second.admitted.Load())
		}
	})
}
