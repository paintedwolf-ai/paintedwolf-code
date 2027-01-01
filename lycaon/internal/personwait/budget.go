// Package personwait keeps the time a person takes to decide out of the time
// limits of the work that waits for the decision.
package personwait

import (
	"sync"
	"time"
)

// Clock tells a budget the time and wakes it.
type Clock interface {
	Now() time.Time
	// AfterFunc runs f once d has passed; stop cancels it and reports whether
	// it did so before f ran.
	AfterFunc(d time.Duration, f func()) (stop func() bool)
}

// Budget is an amount of run time. Time waiting on a person does not count.
type Budget struct {
	mu        sync.Mutex
	clock     Clock
	remaining time.Duration
	started   time.Time
	stop      func() bool
	holds     int
	done      bool
	expired   chan struct{}
	spent     func()
	group     *Group
}

type systemClock struct{}

func (systemClock) Now() time.Time { return time.Now() }

func (systemClock) AfterFunc(d time.Duration, f func()) func() bool {
	return time.AfterFunc(d, f).Stop
}

// NewBudget starts spending budget now. A nil clock is the host's clock.
func NewBudget(clock Clock, budget time.Duration) *Budget {
	b := newBudget(clock, budget, func() {})
	b.release()
	return b
}

// newBudget is a budget that its caller holds until release.
func newBudget(clock Clock, budget time.Duration, spent func()) *Budget {
	if clock == nil {
		clock = systemClock{}
	}
	return &Budget{clock: clock, holds: 1, remaining: budget, expired: make(chan struct{}), spent: spent}
}

// Expired closes once the budget is spent.
func (b *Budget) Expired() <-chan struct{} { return b.expired }

// BeginHumanWait pauses the budget until every overlapping wait has ended.
func (b *Budget) BeginHumanWait() func() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.done {
		return func() {}
	}
	b.holds++
	if b.holds == 1 && b.stop != nil {
		b.stop()
		b.remaining -= b.clock.Now().Sub(b.started)
		b.stop = nil
	}
	var once sync.Once
	return func() { once.Do(b.release) }
}

func (b *Budget) release() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.holds--
	if b.holds == 0 && !b.done {
		b.resumeLocked()
	}
}

// Close stops the budget; it never expires afterwards.
func (b *Budget) Close() {
	b.leaveGroups()
	b.mu.Lock()
	defer b.mu.Unlock()
	b.done = true
	if b.stop != nil {
		b.stop()
		b.stop = nil
	}
}

func (b *Budget) resumeLocked() {
	b.started = b.clock.Now()
	b.stop = b.clock.AfterFunc(max(b.remaining, 0), b.expire)
}

func (b *Budget) expire() {
	b.mu.Lock()
	if b.done || b.holds > 0 {
		b.mu.Unlock()
		return
	}
	b.done = true
	b.stop = nil
	close(b.expired)
	b.mu.Unlock()
	b.spent()
}

// Remaining is the run time left.
func (b *Budget) Remaining() time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.remainingLocked()
}

// End is when the budget is spent if no person is waited on from now.
func (b *Budget) End() time.Time {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.clock.Now().Add(b.remainingLocked())
}

func (b *Budget) remainingLocked() time.Duration {
	if b.holds > 0 {
		return max(b.remaining, 0)
	}
	return max(b.remaining-b.clock.Now().Sub(b.started), 0)
}
