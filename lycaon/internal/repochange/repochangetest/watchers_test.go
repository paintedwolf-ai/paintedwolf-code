package repochangetest

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/descriptors"
	"github.com/lycaon/lycaon/internal/repochange"
)

func TestAwaitDeliveryHeldReturnsWhenEnteredWithoutReleasing(t *testing.T) {
	t.Parallel()
	entered := make(chan struct{})
	close(entered)
	released := false
	release := func() { released = true }

	if err := awaitDeliveryHeld(t.Context(), entered, release, time.Second); err != nil {
		t.Fatalf("awaitDeliveryHeld returned unexpected error: %v", err)
	}
	if released {
		t.Fatal("release was called even though observer entered")
	}
	AwaitDeliveryHeld(t, entered, release)
	if released {
		t.Fatal("AwaitDeliveryHeld called release even though observer entered")
	}
}

func TestAwaitDeliveryHeldTimeoutUnblocksObserverBeforeReturning(t *testing.T) {
	t.Parallel()
	entered := make(chan struct{})
	gate := make(chan struct{})
	observerDone := make(chan struct{})
	go func() {
		<-gate
		close(observerDone)
	}()

	err := awaitDeliveryHeld(t.Context(), entered, func() { close(gate) }, 0)
	if err == nil || !strings.Contains(err.Error(), "did not enter") {
		t.Fatalf("awaitDeliveryHeld timeout error = %v, want did-not-enter error", err)
	}
	select {
	case <-observerDone:
	case <-time.After(time.Second):
		t.Fatal("release did not unblock blocked observer on timeout")
	}
}

func TestAwaitDeliveryHeldCanceledContextUnblocksObserverBeforeReturning(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	entered := make(chan struct{})
	gate := make(chan struct{})
	observerDone := make(chan struct{})
	go func() {
		<-gate
		close(observerDone)
	}()

	err := awaitDeliveryHeld(ctx, entered, func() { close(gate) }, time.Hour)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("awaitDeliveryHeld canceled error = %v, want context.Canceled", err)
	}
	select {
	case <-observerDone:
	case <-time.After(time.Second):
		t.Fatal("release did not unblock blocked observer on cancellation")
	}
}

func TestControlledStreamsIsolateDeliveryAndBarrierByRoot(t *testing.T) {
	quiet, delayed := t.TempDir(), t.TempDir()
	ControlStream(t, quiet, repochange.SettleQuiet)
	ControlStream(t, delayed, repochange.SettleUnproven)
	Watch(t, quiet)
	Watch(t, delayed)

	quietEpoch, delayedEpoch := repochange.CurrentEpoch(quiet), repochange.CurrentEpoch(delayed)
	Touch(t, delayed)
	for root, want := range map[string]repochange.SettleStatus{
		quiet:   repochange.SettleQuiet,
		delayed: repochange.SettleUnproven,
	} {
		if got := repochange.SettleRootStatus(t.Context(), root, 5*time.Second); got != want {
			t.Errorf("barrier for %s = %v, want %v", root, got, want)
		}
	}
	if !repochange.EpochCurrent(quiet, quietEpoch) || repochange.EpochCurrent(delayed, delayedEpoch) {
		t.Fatal("only the notified root should advance its epoch")
	}
}

func TestWatchRegistrationAtCapacity(t *testing.T) {
	root := t.TempDir()
	t.Run("refused", func(t *testing.T) {
		controller := descriptors.Process()
		for slots := controller.Snapshot().Capacity; slots > 0; slots /= 2 {
			for {
				lease, ok := controller.TryAcquire(descriptors.Watch, slots)
				if !ok {
					break
				}
				t.Cleanup(lease.Release)
			}
		}
		if controller.Snapshot().ByClass[descriptors.Watch] == 0 {
			t.Fatal("no watch slots reserved")
		}
		if err := startWatch(t, root); err == nil || repochange.Coverage(root).Watching {
			t.Fatalf("saturated registration: err=%v coverage=%+v", err, repochange.Coverage(root))
		}
	})
	Watch(t, root)
	if !repochange.Coverage(root).Complete {
		t.Fatal("watch did not bind after capacity was released")
	}
}
