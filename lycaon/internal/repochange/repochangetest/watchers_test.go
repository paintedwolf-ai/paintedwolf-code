package repochangetest

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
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
