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
	sawCapacityFault bool
	lastCapFault     Fault
	lastCapRetryWait time.Duration
	unansweredWrite  bool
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

// WithDeliveryBudget attaches a logical-call delivery and capacity budget to
// ctx if none is already present. Calling it again on a context that already
// carries a budget preserves the existing budget (e.g. across explicit route
// re-entry within the same logical call).
//
// The capacity window is NOT anchored until Anchor(now) is called (either when
// entering provider admission after secret screening/approvals, or when a
// shared cooldown wait begins), so human approval time does not consume the
// capacity window.
func WithDeliveryBudget(ctx context.Context, opts ...DeliveryBudgetOption) context.Context {
	if existing, ok := ctx.Value(deliveryBudgetKey{}).(*DeliveryBudget); ok && existing != nil {
		if len(opts) > 0 {
			tmp := &DeliveryBudget{}
			for _, opt := range opts {
				if opt != nil {
					opt(tmp)
				}
			}
			existing.mu.Lock()
			if existing.start.IsZero() {
				if tmp.now != nil && existing.now == nil {
					existing.now = tmp.now
				} else if tmp.now != nil {
					existing.now = tmp.now
				}
				if existing.capacityWindow <= 0 && tmp.capacityWindow > 0 {
					existing.capacityWindow = tmp.capacityWindow
				}
				if existing.callerLimit <= 0 && tmp.callerLimit > 0 {
					existing.callerLimit = tmp.callerLimit
				}
			} else {
				// Already anchored: preserve anchor/window, but fill in a missing callerLimit if absent.
				if existing.callerLimit <= 0 && tmp.callerLimit > 0 {
					existing.callerLimit = tmp.callerLimit
				}
			}
			existing.mu.Unlock()
		}
		return ctx
	}
	b := &DeliveryBudget{now: time.Now}
	for _, opt := range opts {
		if opt != nil {
			opt(b)
		}
	}
	return context.WithValue(ctx, deliveryBudgetKey{}, b)
}

// Anchor starts the logical call's monotonic clock and capacity deadline once.
// Subsequent calls are no-ops so retries and route changes never reset the
// anchored window.
func (b *DeliveryBudget) Anchor(now time.Time) {
	if b == nil {
		return
	}
	if now.IsZero() {
		now = b.now()
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.start.IsZero() {
		return
	}
	b.start = now
	if b.capacityWindow > 0 {
		b.capacityDeadline = b.start.Add(b.capacityWindow)
	}
}

// Now returns the current instant on the budget's clock.
func (b *DeliveryBudget) Now() time.Time {
	if b != nil && b.now != nil {
		return b.now()
	}
	return time.Now()
}

// ExtendForExemptApproval excludes exempt outbound screening / human approval
// duration from an already-anchored capacity deadline while preserving any
// elapsed cooldown time that occurred before screening.
func (b *DeliveryBudget) ExtendForExemptApproval(d time.Duration) {
	if b == nil || d <= 0 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.capacityDeadline.IsZero() {
		b.capacityDeadline = b.capacityDeadline.Add(d)
	}
}

// IsAnchored reports whether the logical call has entered provider admission
// (or a shared cooldown wait) and started its capacity clock.
func (b *DeliveryBudget) IsAnchored() bool {
	if b == nil {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return !b.start.IsZero()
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

// ObserveAttempt records one completed transport attempt and whether a request
// write was observed on the wire.
func (b *DeliveryBudget) ObserveAttempt(delivered bool) DeliveryProgress {
	return b.observeOutcomeAt(delivered, false, b.now())
}

// ObserveAttemptOutcome records one transport attempt with explicit delivery
// and answer state so answered rejections (e.g. 503/401) are distinguished from
// an unanswered write (header timeout or cancellation after write).
func (b *DeliveryBudget) ObserveAttemptOutcome(delivered, answered bool) DeliveryProgress {
	return b.observeOutcomeAt(delivered, answered, b.now())
}

// HasUnansweredWrite reports whether the latest transport attempt wrote a
// request on the wire without receiving response headers.
func (b *DeliveryBudget) HasUnansweredWrite() bool {
	if b == nil {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.unansweredWrite
}

func (b *DeliveryBudget) observeAt(delivered bool, now time.Time) DeliveryProgress {
	return b.observeOutcomeAt(delivered, false, now)
}

func (b *DeliveryBudget) observeOutcomeAt(delivered, answered bool, now time.Time) DeliveryProgress {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.start.IsZero() {
		b.start = now
		if b.capacityWindow > 0 {
			b.capacityDeadline = b.start.Add(b.capacityWindow)
		}
	}
	b.progress.Attempts++
	if delivered {
		b.progress.Writes++
	}
	b.unansweredWrite = delivered && !answered
	b.progress.Elapsed = now.Sub(b.start)
	return b.progress
}

// Snapshot returns the current logical delivery progress without incrementing counters.
func (b *DeliveryBudget) Snapshot(now time.Time) DeliveryProgress {
	b.mu.Lock()
	defer b.mu.Unlock()
	p := b.progress
	if !now.IsZero() && !b.start.IsZero() {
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

// NoteCapacityFault records that this logical call entered capacity waiting.
// The flag persists across mixed 429/503 retries and screening restarts so the
// original capacity deadline bound is never dropped.
func (b *DeliveryBudget) NoteCapacityFault(fault Fault, retryAfter time.Duration) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.sawCapacityFault = true
	b.lastCapFault = fault
	b.lastCapRetryWait = retryAfter
}

// CapacityFaultState reports whether this logical call has observed a capacity
// rejection and returns the latest capacity fault and retry-after hint.
func (b *DeliveryBudget) CapacityFaultState() (Fault, time.Duration, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.lastCapFault, b.lastCapRetryWait, b.sawCapacityFault
}

// EffectiveCapacityDeadline returns the earliest bound among the anchored
// capacity window, any caller turn limit, and ctx.Deadline().
func (b *DeliveryBudget) EffectiveCapacityDeadline(ctx context.Context, fallbackWindow time.Duration, now time.Time) (time.Time, bool) {
	return b.effectiveCapacityDeadline(ctx, fallbackWindow, now)
}

func (b *DeliveryBudget) effectiveCapacityDeadline(ctx context.Context, fallbackWindow time.Duration, now time.Time) (time.Time, bool) {
	b.mu.Lock()
	if b.start.IsZero() && (b.capacityWindow > 0 || fallbackWindow > 0) {
		b.start = now
	}
	if b.capacityDeadline.IsZero() {
		win := b.capacityWindow
		if win <= 0 {
			win = fallbackWindow
		}
		if win > 0 && !b.start.IsZero() {
			b.capacityWindow = win
			b.capacityDeadline = b.start.Add(win)
		}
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
