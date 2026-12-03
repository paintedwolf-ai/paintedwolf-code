package pyhttpfixture

import (
	"context"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/outboundhttp"
)

// ReadClock lets a receiver advance virtual time only after the client is waiting for data.
type ReadClock struct{ armed chan *readTimer }

func NewReadClock() *ReadClock { return &ReadClock{armed: make(chan *readTimer, 1)} }

type readTimer struct {
	clock     *ReadClock
	expire    func()
	mu        sync.Mutex
	active    bool
	remaining time.Duration
}

func (c *ReadClock) Start(d time.Duration, expire func()) outboundhttp.IdleTimer {
	t := &readTimer{clock: c, expire: expire}
	t.Reset(d)
	return t
}

func (t *readTimer) Reset(d time.Duration) bool {
	t.mu.Lock()
	previous := t.active
	t.active, t.remaining = true, d
	t.mu.Unlock()
	t.clock.armed <- t
	return previous
}

func (t *readTimer) Stop() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	previous := t.active
	t.active = false
	return previous
}

// Advance waits for an armed read, advances the specified duration, and returns
// its configured idle deadline. The receiver controls when each read can complete.
func (c *ReadClock) Advance(ctx context.Context, d time.Duration) time.Duration {
	select {
	case <-ctx.Done():
		return 0
	case t := <-c.armed:
		t.mu.Lock()
		deadline := t.remaining
		t.remaining -= d
		fire := t.active && t.remaining <= 0
		if fire {
			t.active = false
		}
		t.mu.Unlock()
		if fire {
			t.expire()
		}
		return deadline
	}
}
