package testutil

import (
	"sync"
	"testing"
	"time"
)

type fakeTimer struct {
	deadline time.Time
	ch       chan time.Time
}

// FakeClock is a deterministic manual UTC clock for tests. Its timers fire
// only when Advance or Set reaches their deadline.
type FakeClock struct {
	mu      sync.Mutex
	now     time.Time
	mono    time.Duration
	timers  []*fakeTimer
	changed chan struct{}
}

func NewFakeClock(initial time.Time) *FakeClock {
	return &FakeClock{now: initial.UTC(), changed: make(chan struct{})}
}

func (c *FakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *FakeClock) Mono() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.mono
}

// After returns a channel that receives the clock time once it reaches d
// from now.
func (c *FakeClock) After(d time.Duration) <-chan time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	timer := &fakeTimer{deadline: c.now.Add(d), ch: make(chan time.Time, 1)}
	if d <= 0 {
		timer.ch <- c.now
		return timer.ch
	}
	c.timers = append(c.timers, timer)
	c.notifyLocked()
	return timer.ch
}

// AwaitTimers blocks until at least count unfired timers are due at or after
// minDelay from the current time.
func (c *FakeClock) AwaitTimers(t testing.TB, minDelay time.Duration, count int) {
	t.Helper()
	hangGuard := time.After(10 * time.Second)
	for {
		c.mu.Lock()
		matched := 0
		for _, timer := range c.timers {
			if !timer.deadline.Before(c.now.Add(minDelay)) {
				matched++
			}
		}
		changed := c.changed
		c.mu.Unlock()
		if matched >= count {
			return
		}
		select {
		case <-changed:
		case <-hangGuard:
			t.Fatalf("waited for %d fake clock timers at or after %s", count, minDelay)
		}
	}
}

func (c *FakeClock) Set(t time.Time) {
	c.mu.Lock()
	c.now = t.UTC()
	c.fireLocked()
	c.mu.Unlock()
}

func (c *FakeClock) Advance(d time.Duration) time.Time {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mono += d
	now := c.now
	c.fireLocked()
	c.mu.Unlock()
	return now
}

func (c *FakeClock) fireLocked() {
	pending := c.timers[:0]
	for _, timer := range c.timers {
		if timer.deadline.After(c.now) {
			pending = append(pending, timer)
			continue
		}
		timer.ch <- c.now
	}
	clear(c.timers[len(pending):])
	c.timers = pending
	c.notifyLocked()
}

func (c *FakeClock) notifyLocked() {
	close(c.changed)
	c.changed = make(chan struct{})
}
