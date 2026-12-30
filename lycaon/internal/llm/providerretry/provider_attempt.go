// Package providerretry coordinates classified HTTP retries, shared rate admission, and transport failure records.
package providerretry

import (
	"context"
	"errors"
	"io"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/lycaon/lycaon/internal/httpclient"
)

const providerErrorBodyLimit = 1 << 20

// ProviderAttempt is one reissuable provider request.
type ProviderAttempt struct {
	// ProviderID names the instance for the exhausted error.
	ProviderID string
	// Model names the requested model.
	Model string
	// RefusalCodes identify structured model refusals.
	RefusalCodes []string
	Policy       ProviderHTTPRetry
	// Send rebuilds the request with this context.
	Send func(ctx context.Context) (*http.Response, error)
	// Describe formats structured response failures.
	Describe func(status int, body []byte) error
}

// RunProviderAttempts returns the first success or final fault.
func RunProviderAttempts(ctx context.Context, a ProviderAttempt) (*http.Response, error) {
	nowFn := a.Policy.now
	budget := RequestDeliveryBudget(ctx, nowFn)
	var lastCapBody []byte
	retries := 0
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		admission, capExpired, err := a.AdmitWithinCapacity(ctx, budget)
		if err != nil {
			return nil, err
		}
		if capExpired {
			lastCapFault, lastCapRetryAfter, hadCapFault := budget.CapacityFaultState()
			if !hadCapFault {
				return nil, ExhaustedHTTPError(a.ProviderID, a.Model, http.StatusServiceUnavailable, budget.Attempts(), ErrCapacityWindowExpired)
			}
			return nil, a.exhaustedWithRetryAfter(lastCapFault, lastCapBody, budget.Attempts(), lastCapRetryAfter)
		}
		obsCtx, readObs := httpclient.Observe(ctx)
		var wroteThisAttempt atomic.Bool
		obsCtx = httpclient.WithRoundTripWaitHooks(
			obsCtx,
			func() {
				wroteThisAttempt.Store(true)
				ObserveWait(ctx, WaitEvent{
					Phase:  WaitPhaseAwaitingResponse,
					Writes: budget.Writes() + 1,
				})
			},
			func() {
				writes := budget.Writes()
				if wroteThisAttempt.Load() {
					writes++
				}
				ObserveWait(ctx, WaitEvent{
					Phase:  WaitPhaseCleared,
					Writes: writes,
				})
			},
		)
		started := nowFn()
		resp, err := a.Send(obsCtx)
		obs := readObs()
		finished := nowFn()
		fault := ClassifyAttempt(ctx, resp, obs, finished.Sub(started), err)
		fault.Delivery = budget.observeOutcomeAt(obs.Delivered(), resp != nil, finished)
		if fault.Kind == FaultNone {
			if err := admission.Succeeded(ctx); err != nil {
				_ = resp.Body.Close()
				return nil, err
			}
			return resp, nil
		}
		var attemptBody []byte
		if resp != nil {
			attemptBody, _ = io.ReadAll(io.LimitReader(resp.Body, providerErrorBodyLimit))
			_ = resp.Body.Close()
			fault = a.refineFault(fault, attemptBody)
		}
		if fault.Kind == FaultCanceled {
			return nil, fault.Err
		}
		// A pair-specific refusal is not retryable.
		if fault.Kind == FaultModelRefused {
			return nil, a.refused(fault, attemptBody)
		}
		if fault.Kind == FaultRateLimited && admission != nil {
			if err := admission.Limited(ctx, fault.Header, a.Policy); err != nil {
				return nil, err
			}
			if admission.policy.Adaptive {
				continue
			}
		}
		if fault.Kind == FaultCapacity && !a.Policy.waitsForAvailability(fault) {
			delay, wakeAt, allowed, retryAfter := a.Policy.planCapacityRetry(ctx, budget, a.ProviderID, a.Model, fault)
			budget.NoteCapacityFault(fault, retryAfter)
			lastCapBody = attemptBody
			if !allowed {
				return nil, a.exhaustedWithRetryAfter(fault, attemptBody, budget.Attempts(), retryAfter)
			}
			expired, waitErr := a.Policy.WaitCapacityRetry(ctx, budget, a.ProviderID, a.Model, fault, delay, wakeAt)
			if waitErr != nil {
				return nil, waitErr
			}
			if expired {
				return nil, a.exhaustedWithRetryAfter(fault, attemptBody, budget.Attempts(), retryAfter)
			}
			continue
		}
		if !ShouldRetryFault(a.Policy, retries, fault) {
			return nil, a.exhausted(fault, attemptBody, budget.Attempts())
		}
		delay := WaitForFault(a.Policy, retries, fault)
		if a.Policy.waitsForAvailability(fault) && admission != nil {
			if err := admission.unavailable(ctx, delay); err != nil {
				return nil, err
			}
		}
		if waitErr := a.AwaitFaultWithLease(ctx, budget, retries, fault, delay); waitErr != nil {
			if errors.Is(waitErr, ErrCapacityWindowExpired) {
				return nil, a.exhausted(fault, attemptBody, budget.Attempts())
			}
			return nil, waitErr
		}
		retries++
	}
}

// ErrAdmissionClosed reports a single attempt withheld because the shared
// rate gate would make it wait; nothing was sent.
var ErrAdmissionClosed = errors.New("provider rate admission closed")

// RunSingleAttempt sends a request that must not wait or repeat. It takes rate
// admission only when the shared gate is open, reports the outcome to that
// gate, and never retries or reserves a capacity wakeup. Faults come back
// typed, so a capacity status is a ProviderOverloadedError.
func RunSingleAttempt(ctx context.Context, a ProviderAttempt) (*http.Response, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	admission, delay, err := a.tryAdmission(ctx)
	if err != nil {
		return nil, err
	}
	if delay > 0 {
		return nil, ErrAdmissionClosed
	}
	obsCtx, readObs := httpclient.Observe(ctx)
	started := a.Policy.now()
	resp, err := a.Send(obsCtx)
	fault := ClassifyAttempt(ctx, resp, readObs(), a.Policy.now().Sub(started), err)
	if fault.Kind == FaultNone {
		if err := admission.Succeeded(ctx); err != nil {
			_ = resp.Body.Close()
			return nil, err
		}
		return resp, nil
	}
	var body []byte
	if resp != nil {
		body, _ = io.ReadAll(io.LimitReader(resp.Body, providerErrorBodyLimit))
		_ = resp.Body.Close()
		fault = a.refineFault(fault, body)
	}
	if fault.Kind == FaultCanceled {
		return nil, fault.Err
	}
	if fault.Kind == FaultModelRefused {
		return nil, a.refused(fault, body)
	}
	if fault.Kind == FaultRateLimited {
		if err := admission.Limited(ctx, fault.Header, a.Policy); err != nil {
			return nil, err
		}
	}
	return nil, a.exhausted(fault, body, 1)
}

// AwaitFaultWithLease checks the capacity deadline, observes, sleeps, and
// reacquires scarce dispatch resources using the single resolved delay.
// Both HTTP and SDK-backed provider loops share this path so jitter is never
// drawn twice and lease reacquisition is bounded consistently after a capacity fault.
func (a ProviderAttempt) AwaitFaultWithLease(ctx context.Context, budget *DeliveryBudget, retries int, fault Fault, delay time.Duration) error {
	nowFn := a.Policy.now
	_, _, hasCapFault := budget.CapacityFaultState()
	var capDeadline time.Time
	var hasCapDeadline bool
	if hasCapFault {
		now := nowFn()
		capDeadline, hasCapDeadline = budget.effectiveCapacityDeadline(ctx, a.Policy.CapacitySchedule().Window(), now)
		if hasCapDeadline && !now.Add(delay).Before(capDeadline) {
			return ErrCapacityWindowExpired
		}
	}
	next := retries + 2
	if fault.Delivery.Attempts != 0 {
		next = fault.Delivery.Attempts + 1
	}
	ObserveRetry(ctx, RetryAttempt{
		Delivery:    fault.Delivery,
		Attempt:     next,
		MaxAttempts: maxAttemptsForFault(a.Policy, fault),
		Wait:        delay,
		Status:      fault.Status,
		Reason:      retryReasonForFault(fault),
		Silence:     silenceOf(fault),
		NextRetryAt: nowFn().Add(delay),
	})
	lease := DispatchLeaseFromContext(ctx)
	if lease != nil {
		lease.ReleaseForWait()
	}
	if err := a.Policy.sleepFn()(ctx, delay); err != nil {
		return err
	}
	if hasCapFault && hasCapDeadline && !nowFn().Before(capDeadline) {
		return ErrCapacityWindowExpired
	}
	if lease != nil {
		reacquireCtx := ctx
		var cancelReacquire context.CancelFunc
		if hasCapFault && hasCapDeadline {
			remaining := capDeadline.Sub(nowFn())
			if remaining <= 0 {
				return ErrCapacityWindowExpired
			}
			reacquireCtx, cancelReacquire = context.WithDeadlineCause(ctx, time.Now().Add(remaining), ErrCapacityWindowExpired)
			defer cancelReacquire()
		}
		if err := lease.ReacquireAfterWait(reacquireCtx); err != nil {
			if hasCapFault && hasCapDeadline && ctx.Err() == nil && errors.Is(context.Cause(reacquireCtx), ErrCapacityWindowExpired) {
				return ErrCapacityWindowExpired
			}
			return err
		}
	}
	if hasCapFault && hasCapDeadline && !nowFn().Before(capDeadline) {
		return ErrCapacityWindowExpired
	}
	return nil
}

// refineFault reads only structured refusal fields.
func (a ProviderAttempt) refineFault(fault Fault, body []byte) Fault {
	if fault.Kind != FaultStatus || len(a.RefusalCodes) == 0 {
		return fault
	}
	parsed, ok := ParseOpenAICompatError(body)
	if !ok || ModelRefusalEvidenceFor(fault.Status, parsed, a.RefusalCodes) == RefusalEvidenceNone {
		return fault
	}
	fault.Kind = FaultModelRefused
	return fault
}

func (a ProviderAttempt) refused(fault Fault, body []byte) error {
	parsed, _ := ParseOpenAICompatError(body)
	detail := ""
	if a.Describe != nil {
		if described := a.Describe(fault.Status, body); described != nil {
			detail = described.Error()
		}
	}
	return &ModelRefusedError{
		ProviderID: a.ProviderID,
		Model:      a.Model,
		Status:     fault.Status,
		Code:       parsed.Code,
		Detail:     detail,
		Evidence:   ModelRefusalEvidenceFor(fault.Status, parsed, a.RefusalCodes),
	}
}

func (a ProviderAttempt) exhausted(fault Fault, body []byte, attempts int) error {
	return a.exhaustedWithRetryAfter(fault, body, attempts, 0)
}

// ApplyRetryAfter populates RetryAfter on a typed exhausted HTTP error using
// an explicit delay or the fault's response headers.
func (p ProviderHTTPRetry) ApplyRetryAfter(err error, fault Fault, retryAfter time.Duration) {
	wait := retryAfter
	if wait <= 0 {
		waitHeaders := p.WaitHeaders
		if fault.Kind == FaultCapacity {
			waitHeaders = p.capacityWaitHeaders()
		}
		if parsed, ok := headerWaitAt(waitHeaders, fault.Header, p.now()); ok {
			wait = parsed
		}
	}
	if wait > 0 {
		declareRetryAfter(err, wait)
	}
}

func (a ProviderAttempt) exhaustedWithRetryAfter(fault Fault, body []byte, attempts int, retryAfter time.Duration) error {
	if fault.Transport() {
		return TransportFaultError(a.ProviderID, a.Model, fault, attempts)
	}
	var formatted error
	if a.Describe != nil {
		formatted = a.Describe(fault.Status, body)
	}
	err := ExhaustedHTTPError(a.ProviderID, a.Model, fault.Status, attempts, formatted)
	if rejected, ok := AsProviderRequestRejected(err); ok {
		rejected.responseBody = append([]byte(nil), body...)
	}
	a.Policy.ApplyRetryAfter(err, fault, retryAfter)
	return err
}
