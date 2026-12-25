package hitl

import (
	"sync"
	"time"
)

// WorkClock tells a budget the time and wakes it.
type WorkClock interface {
	Now() time.Time
	// AfterFunc runs f once d has passed; stop cancels it and reports whether
	// it did so before f ran.
	AfterFunc(d time.Duration, f func()) (stop func() bool)
}

// WorkBudget is an amount of run time. Time waiting on a person does not count.
type WorkBudget struct {
	mu        sync.Mutex
	clock     WorkClock
	remaining time.Duration
	started   time.Time
	stop      func() bool
	holds     int
	done      bool
	expired   chan struct{}
}

type systemWorkClock struct{}

func (systemWorkClock) Now() time.Time { return time.Now() }

func (systemWorkClock) AfterFunc(d time.Duration, f func()) func() bool {
	return time.AfterFunc(d, f).Stop
}

// NewWorkBudget starts spending budget now. A nil clock is the host's clock.
func NewWorkBudget(clock WorkClock, budget time.Duration) *WorkBudget {
	if clock == nil {
		clock = systemWorkClock{}
	}
	b := &WorkBudget{clock: clock, remaining: budget, expired: make(chan struct{})}
	b.mu.Lock()
	b.resumeLocked()
	b.mu.Unlock()
	return b
}

// Expired closes once the budget is spent.
func (b *WorkBudget) Expired() <-chan struct{} { return b.expired }

// BeginHumanWait pauses the budget until every overlapping wait has ended.
func (b *WorkBudget) BeginHumanWait() func() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.done {
		return func() {}
	}
	b.holds++
	if b.holds == 1 && b.stop != nil && b.stop() {
		b.remaining -= b.clock.Now().Sub(b.started)
		b.stop = nil
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			b.mu.Lock()
			defer b.mu.Unlock()
			b.holds--
			if b.holds == 0 && !b.done {
				b.resumeLocked()
			}
		})
	}
}

// Close stops the budget; it never expires afterwards.
func (b *WorkBudget) Close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.done = true
	if b.stop != nil {
		b.stop()
		b.stop = nil
	}
}

func (b *WorkBudget) resumeLocked() {
	b.started = b.clock.Now()
	b.stop = b.clock.AfterFunc(max(b.remaining, 0), b.expire)
}

func (b *WorkBudget) expire() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.done {
		return
	}
	b.done = true
	b.stop = nil
	close(b.expired)
}
