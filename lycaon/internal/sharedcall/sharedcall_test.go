package sharedcall

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
)

func TestWorkEndsWithItsLastCallerAndNoEarlier(t *testing.T) {
	for _, order := range [][]int{{0, 1, 2}, {0, 2, 1}, {1, 0, 2}, {1, 2, 0}, {2, 0, 1}, {2, 1, 0}} {
		for left := 0; left <= len(order); left++ {
			synctest.Test(t, func(t *testing.T) {
				finish := make(chan struct{})
				ended := false
				work := func(ctx context.Context) (int, error) {
					defer func() { ended = true }()
					select {
					case <-finish:
						return 7, nil
					case <-ctx.Done():
						return 0, ctx.Err()
					}
				}
				type outcome struct {
					value int
					err   error
				}
				cancels := make([]context.CancelFunc, len(order))
				results := make([]chan outcome, len(order))
				var shared *Call[int]
				for i := range order {
					ctx, cancel := context.WithCancel(t.Context())
					t.Cleanup(cancel)
					cancels[i], results[i] = cancel, make(chan outcome, 1)
					if i == 0 {
						shared = Start(ctx, work)
					} else if !shared.Join() {
						t.Fatal("running work refused a caller")
					}
					go func() {
						value, err := shared.Wait(ctx)
						results[i] <- outcome{value, err}
					}()
				}
				synctest.Wait()
				for _, caller := range order[:left] {
					cancels[caller]()
					if got := <-results[caller]; !errors.Is(got.err, context.Canceled) {
						t.Fatalf("caller %d left with %v", caller, got.err)
					}
				}
				synctest.Wait()
				if all := left == len(order); ended != all || shared.Join() == all {
					t.Fatalf("after %d of %d callers left in order %v: ended %v", left, len(order), order, ended)
				}
				close(finish)
				for _, caller := range order[left:] {
					if got := <-results[caller]; got.err != nil || got.value != 7 {
						t.Fatalf("remaining caller %d got %+v", caller, got)
					}
				}
				synctest.Wait()
			})
		}
	}
}

func TestLastCallerWaitBlocksUntilCleanupCompletes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cleanupStarted := make(chan struct{})
		releaseCleanup := make(chan struct{})
		cleanupDone := false

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		shared := Start(ctx, func(workCtx context.Context) (int, error) {
			<-workCtx.Done()
			close(cleanupStarted)
			<-releaseCleanup
			cleanupDone = true
			return 0, workCtx.Err()
		})

		waitDone := make(chan error, 1)
		go func() {
			_, err := shared.Wait(ctx)
			waitDone <- err
		}()
		synctest.Wait()

		cancel()
		<-cleanupStarted
		synctest.Wait()

		select {
		case err := <-waitDone:
			close(releaseCleanup)
			t.Fatalf("last caller Wait returned %v while work cleanup was still running", err)
		default:
		}
		if cleanupDone {
			t.Fatal("cleanup finished before release")
		}
		if shared.Join() {
			t.Fatal("canceled work admitted a late caller during cleanup")
		}

		close(releaseCleanup)
		if err := <-waitDone; !errors.Is(err, context.Canceled) {
			t.Fatalf("last caller Wait err = %v, want context.Canceled", err)
		}
		if !cleanupDone {
			t.Fatal("last caller Wait returned before cleanup completed")
		}
	})
}

func TestPanicReachesEveryCallerAsAnError(t *testing.T) {
	shared := Start(t.Context(), func(context.Context) (int, error) { panic("work") })
	if !shared.Join() {
		t.Fatal("work refused a caller")
	}
	for range 2 {
		if _, err := shared.Wait(t.Context()); !errors.Is(err, ErrPanicked) {
			t.Fatalf("err = %v, want ErrPanicked", err)
		}
	}
}
