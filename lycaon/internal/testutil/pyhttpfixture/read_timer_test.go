package pyhttpfixture

import (
	"context"
	"testing"
	"time"
)

func TestReadClockArmsExpiresAndStops(t *testing.T) {
	clock := NewReadClock()
	ctx := t.Context()
	const interval = 20 * time.Millisecond
	expirations := 0
	timer := clock.Start(interval, func() { expirations++ })

	if deadline := clock.Advance(ctx, interval/2); deadline != interval || expirations != 0 {
		t.Fatalf("partial advance: deadline=%v expirations=%d", deadline, expirations)
	}
	if !timer.Reset(interval) {
		t.Fatal("reset did not observe the still-active timer")
	}
	if deadline := clock.Advance(ctx, interval); deadline != interval || expirations != 1 {
		t.Fatalf("expired timer: deadline=%v expirations=%d", deadline, expirations)
	}
	if timer.Stop() {
		t.Fatal("expired timer remained active")
	}

	if timer.Reset(interval) {
		t.Fatal("reset observed an expired timer as active")
	}
	if !timer.Stop() {
		t.Fatal("stop did not observe the rearmed timer")
	}
	if deadline := clock.Advance(ctx, interval); deadline != interval || expirations != 1 {
		t.Fatalf("stopped timer: deadline=%v expirations=%d", deadline, expirations)
	}

	disconnected, cancel := context.WithCancel(ctx)
	cancel()
	if deadline := clock.Advance(disconnected, interval); deadline != 0 {
		t.Fatalf("disconnected read reported a deadline of %v", deadline)
	}
}
