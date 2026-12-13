package providerretry

import (
	"context"
	"log/slog"
	"time"
)

// RetryAttempt describes an upcoming provider retry.
type RetryAttempt struct {
	Delivery DeliveryProgress
	// Attempt is the 1-based index of the attempt about to run: the first retry
	// is attempt 2.
	Attempt int
	// MaxAttempts is zero while waiting without an attempt limit.
	MaxAttempts int
	// Wait is the backoff actually slept before this attempt.
	Wait time.Duration
	// Status is the HTTP status that triggered the retry, or 0 for a fault
	// that never carried one.
	Status int
	// Reason identifies the retry trigger.
	Reason RetryReason
	// Silence is how long the provider held the previous request without
	// answering. Zero for every reason other than a silent provider.
	Silence time.Duration
	// NextRetryAt is the host instant when the scheduled retry attempt will
	// wake. Zero when no timed backoff instant is scheduled.
	NextRetryAt time.Time
}

// RetryReason names why a request is being reissued.
type RetryReason string

const (
	RetryReasonStatus   RetryReason = "status"
	RetryReasonCapacity RetryReason = "capacity"
	RetryReasonHold     RetryReason = "hold"
	RetryReasonCooldown RetryReason = "cooldown"
	// RetryReasonUnreachable is a request that never reached the provider.
	RetryReasonUnreachable RetryReason = "unreachable"
	// RetryReasonSilent is a delivered request the provider never answered.
	RetryReasonSilent RetryReason = "silent"
	// RetryReasonEmptyCompletion is a terminal response without usable output.
	RetryReasonEmptyCompletion RetryReason = "empty_completion"
	// RetryReasonInterrupted is a response that failed after headers arrived.
	RetryReasonInterrupted RetryReason = "interrupted"
)

type retryObserverKey struct{}

// RetryObserver receives each retry as it is scheduled.
type RetryObserver func(RetryAttempt)

// WithRetryObserver installs a retry observer on ctx.
func WithRetryObserver(ctx context.Context, fn RetryObserver) context.Context {
	if fn == nil {
		return ctx
	}
	return context.WithValue(ctx, retryObserverKey{}, fn)
}

// ObserveRetry logs and reports a retry.
func ObserveRetry(ctx context.Context, a RetryAttempt) {
	slog.WarnContext(ctx, "llm provider retry",
		"attempt", a.Attempt,
		"max_attempts", a.MaxAttempts,
		"wait_ms", a.Wait.Milliseconds(),
		"status", a.Status,
		"reason", string(a.Reason),
		"elapsed_ms", a.Delivery.Elapsed.Milliseconds(),
		"request_writes", a.Delivery.Writes,
		"silence_ms", a.Silence.Milliseconds(),
	)
	fn, _ := ctx.Value(retryObserverKey{}).(RetryObserver)
	if fn == nil {
		return
	}
	fn(a)
}

// WaitPhase identifies the host-authoritative wait state of an in-flight
// provider attempt.
type WaitPhase string

const (
	// WaitPhaseCleared indicates response headers arrived or wait state ended.
	WaitPhaseCleared WaitPhase = ""
	// WaitPhaseAwaitingResponse indicates a request write completed on the wire
	// and the host is waiting for response headers.
	WaitPhaseAwaitingResponse WaitPhase = "awaiting_response"
)

// WaitEvent describes a transport-level wait transition within a logical call.
type WaitEvent struct {
	Phase  WaitPhase
	Writes int
}

type waitObserverKey struct{}

// WaitObserver receives transport-level wait transitions.
type WaitObserver func(WaitEvent)

// WithWaitObserver installs a wait observer on ctx.
func WithWaitObserver(ctx context.Context, fn WaitObserver) context.Context {
	if fn == nil {
		return ctx
	}
	return context.WithValue(ctx, waitObserverKey{}, fn)
}

// ObserveWait reports a transport-level wait transition if an observer is installed.
func ObserveWait(ctx context.Context, ev WaitEvent) {
	fn, _ := ctx.Value(waitObserverKey{}).(WaitObserver)
	if fn == nil {
		return
	}
	fn(ev)
}
