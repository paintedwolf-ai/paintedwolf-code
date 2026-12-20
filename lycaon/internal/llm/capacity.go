package llm

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/llm/providerretry"
)

const defaultWakeupSpacing = 250 * time.Millisecond

// CapacityPolicy is the host capacity retry schedule and per-slot cooldown.
type CapacityPolicy struct {
	Retry      providerretry.CapacityRetrySchedule
	CooldownMs int `yaml:"overloaded_ms"`
	// SilentMs cools a slot whose provider took a request and never answered.
	// It outlasts the overload cooldown because silence costs a full header bound.
	SilentMs int `yaml:"silent_ms"`
}

// CapacityCooldownConfig is the per-slot cooldown after a spent overload.
type CapacityCooldownConfig struct {
	OverloadedMs int `yaml:"overloaded_ms"`
	// SilentMs cools a slot after a provider went quiet. Absent means the
	// overload cooldown is reused.
	SilentMs int `yaml:"silent_ms,omitempty"`
}

// ProviderCapacityConfig is the providers.yaml root block.
type ProviderCapacityConfig struct {
	Retry    providerretry.CapacityRetrySchedule `yaml:"retry"`
	Cooldown CapacityCooldownConfig              `yaml:"cooldown"`
}

// IsZero reports an absent catalog block.
func (c ProviderCapacityConfig) IsZero() bool {
	return c.Retry.IsZero() && c.Cooldown.OverloadedMs == 0 && c.Cooldown.SilentMs == 0
}

// Policy resolves the ship catalog block, the only source of the schedule.
// The ship catalog must declare the retry schedule and the overload cooldown.
func (c ProviderCapacityConfig) Policy() (CapacityPolicy, error) {
	if c.Retry.IsZero() {
		return CapacityPolicy{}, fmt.Errorf("provider_capacity.retry is required")
	}
	if c.Cooldown.OverloadedMs == 0 {
		return CapacityPolicy{}, fmt.Errorf("provider_capacity.cooldown.overloaded_ms is required")
	}
	return c.Over(CapacityPolicy{})
}

// Over resolves a block over base; a key the block leaves out keeps base.
// Within a cooldown block, an absent silent_ms reuses overloaded_ms.
func (c ProviderCapacityConfig) Over(base CapacityPolicy) (CapacityPolicy, error) {
	p := base
	if !c.Retry.IsZero() {
		p.Retry = c.Retry
	}
	if c.Cooldown.OverloadedMs != 0 || c.Cooldown.SilentMs != 0 {
		p.CooldownMs = c.Cooldown.OverloadedMs
		p.SilentMs = c.Cooldown.SilentMs
		if p.SilentMs == 0 {
			p.SilentMs = p.CooldownMs
		}
	}
	if err := ValidateCapacityPolicy(p); err != nil {
		return CapacityPolicy{}, err
	}
	return p, nil
}

// ValidateCapacityPolicy checks a resolved capacity retry and cooldown schedule.
func ValidateCapacityPolicy(p CapacityPolicy) error {
	if err := providerretry.ValidateCapacityRetrySchedule(p.Retry); err != nil {
		return err
	}
	if p.CooldownMs < 0 {
		return fmt.Errorf("provider_capacity.cooldown.overloaded_ms must be >= 0")
	}
	if p.SilentMs < 0 {
		return fmt.Errorf("provider_capacity.cooldown.silent_ms must be >= 0")
	}
	return nil
}

// CapacityGate is the process-wide coordinator/worker capacity plane.
// It tracks shared per-slot cooldowns and staggers concurrent capacity wakeups
// by capacity scope without running a separate retry loop.
type CapacityGate struct {
	mu            sync.Mutex
	policy        CapacityPolicy
	slots         map[string]time.Time
	wakeups       map[string][]time.Time
	wakeupSpacing time.Duration
	now           func() time.Time
	wait          func(context.Context, time.Duration) error
}

func NewCapacityGate(policy CapacityPolicy) *CapacityGate {
	return &CapacityGate{
		policy:        policy,
		slots:         make(map[string]time.Time),
		wakeups:       make(map[string][]time.Time),
		wakeupSpacing: defaultWakeupSpacing,
		now:           time.Now,
		wait:          providerretry.SleepHTTPRetry,
	}
}

func (g *CapacityGate) SetPolicy(policy CapacityPolicy) {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.policy = policy
	g.mu.Unlock()
}

// RetrySchedule returns the active host capacity retry schedule.
func (g *CapacityGate) RetrySchedule() providerretry.CapacityRetrySchedule {
	if g == nil {
		return providerretry.CapacityRetrySchedule{}
	}
	g.mu.Lock()
	sched := g.policy.Retry
	g.mu.Unlock()
	return sched
}

// Reset clears every cooling slot and scheduled wakeup.
func (g *CapacityGate) Reset() {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.slots = make(map[string]time.Time)
	g.wakeups = make(map[string][]time.Time)
	g.mu.Unlock()
}

func capacitySlotKey(providerID, model string) string {
	return providerID + "\x00" + model
}

func (g *CapacityGate) nowTime() time.Time {
	if g != nil && g.now != nil {
		return g.now()
	}
	return time.Now()
}

func (g *CapacityGate) remainingLocked(providerID, model string, now time.Time) time.Duration {
	key := capacitySlotKey(providerID, model)
	until, ok := g.slots[key]
	if !ok {
		return 0
	}
	left := until.Sub(now)
	if left <= 0 {
		delete(g.slots, key)
		return 0
	}
	return left
}

// ReserveWakeupWithin coordinates wakeups on the same capacity scope so
// concurrent waiters stagger rather than bursting simultaneously when a route
// reopens. It tracks all active reservations so releasing one never drops
// others, and a distant private backoff never blocks an earlier eligible peer.
// If the staggered wakeup would fall at or beyond deadline (when hasDeadline is
// true), the reservation is NOT recorded.
func (g *CapacityGate) ReserveWakeupWithin(providerID, model string, desired time.Time, deadline time.Time, hasDeadline bool) (time.Time, bool) {
	if g == nil {
		if hasDeadline && !desired.Before(deadline) {
			return desired, false
		}
		return desired, true
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	key := capacitySlotKey(providerID, model)
	now := g.nowTime()
	spacing := g.wakeupSpacing
	if spacing <= 0 {
		spacing = defaultWakeupSpacing
	}
	live := pruneExpiredWakeups(g.wakeups[key], now)
	candidate := desired
	for _, r := range live {
		if !candidate.Before(r.Add(spacing)) {
			continue
		}
		if !r.Before(candidate.Add(spacing)) {
			break
		}
		candidate = r.Add(spacing)
	}
	if hasDeadline && !candidate.Before(deadline) {
		if len(live) == 0 {
			delete(g.wakeups, key)
		} else {
			g.wakeups[key] = live
		}
		return candidate, false
	}
	pos, _ := slices.BinarySearchFunc(live, candidate, time.Time.Compare)
	live = slices.Insert(live, pos, candidate)
	g.wakeups[key] = live
	return candidate, true
}

// ReleaseWakeup removes one abandoned reservation while preserving all other
// live reservations and genuine shared cooldowns.
func (g *CapacityGate) ReleaseWakeup(providerID, model string, wakeAt time.Time) {
	if g == nil || wakeAt.IsZero() {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	key := capacitySlotKey(providerID, model)
	live := g.wakeups[key]
	if idx := slices.IndexFunc(live, func(t time.Time) bool { return t.Equal(wakeAt) }); idx >= 0 {
		live = slices.Delete(live, idx, idx+1)
		if len(live) == 0 {
			delete(g.wakeups, key)
		} else {
			g.wakeups[key] = live
		}
	}
}

func pruneExpiredWakeups(live []time.Time, now time.Time) []time.Time {
	if len(live) == 0 {
		return nil
	}
	kept := live[:0]
	for _, t := range live {
		if t.After(now) {
			kept = append(kept, t)
		}
	}
	return kept
}

// Await sleeps the remaining shared slot cooldown within the logical call's
// capacity budget. If the cooldown consumes the remaining budget before any
// write can happen, Await returns a typed ProviderOverloadedError immediately.
// Cancel leaves the slot in place.
func (g *CapacityGate) Await(ctx context.Context, providerID, model string) error {
	if g == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	g.mu.Lock()
	now := g.nowTime()
	left := g.remainingLocked(providerID, model, now)
	sched := g.policy.Retry
	waitFn := g.wait
	g.mu.Unlock()
	if left <= 0 {
		return nil
	}
	budget := providerretry.RequestDeliveryBudget(ctx, g.nowTime)
	budget.Anchor(now)
	deadline, hasDeadline := budget.EffectiveCapacityDeadline(ctx, sched.Window(), now)
	desired := now.Add(left)
	if hasDeadline && !desired.Before(deadline) {
		return &failure.ProviderOverloadedError{
			ProviderID: providerID,
			Model:      model,
			Status:     http.StatusServiceUnavailable,
			Attempts:   budget.Attempts(),
			RetryAfter: left,
			Detail:     "provider capacity cooldown exceeds remaining budget",
		}
	}
	wakeAt, ok := g.ReserveWakeupWithin(providerID, model, desired, deadline, hasDeadline)
	if !ok {
		retryAfter := wakeAt.Sub(now)
		if retryAfter < left {
			retryAfter = left
		}
		return &failure.ProviderOverloadedError{
			ProviderID: providerID,
			Model:      model,
			Status:     http.StatusServiceUnavailable,
			Attempts:   budget.Attempts(),
			RetryAfter: retryAfter,
			Detail:     "provider capacity cooldown exceeds remaining budget",
		}
	}
	if adjusted := wakeAt.Sub(now); adjusted > left {
		left = adjusted
	}
	providerretry.ObserveRetry(ctx, providerretry.RetryAttempt{
		Delivery:    budget.Snapshot(now),
		Attempt:     budget.Attempts() + 1,
		MaxAttempts: 0,
		Wait:        left,
		Status:      http.StatusServiceUnavailable,
		Reason:      providerretry.RetryReasonCooldown,
		NextRetryAt: wakeAt,
	})
	if waitFn == nil {
		waitFn = providerretry.SleepHTTPRetry
	}
	if err := waitFn(ctx, left); err != nil {
		g.ReleaseWakeup(providerID, model, wakeAt)
		return err
	}
	return nil
}

// NoteSuccess clears the slot cooldown after a 2xx stream opens while
// preserving live scheduled wakeups of other sleeping callers on the same scope.
func (g *CapacityGate) NoteSuccess(providerID, model string) {
	if g == nil {
		return
	}
	key := capacitySlotKey(providerID, model)
	g.mu.Lock()
	delete(g.slots, key)
	if live := pruneExpiredWakeups(g.wakeups[key], g.nowTime()); len(live) == 0 {
		delete(g.wakeups, key)
	} else {
		g.wakeups[key] = live
	}
	g.mu.Unlock()
}

// slotUnavailable reports an error meaning the provider slot cannot serve right
// now, as opposed to one meaning this request was wrong.
func slotUnavailable(err error) (providerretry.FaultKind, bool) {
	if _, ok := failure.AsProviderOverloaded(err); ok {
		return providerretry.FaultCapacity, true
	}
	if _, ok := failure.AsProviderSilent(err); ok {
		return providerretry.FaultSilent, true
	}
	if _, ok := failure.AsProviderUnreachable(err); ok {
		return providerretry.FaultUnreachable, true
	}
	return providerretry.FaultNone, false
}

// NoteFailure opens the cooldown for a slot that could not serve. Other errors
// are ignored: a rejected request says nothing about the provider's health.
func (g *CapacityGate) NoteFailure(providerID, model string, err error) {
	if g == nil {
		return
	}
	kind, ok := slotUnavailable(err)
	if !ok {
		return
	}
	g.mu.Lock()
	cool := g.cooldownForLocked(kind)
	if cool > 0 {
		g.slots[capacitySlotKey(providerID, model)] = g.nowTime().Add(cool)
	}
	g.mu.Unlock()
}

// cooldownForLocked picks the schedule for the fault that closed the slot.
func (g *CapacityGate) cooldownForLocked(kind providerretry.FaultKind) time.Duration {
	if kind == providerretry.FaultSilent && g.policy.SilentMs > 0 {
		return time.Duration(g.policy.SilentMs) * time.Millisecond
	}
	return time.Duration(g.policy.CooldownMs) * time.Millisecond
}

var _ providerretry.CapacityCoordinator = (*CapacityGate)(nil)

// InCooldown reports whether providerID/model is currently in a capacity cooldown window.
func (g *CapacityGate) InCooldown(providerID, model string) bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.remainingLocked(providerID, model, g.nowTime()) > 0
}
