package keylock

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestCanceledWaiterDoesNotReleaseOwnersLock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var group Group
		releaseOwner, err := group.Acquire(t.Context(), "root")
		testutil.FailErr(t, "acquire owner", err)

		// Register a real waiter while the first owner holds "root".
		waitCtx, cancelWait := context.WithCancel(t.Context())
		waitErrCh := make(chan error, 1)
		go func() {
			rel, err := group.Acquire(waitCtx, "root")
			if err == nil {
				rel()
			}
			waitErrCh <- err
		}()
		synctest.Wait()

		// An independent key still acquires and releases while "root" is contended.
		other, err := group.Acquire(t.Context(), "other")
		testutil.FailErr(t, "independent key", err)
		other()

		// Cancel the registered waiter; it must unwind with context.Canceled.
		cancelWait()
		synctest.Wait()
		select {
		case err := <-waitErrCh:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("registered waiter err = %v, want context.Canceled", err)
			}
		default:
			t.Fatal("registered waiter did not return after cancel")
		}

		// A second waiter on "root" must stay blocked while the first owner still holds it.
		secondAcquired := make(chan func(), 1)
		go func() {
			rel, err := group.Acquire(t.Context(), "root")
			if err != nil {
				t.Errorf("second waiter err = %v", err)
				return
			}
			secondAcquired <- rel
		}()
		synctest.Wait()
		select {
		case rel := <-secondAcquired:
			rel()
			t.Fatal("second waiter acquired lock while first owner still held it")
		default:
		}

		// Releasing the first owner hands off to the second waiter.
		releaseOwner()
		synctest.Wait()
		var releaseSecond func()
		select {
		case releaseSecond = <-secondAcquired:
		default:
			t.Fatal("second waiter did not acquire lock after owner release")
		}
		releaseSecond()

		// Idle keys are fully cleaned up and reacquisition succeeds.
		if len(group.entries) != 0 {
			t.Fatalf("idle keys retained: %d", len(group.entries))
		}
		reacquire, err := group.Acquire(t.Context(), "root")
		testutil.FailErr(t, "reacquire after cleanup", err)
		reacquire()
		if len(group.entries) != 0 {
			t.Fatalf("idle keys retained after reacquire: %d", len(group.entries))
		}
	})
}
