package providerretry

import (
	"context"
	"sync"
	"time"
)

// DeliveryProgress describes HTTP attempts observed within a logical request.
type DeliveryProgress struct {
	Attempts int
	Writes   int
	Elapsed  time.Duration
}

// DeliveryBudget tracks transport attempts, actual writes, and the anchored
// capacity window across a logical model call, including shared cooldown waits
// and route changes.
type DeliveryBudget struct {
	now              func() time.Time
	mu               sync.Mutex
	start            time.Time
	capacityWindow   time.Duration
	capacityDeadline time.Time
	callerLimit      time.Duration
	capacityRetryCnt int
	progress         DeliveryProgress
}

type deliveryBudgetKey struct{}

// DeliveryBudgetOption configures an anchored logical-call delivery budget.
type DeliveryBudgetOption func(*DeliveryBudget)

// WithBudgetClock injects a clock for deterministic delivery and capacity timing.
func WithBudgetClock(now func() time.Time) DeliveryBudgetOption {
	return func(b *DeliveryBudget) {
		if now != nil {
			b.now = now
		}
	}
}

// WithCapacityWindow anchors the logical call's capacity wait window once.
func WithCapacityWindow(window time.Duration) DeliveryBudgetOption {
	return func(b *DeliveryBudget) {
		if window > 0 {
			b.capacityWindow = window
		}
	}
}

// WithCallerLimit records an unstarted caller turn budget limit so pre-dispatch
// cooldowns cannot exceed the caller's overall deadline.
func WithCallerLimit(limit time.Duration) DeliveryBudgetOption {
	return func(b *DeliveryBudget) {
		if limit > 0 {
			b.callerLimit = limit
		}
	}
}

// WithDeliveryBudget anchors transport accounting and the capacity wait window
// on ctx if none is already present. Calling it again on a context that already
// carries a budget preserves the existing anchor (e.g. across route changes).
func WithDeliveryBudget(ctx context.Context, opts ...DeliveryBudgetOption) context.Context {
	if _, ok := ctx.Value(deliveryBudgetKey{}).(*DeliveryBudget); ok {
		return ctx
	}
	b := &DeliveryBudget{now: time.Now}
	for _, opt := range opts {
		if opt != nil {
			opt(b)
		}
	}
	b.start = b.now()
	if b.capacityWindow > 0 {
		b.capacityDeadline = b.start.Add(b.capacityWindow)
	}
	return context.WithValue(ctx, deliveryBudgetKey{}, b)
}

// RequestDeliveryBudget returns the logical call's delivery budget from ctx, or
// creates a fresh one anchored at now.
func RequestDeliveryBudget(ctx context.Context, now func() time.Time) *DeliveryBudget {
	if ctx != nil {
		if b, ok := ctx.Value(deliveryBudgetKey{}).(*DeliveryBudget); ok && b != nil {
			return b
		}
	}
	if now == nil {
		now = time.Now
	}
	return &DeliveryBudget{now: now, start: now()}
}

func requestDeliveryBudget(ctx context.Context) *DeliveryBudget {
	return RequestDeliveryBudget(ctx, time.Now)
}

// ObserveAttempt records one completed transport attempt and whether a request
// write was observed on the wire.
func (b *DeliveryBudget) ObserveAttempt(delivered bool) DeliveryProgress {
	return b.observeAt(delivered, b.now())
}

func (b *DeliveryBudget) observe(delivered bool) DeliveryProgress {
	return b.observeAt(delivered, b.now())
}

func (b *DeliveryBudget) observeAt(delivered bool, now time.Time) DeliveryProgress {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.progress.Attempts++
	if delivered {
		b.progress.Writes++
	}
	b.progress.Elapsed = now.Sub(b.start)
	return b.progress
}

// Snapshot returns the current logical delivery progress without incrementing counters.
func (b *DeliveryBudget) Snapshot(now time.Time) DeliveryProgress {
	b.mu.Lock()
	defer b.mu.Unlock()
	p := b.progress
	if !now.IsZero() {
		p.Elapsed = now.Sub(b.start)
	}
	return p
}

// Attempts returns the total observed transport attempts across the logical call.
func (b *DeliveryBudget) Attempts() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.progress.Attempts
}

func (b *DeliveryBudget) capacityRetries() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.capacityRetryCnt
}

func (b *DeliveryBudget) incCapacityRetries() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.capacityRetryCnt++
}

// EffectiveCapacityDeadline returns the earliest bound among the anchored
// capacity window, any caller turn limit, and ctx.Deadline().
func (b *DeliveryBudget) EffectiveCapacityDeadline(ctx context.Context, fallbackWindow time.Duration, now time.Time) (time.Time, bool) {
	return b.effectiveCapacityDeadline(ctx, fallbackWindow, now)
}

func (b *DeliveryBudget) effectiveCapacityDeadline(ctx context.Context, fallbackWindow time.Duration, now time.Time) (time.Time, bool) {
	b.mu.Lock()
	if b.capacityDeadline.IsZero() && fallbackWindow > 0 {
		if b.start.IsZero() {
			b.start = now
		}
		b.capacityWindow = fallbackWindow
		b.capacityDeadline = b.start.Add(fallbackWindow)
	}
	deadline := b.capacityDeadline
	callerLimit := b.callerLimit
	start := b.start
	b.mu.Unlock()

	hasDeadline := !deadline.IsZero()
	if callerLimit > 0 && !start.IsZero() {
		callerEnd := start.Add(callerLimit)
		if !hasDeadline || callerEnd.Before(deadline) {
			deadline = callerEnd
			hasDeadline = true
		}
	}
	if ctx != nil {
		if ctxDeadline, ok := ctx.Deadline(); ok {
			if !hasDeadline || ctxDeadline.Before(deadline) {
				deadline = ctxDeadline
				hasDeadline = true
			}
		}
	}
	return deadline, hasDeadline
}
