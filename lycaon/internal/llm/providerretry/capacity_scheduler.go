package providerretry

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"net/http"
	"slices"
	"strings"
	"time"
)

// Default capacity retry schedule for interactive model calls.
const (
	DefaultCapacityWindowMs         = 5 * 60 * 1000 // 5 minutes
	DefaultCapacityInitialBackoffMs = 2 * 1000      // 2 seconds
	DefaultCapacityMaxBackoffMs     = 60 * 1000     // 60 seconds
)

// ErrScreenBasisUpdated signals that re-screening after a retry wait mutated
// the outbound request so the caller must re-enter the inner driver with the
// updated request while preserving the shared delivery and capacity budgets.
var ErrScreenBasisUpdated = errors.New("outbound screen basis updated during retry wait")

// ErrCapacityWindowExpired is the context cancel cause used when a temporary
// blocking admission wait (dispatch lane or rate gate) exceeds the logical
// call's remaining capacity window.
var ErrCapacityWindowExpired = errors.New("capacity wait window expired")

// CapacityRetrySchedule is the single host timing policy for capacity retries.
type CapacityRetrySchedule struct {
	WindowMs         int `yaml:"window_ms"`
	InitialBackoffMs int `yaml:"initial_backoff_ms"`
	MaxBackoffMs     int `yaml:"max_backoff_ms"`
}

// DefaultCapacityRetrySchedule returns the shipped five-minute capacity window
// with two-second doubling backoff up to a sixty-second ceiling.
func DefaultCapacityRetrySchedule() CapacityRetrySchedule {
	return CapacityRetrySchedule{
		WindowMs:         DefaultCapacityWindowMs,
		InitialBackoffMs: DefaultCapacityInitialBackoffMs,
		MaxBackoffMs:     DefaultCapacityMaxBackoffMs,
	}
}

// IsZero reports an absent capacity retry schedule block.
func (s CapacityRetrySchedule) IsZero() bool {
	return s.WindowMs == 0 && s.InitialBackoffMs == 0 && s.MaxBackoffMs == 0
}

// Window returns the maximum total time to wait for capacity.
func (s CapacityRetrySchedule) Window() time.Duration {
	if s.WindowMs <= 0 {
		return 0
	}
	return time.Duration(s.WindowMs) * time.Millisecond
}

// InitialBackoff returns the initial capacity retry delay.
func (s CapacityRetrySchedule) InitialBackoff() time.Duration {
	if s.InitialBackoffMs <= 0 {
		return 0
	}
	return time.Duration(s.InitialBackoffMs) * time.Millisecond
}

// MaxBackoff returns the exponential backoff ceiling before Retry-After.
func (s CapacityRetrySchedule) MaxBackoff() time.Duration {
	if s.MaxBackoffMs <= 0 {
		return 0
	}
	return time.Duration(s.MaxBackoffMs) * time.Millisecond
}

// ValidateCapacityRetrySchedule checks a host capacity retry schedule.
func ValidateCapacityRetrySchedule(s CapacityRetrySchedule) error {
	if s.WindowMs < 0 {
		return fmt.Errorf("provider_capacity.retry.window_ms must be >= 0")
	}
	if s.WindowMs == 0 {
		if s.InitialBackoffMs < 0 {
			return fmt.Errorf("provider_capacity.retry.initial_backoff_ms must be >= 0")
		}
		if s.MaxBackoffMs < 0 {
			return fmt.Errorf("provider_capacity.retry.max_backoff_ms must be >= 0")
		}
		return nil
	}
	if s.InitialBackoffMs <= 0 {
		return fmt.Errorf("provider_capacity.retry.initial_backoff_ms must be > 0 when window_ms > 0")
	}
	if s.MaxBackoffMs < s.InitialBackoffMs || s.MaxBackoffMs > 86400000 {
		return fmt.Errorf("provider_capacity.retry.max_backoff_ms must be between initial_backoff_ms and one day")
	}
	return nil
}

// ProviderCapacityMapping declares per-provider protocol facts for capacity
// rejections. Scheduling values belong to the host CapacityRetrySchedule.
type ProviderCapacityMapping struct {
	Statuses    []int    `yaml:"statuses"`
	WaitHeaders []string `yaml:"wait_headers,omitempty"`
	Disabled    bool     `yaml:"disabled,omitempty"`
}

// Clone deep-copies slice fields.
func (m ProviderCapacityMapping) Clone() ProviderCapacityMapping {
	out := m
	if m.Statuses != nil {
		out.Statuses = append([]int(nil), m.Statuses...)
	}
	if m.WaitHeaders != nil {
		out.WaitHeaders = append([]string(nil), m.WaitHeaders...)
	}
	return out
}

// AllowsStatus reports whether code is a declared capacity rejection status.
func (m *ProviderCapacityMapping) AllowsStatus(code int) bool {
	if m == nil {
		return false
	}
	return slices.Contains(m.Statuses, code)
}

func validateCapacityMapping(p ProviderHTTPRetry) error {
	if p.Capacity == nil {
		return nil
	}
	if len(p.Capacity.Statuses) == 0 {
		return fmt.Errorf("http_retry.capacity.statuses must not be empty")
	}
	for _, s := range p.Capacity.Statuses {
		if s < 400 || s > 599 {
			return fmt.Errorf("http_retry.capacity.statuses: %d not in 400..599", s)
		}
		if slices.Contains(p.Statuses, s) {
			return fmt.Errorf("http_retry.statuses and http_retry.capacity.statuses both name %d", s)
		}
	}
	for i, h := range p.Capacity.WaitHeaders {
		if strings.TrimSpace(h) == "" {
			return fmt.Errorf("http_retry.capacity.wait_headers[%d] must not be empty", i)
		}
	}
	return nil
}

// CapacityCoordinator coordinates shared wakeups by capacity scope so concurrent
// waiters do not burst when a busy route reopens.
// ReserveWakeupWithin records a wakeup only if it fits before deadline (when
// hasDeadline is true); impossible reservations are not recorded.
// ReleaseWakeup clears an abandoned reservation if it is still the latest one.
type CapacityCoordinator interface {
	ReserveWakeupWithin(providerID, model string, desired time.Time, deadline time.Time, hasDeadline bool) (wakeAt time.Time, ok bool)
	ReleaseWakeup(providerID, model string, wakeAt time.Time)
}

// DispatchLease releases scarce dispatch resources (such as single-flight lanes)
// during retry backoff and reacquires admission and screening freshness before
// the next send.
type DispatchLease interface {
	ReleaseForWait()
	ReacquireAfterWait(ctx context.Context) error
}

type dispatchLeaseKey struct{}

// WithDispatchLease attaches a scarce-resource lease to ctx for retry waits.
func WithDispatchLease(ctx context.Context, lease DispatchLease) context.Context {
	if lease == nil {
		return ctx
	}
	return context.WithValue(ctx, dispatchLeaseKey{}, lease)
}

// DispatchLeaseFromContext retrieves the active dispatch lease, if any.
func DispatchLeaseFromContext(ctx context.Context) DispatchLease {
	if ctx == nil {
		return nil
	}
	lease, _ := ctx.Value(dispatchLeaseKey{}).(DispatchLease)
	return lease
}

// defaultCapacityJitter returns bounded additive jitter in [0, base/5].
func defaultCapacityJitter(base time.Duration) time.Duration {
	if base <= 0 {
		return 0
	}
	span := base / 5
	if span <= 0 {
		return 0
	}
	// Retry jitter is not a security boundary.
	return time.Duration(rand.Int63n(int64(span) + 1)) // #nosec G404
}

// capacityBackoff computes exponential backoff with bounded jitter, treating
// valid Retry-After headers as a lower bound even above the backoff ceiling.
func (p ProviderHTTPRetry) capacityBackoff(retryIndex int, hdr http.Header, now time.Time) (delay time.Duration, serverWait time.Duration, hasServer bool) {
	sched := p.CapacitySchedule()
	base := sched.InitialBackoff()
	ceiling := sched.MaxBackoff()
	for i := 0; i < retryIndex && base < ceiling; i++ {
		if base > ceiling/2 {
			base = ceiling
			break
		}
		base *= 2
	}
	jitterFn := p.capacityJitter
	if jitterFn == nil {
		jitterFn = defaultCapacityJitter
	}
	j := jitterFn(base)
	if j < 0 {
		j = 0
	}
	delay = base + j
	if ceiling > 0 && delay > ceiling {
		delay = ceiling
	}
	if p.Capacity != nil {
		if server, ok := headerWaitAt(p.Capacity.WaitHeaders, hdr, now); ok {
			serverWait = server
			hasServer = true
			if server > delay {
				delay = server
			}
		}
	}
	return delay, serverWait, hasServer
}

// CapacitySchedule returns the effective host capacity retry schedule.
func (p ProviderHTTPRetry) CapacitySchedule() CapacityRetrySchedule {
	if p.capacitySchedule != nil {
		return *p.capacitySchedule
	}
	return DefaultCapacityRetrySchedule()
}

// AllowsCapacityRetry reports whether status is eligible for host-scheduled
// capacity retries under this policy.
func (p ProviderHTTPRetry) AllowsCapacityRetry(status int) bool {
	if p.Capacity == nil || p.Capacity.Disabled {
		return false
	}
	if !p.Capacity.AllowsStatus(status) {
		return false
	}
	return p.CapacitySchedule().Window() > 0
}

// PlanCapacityRetry decides whether a capacity rejection may be retried within
// the logical call's remaining capacity window and caller deadline.
// If allowed is false, retryAfter carries the requested delay (for typed errors).
// When allowed is true and a coordinator reserved a wakeup, wakeAt carries the
// reserved instant so WaitCapacityRetry can release it if canceled.
func (p ProviderHTTPRetry) PlanCapacityRetry(
	ctx context.Context,
	budget *DeliveryBudget,
	providerID, model string,
	fault Fault,
) (delay time.Duration, wakeAt time.Time, allowed bool, retryAfter time.Duration) {
	return p.planCapacityRetry(ctx, budget, providerID, model, fault)
}

func (p ProviderHTTPRetry) planCapacityRetry(
	ctx context.Context,
	budget *DeliveryBudget,
	providerID, model string,
	fault Fault,
) (delay time.Duration, wakeAt time.Time, allowed bool, retryAfter time.Duration) {
	if !p.AllowsCapacityRetry(fault.Status) {
		if p.Capacity != nil {
			if server, ok := headerWaitAt(p.Capacity.WaitHeaders, fault.Header, p.now()); ok {
				return 0, time.Time{}, false, server
			}
		}
		return 0, time.Time{}, false, 0
	}
	now := p.now()
	sched := p.CapacitySchedule()
	deadline, hasDeadline := budget.effectiveCapacityDeadline(ctx, sched.Window(), now)
	retryIdx := budget.capacityRetries()
	delay, serverWait, hasServer := p.capacityBackoff(retryIdx, fault.Header, now)
	retryAfter = delay
	if hasServer && serverWait > retryAfter {
		retryAfter = serverWait
	}
	desired := now.Add(delay)
	if hasDeadline && !desired.Before(deadline) {
		return 0, time.Time{}, false, retryAfter
	}
	wakeAt = desired
	if p.capacityCoordinator != nil {
		reserved, ok := p.capacityCoordinator.ReserveWakeupWithin(providerID, model, desired, deadline, hasDeadline)
		if !ok {
			if adjusted := reserved.Sub(now); adjusted > retryAfter {
				retryAfter = adjusted
			}
			return 0, time.Time{}, false, retryAfter
		}
		wakeAt = reserved
		if adjusted := reserved.Sub(now); adjusted > delay {
			delay = adjusted
			if delay > retryAfter {
				retryAfter = delay
			}
		}
	}
	return delay, wakeAt, true, retryAfter
}

// WaitCapacityRetry releases scarce dispatch resources, observes the scheduled
// capacity retry, sleeps for delay, checks expiry, reacquires admission bounded
// by the remaining capacity window (without attaching that bound to the stream),
// and confirms the capacity deadline did not expire before sending.
// Returns (expired=true, nil) if the capacity budget expired before sending.
func (p ProviderHTTPRetry) WaitCapacityRetry(
	ctx context.Context,
	budget *DeliveryBudget,
	providerID, model string,
	fault Fault,
	delay time.Duration,
	wakeAt time.Time,
) (expired bool, err error) {
	nextAttempt := fault.Delivery.Attempts + 1
	if nextAttempt < 2 {
		nextAttempt = 2
	}
	ObserveRetry(ctx, RetryAttempt{
		Delivery:    fault.Delivery,
		Attempt:     nextAttempt,
		MaxAttempts: 0,
		Wait:        delay,
		Status:      fault.Status,
		Reason:      RetryReasonCapacity,
		NextRetryAt: wakeAt,
	})
	lease := DispatchLeaseFromContext(ctx)
	if lease != nil {
		lease.ReleaseForWait()
	}
	if sleepErr := p.sleepFn()(ctx, delay); sleepErr != nil {
		if p.capacityCoordinator != nil && !wakeAt.IsZero() {
			p.capacityCoordinator.ReleaseWakeup(providerID, model, wakeAt)
		}
		return false, sleepErr
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		if p.capacityCoordinator != nil && !wakeAt.IsZero() {
			p.capacityCoordinator.ReleaseWakeup(providerID, model, wakeAt)
		}
		return false, ctxErr
	}
	now := p.now()
	deadline, hasDeadline := budget.effectiveCapacityDeadline(ctx, p.CapacitySchedule().Window(), now)
	if hasDeadline && !now.Before(deadline) {
		return true, nil
	}
	if lease != nil {
		reacquireCtx := ctx
		var cancelReacquire context.CancelFunc
		if hasDeadline {
			remaining := deadline.Sub(now)
			if remaining <= 0 {
				return true, nil
			}
			reacquireCtx, cancelReacquire = context.WithDeadlineCause(ctx, time.Now().Add(remaining), ErrCapacityWindowExpired)
			defer cancelReacquire()
		}
		if reacquireErr := lease.ReacquireAfterWait(reacquireCtx); reacquireErr != nil {
			if hasDeadline && ctx.Err() == nil && errors.Is(context.Cause(reacquireCtx), ErrCapacityWindowExpired) {
				return true, nil
			}
			return false, reacquireErr
		}
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return false, ctxErr
	}
	now = p.now()
	if hasDeadline && !now.Before(deadline) {
		return true, nil
	}
	budget.incCapacityRetries()
	return false, nil
}

// AdmitWithinCapacity obtains rate-gate admission while bounding blocking waits
// by the logical call's capacity deadline whenever a capacity window is active
// (either already anchored or after a capacity fault). Distinct admission errors
// and caller cancellation are preserved; expired=true is returned only when the
// capacity window itself expires before admission completes. The temporary
// deadline is never attached to the caller context or admitted stream.
func (a ProviderAttempt) AdmitWithinCapacity(ctx context.Context, budget *DeliveryBudget) (adm *Admission, expired bool, err error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	nowFn := a.Policy.now
	_, _, hasCapFault := budget.CapacityFaultState()
	shouldBound := hasCapFault || (budget != nil && budget.IsAnchored() && a.Policy.Capacity != nil && !a.Policy.Capacity.Disabled)
	admitCtx := ctx
	var cancelAdmit context.CancelFunc
	var capDeadline time.Time
	var hasCapDeadline bool
	if shouldBound {
		now := nowFn()
		capDeadline, hasCapDeadline = budget.effectiveCapacityDeadline(ctx, a.Policy.CapacitySchedule().Window(), now)
		if hasCapDeadline {
			remaining := capDeadline.Sub(now)
			if remaining <= 0 {
				return nil, true, nil
			}
			admitCtx, cancelAdmit = context.WithDeadlineCause(ctx, time.Now().Add(remaining), ErrCapacityWindowExpired)
			defer cancelAdmit()
		}
	}
	adm, err = a.Admission(admitCtx)
	if err != nil {
		if shouldBound && hasCapDeadline && ctx.Err() == nil && errors.Is(context.Cause(admitCtx), ErrCapacityWindowExpired) {
			return nil, true, nil
		}
		return nil, false, err
	}
	if shouldBound && hasCapDeadline && !nowFn().Before(capDeadline) {
		return nil, true, nil
	}
	return adm, false, nil
}
