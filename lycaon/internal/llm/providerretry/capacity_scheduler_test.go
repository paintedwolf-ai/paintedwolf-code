package providerretry

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptrace"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/llm/failure"
)

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock(start time.Time) *fakeClock {
	return &fakeClock{now: start}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func (c *fakeClock) Sleep(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if deadline, ok := ctx.Deadline(); ok {
		now := c.Now()
		if !now.Add(d).Before(deadline) {
			c.Advance(max(0, deadline.Sub(now)))
			return context.DeadlineExceeded
		}
	}
	c.Advance(d)
	return ctx.Err()
}

func zeroJitter(time.Duration) time.Duration { return 0 }

func runProviderAttemptsErr(ctx context.Context, attempt ProviderAttempt) error {
	resp, err := RunProviderAttempts(ctx, attempt)
	if resp != nil {
		_ = resp.Body.Close()
	}
	return err
}

func capacityTestPolicy(clk *fakeClock, statuses ...int) ProviderHTTPRetry {
	if len(statuses) == 0 {
		statuses = []int{http.StatusServiceUnavailable}
	}
	return ProviderHTTPRetry{
		MaxRetries:  2,
		MaxWaitMs:   60000,
		BackoffMs:   []int{1000, 2000},
		Statuses:    []int{http.StatusTooManyRequests, http.StatusInternalServerError},
		WaitHeaders: []string{"Retry-After"},
		Capacity: &ProviderCapacityMapping{
			Statuses:    statuses,
			WaitHeaders: []string{"Retry-After", "retry-after-ms"},
		},
	}.BindCapacitySchedule(CapacityRetrySchedule{WindowMs: 300_000, InitialBackoffMs: 2000, MaxBackoffMs: 60_000}).
		BindClockAndSleep(clk.Now, clk.Sleep, zeroJitter)
}

func markWrite(ctx context.Context) {
	if trace := httptrace.ContextClientTrace(ctx); trace != nil && trace.WroteRequest != nil {
		trace.WroteRequest(httptrace.WroteRequestInfo{})
	}
}

// Acceptance boundary check: zero jitter, instantaneous 503s, recovery at t=90s
// produces sends at 0, 2, 6, 14, 30, 62, 122s -> exactly 7 writes.
func TestCapacityScheduler90sOutageExactSchedule(t *testing.T) {
	t0 := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	clk := newFakeClock(t0)
	policy := capacityTestPolicy(clk)

	var sendOffsets []time.Duration
	var observed []RetryAttempt
	ctx := WithRetryObserver(WithDeliveryBudget(t.Context(), WithBudgetClock(clk.Now), WithCapacityWindow(5*time.Minute)), func(a RetryAttempt) {
		observed = append(observed, a)
	})

	resp, err := RunProviderAttempts(ctx, ProviderAttempt{
		ProviderID: "opaque-route-99",
		Model:      "opaque-model-7",
		Policy:     policy,
		Send: func(sendCtx context.Context) (*http.Response, error) {
			markWrite(sendCtx)
			elapsed := clk.Now().Sub(t0)
			sendOffsets = append(sendOffsets, elapsed)
			if elapsed < 90*time.Second {
				return &http.Response{StatusCode: http.StatusServiceUnavailable, Header: http.Header{}, Body: http.NoBody}, nil
			}
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: http.NoBody}, nil
		},
	})
	if err != nil {
		t.Fatalf("RunProviderAttempts: %v", err)
	}
	_ = resp.Body.Close()

	wantOffsets := []time.Duration{
		0 * time.Second,
		2 * time.Second,
		6 * time.Second,
		14 * time.Second,
		30 * time.Second,
		62 * time.Second,
		122 * time.Second,
	}
	if !slices.Equal(sendOffsets, wantOffsets) {
		t.Fatalf("send offsets = %v, want %v", sendOffsets, wantOffsets)
	}
	if len(observed) != 6 {
		t.Fatalf("observed retries = %d, want 6", len(observed))
	}
	for i, obs := range observed {
		if obs.Reason != RetryReasonCapacity {
			t.Fatalf("observed[%d].Reason = %q, want capacity", i, obs.Reason)
		}
		if obs.MaxAttempts != 0 {
			t.Fatalf("observed[%d].MaxAttempts = %d, want 0 (time-bounded)", i, obs.MaxAttempts)
		}
		if obs.Delivery.Writes != i+1 {
			t.Fatalf("observed[%d].Delivery.Writes = %d, want %d", i, obs.Delivery.Writes, i+1)
		}
	}
}

func TestCapacitySchedulerPersistentOverloadStopsBeforeExpiry(t *testing.T) {
	t0 := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	clk := newFakeClock(t0)
	policy := capacityTestPolicy(clk, http.StatusServiceUnavailable, HTTPStatusAnthropicOverloaded)

	var sendOffsets []time.Duration
	ctx := WithDeliveryBudget(t.Context(), WithBudgetClock(clk.Now), WithCapacityWindow(5*time.Minute))

	err := runProviderAttemptsErr(ctx, ProviderAttempt{
		ProviderID: "opaque-route-99",
		Model:      "opaque-model-7",
		Policy:     policy,
		Send: func(sendCtx context.Context) (*http.Response, error) {
			markWrite(sendCtx)
			sendOffsets = append(sendOffsets, clk.Now().Sub(t0))
			return &http.Response{StatusCode: HTTPStatusAnthropicOverloaded, Header: http.Header{}, Body: http.NoBody}, nil
		},
	})
	overloaded, ok := failure.AsProviderOverloaded(err)
	if !ok {
		t.Fatalf("err = %v, want ProviderOverloadedError", err)
	}
	// Sends at 0, 2, 6, 14, 30, 62, 122, 182, 242s. Next would be 302s >= 300s -> stop!
	wantOffsets := []time.Duration{
		0, 2 * time.Second, 6 * time.Second, 14 * time.Second, 30 * time.Second,
		62 * time.Second, 122 * time.Second, 182 * time.Second, 242 * time.Second,
	}
	if !slices.Equal(sendOffsets, wantOffsets) {
		t.Fatalf("send offsets = %v, want %v", sendOffsets, wantOffsets)
	}
	if overloaded.Attempts != len(wantOffsets) {
		t.Fatalf("Attempts = %d, want %d", overloaded.Attempts, len(wantOffsets))
	}
	if overloaded.RetryAfter != 60*time.Second {
		t.Fatalf("RetryAfter = %v, want 60s", overloaded.RetryAfter)
	}
}

func TestCapacitySchedulerRetryAfterFormatsMalformedAndBeyondBudget(t *testing.T) {
	t.Run("delta seconds above 60s acts as lower bound", func(t *testing.T) {
		t0 := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
		clk := newFakeClock(t0)
		policy := capacityTestPolicy(clk)
		var sendOffsets []time.Duration
		ctx := WithDeliveryBudget(t.Context(), WithBudgetClock(clk.Now), WithCapacityWindow(5*time.Minute))
		resp, err := RunProviderAttempts(ctx, ProviderAttempt{
			ProviderID: "r", Model: "m", Policy: policy,
			Send: func(sendCtx context.Context) (*http.Response, error) {
				markWrite(sendCtx)
				sendOffsets = append(sendOffsets, clk.Now().Sub(t0))
				if len(sendOffsets) == 1 {
					return &http.Response{StatusCode: 503, Header: http.Header{"Retry-After": {"75"}}, Body: http.NoBody}, nil
				}
				return &http.Response{StatusCode: 200, Header: http.Header{}, Body: http.NoBody}, nil
			},
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		_ = resp.Body.Close()
		if !slices.Equal(sendOffsets, []time.Duration{0, 75 * time.Second}) {
			t.Fatalf("sendOffsets = %v, want [0s 1m15s]", sendOffsets)
		}
	})

	t.Run("HTTP date format uses clock", func(t *testing.T) {
		t0 := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
		clk := newFakeClock(t0)
		policy := capacityTestPolicy(clk)
		var sendOffsets []time.Duration
		ctx := WithDeliveryBudget(t.Context(), WithBudgetClock(clk.Now), WithCapacityWindow(5*time.Minute))
		httpDate := t0.Add(45 * time.Second).Format(http.TimeFormat)
		resp, err := RunProviderAttempts(ctx, ProviderAttempt{
			ProviderID: "r", Model: "m", Policy: policy,
			Send: func(sendCtx context.Context) (*http.Response, error) {
				markWrite(sendCtx)
				sendOffsets = append(sendOffsets, clk.Now().Sub(t0))
				if len(sendOffsets) == 1 {
					return &http.Response{StatusCode: 503, Header: http.Header{"Retry-After": {httpDate}}, Body: http.NoBody}, nil
				}
				return &http.Response{StatusCode: 200, Header: http.Header{}, Body: http.NoBody}, nil
			},
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		_ = resp.Body.Close()
		if !slices.Equal(sendOffsets, []time.Duration{0, 45 * time.Second}) {
			t.Fatalf("sendOffsets = %v, want [0s 45s]", sendOffsets)
		}
	})

	t.Run("malformed Retry-After falls back to exponential backoff", func(t *testing.T) {
		t0 := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
		clk := newFakeClock(t0)
		policy := capacityTestPolicy(clk)
		var sendOffsets []time.Duration
		ctx := WithDeliveryBudget(t.Context(), WithBudgetClock(clk.Now), WithCapacityWindow(5*time.Minute))
		resp, err := RunProviderAttempts(ctx, ProviderAttempt{
			ProviderID: "r", Model: "m", Policy: policy,
			Send: func(sendCtx context.Context) (*http.Response, error) {
				markWrite(sendCtx)
				sendOffsets = append(sendOffsets, clk.Now().Sub(t0))
				if len(sendOffsets) == 1 {
					return &http.Response{StatusCode: 503, Header: http.Header{"Retry-After": {"not-a-date-or-int"}}, Body: http.NoBody}, nil
				}
				return &http.Response{StatusCode: 200, Header: http.Header{}, Body: http.NoBody}, nil
			},
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		_ = resp.Body.Close()
		if !slices.Equal(sendOffsets, []time.Duration{0, 2 * time.Second}) {
			t.Fatalf("sendOffsets = %v, want [0s 2s]", sendOffsets)
		}
	})

	t.Run("Retry-After beyond remaining budget returns immediately with RetryAfter", func(t *testing.T) {
		t0 := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
		clk := newFakeClock(t0)
		policy := capacityTestPolicy(clk)
		writes := 0
		ctx := WithDeliveryBudget(t.Context(), WithBudgetClock(clk.Now), WithCapacityWindow(5*time.Minute))
		err := runProviderAttemptsErr(ctx, ProviderAttempt{
			ProviderID: "r", Model: "m", Policy: policy,
			Send: func(sendCtx context.Context) (*http.Response, error) {
				markWrite(sendCtx)
				writes++
				return &http.Response{StatusCode: 503, Header: http.Header{"Retry-After": {"300"}}, Body: http.NoBody}, nil
			},
		})
		overloaded, ok := failure.AsProviderOverloaded(err)
		if !ok {
			t.Fatalf("err = %v, want ProviderOverloadedError", err)
		}
		if writes != 1 {
			t.Fatalf("writes = %d, want 1", writes)
		}
		if overloaded.RetryAfter != 300*time.Second {
			t.Fatalf("RetryAfter = %v, want 300s", overloaded.RetryAfter)
		}
		if clk.Now().Sub(t0) != 0 {
			t.Fatalf("clock advanced %v; must not sleep when Retry-After >= remaining budget", clk.Now().Sub(t0))
		}
	})
}

func TestCapacitySchedulerShortCallerLimitAndMixedRateLimitSequence(t *testing.T) {
	t.Run("short caller limit caps capacity window", func(t *testing.T) {
		t0 := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
		clk := newFakeClock(t0)
		policy := capacityTestPolicy(clk)
		var sendOffsets []time.Duration
		ctx := WithDeliveryBudget(t.Context(), WithBudgetClock(clk.Now), WithCapacityWindow(5*time.Minute), WithCallerLimit(10*time.Second))
		err := runProviderAttemptsErr(ctx, ProviderAttempt{
			ProviderID: "r", Model: "m", Policy: policy,
			Send: func(sendCtx context.Context) (*http.Response, error) {
				markWrite(sendCtx)
				sendOffsets = append(sendOffsets, clk.Now().Sub(t0))
				return &http.Response{StatusCode: 503, Header: http.Header{}, Body: http.NoBody}, nil
			},
		})
		if _, ok := failure.AsProviderOverloaded(err); !ok {
			t.Fatalf("err = %v, want ProviderOverloadedError", err)
		}
		// Sends at 0, 2, 6s; next would be 14s >= 10s caller limit -> stop.
		if !slices.Equal(sendOffsets, []time.Duration{0, 2 * time.Second, 6 * time.Second}) {
			t.Fatalf("sendOffsets = %v, want [0s 2s 6s]", sendOffsets)
		}
	})

	t.Run("mixed 429 and 503 preserve distinct budgets and continuous write count", func(t *testing.T) {
		t0 := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
		clk := newFakeClock(t0)
		policy := capacityTestPolicy(clk)
		statuses := []int{429, 503, 429, 503, 200}
		idx := 0
		var reasons []RetryReason
		ctx := WithRetryObserver(WithDeliveryBudget(t.Context(), WithBudgetClock(clk.Now), WithCapacityWindow(5*time.Minute)), func(a RetryAttempt) {
			reasons = append(reasons, a.Reason)
		})
		resp, err := RunProviderAttempts(ctx, ProviderAttempt{
			ProviderID: "r", Model: "m", Policy: policy,
			Send: func(sendCtx context.Context) (*http.Response, error) {
				markWrite(sendCtx)
				code := statuses[idx]
				idx++
				return &http.Response{StatusCode: code, Header: http.Header{}, Body: http.NoBody}, nil
			},
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		_ = resp.Body.Close()
		if idx != 5 {
			t.Fatalf("writes = %d, want 5", idx)
		}
		wantReasons := []RetryReason{RetryReasonStatus, RetryReasonCapacity, RetryReasonStatus, RetryReasonCapacity}
		if !slices.Equal(reasons, wantReasons) {
			t.Fatalf("reasons = %v, want %v", reasons, wantReasons)
		}
	})
}

func TestCapacitySchedulerRefusalAndCancellationStopImmediately(t *testing.T) {
	t.Run("permanent refusal stops with zero further sends", func(t *testing.T) {
		t0 := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
		clk := newFakeClock(t0)
		policy := capacityTestPolicy(clk)
		writes := 0
		err := runProviderAttemptsErr(t.Context(), ProviderAttempt{
			ProviderID: "r", Model: "m", Policy: policy,
			Send: func(sendCtx context.Context) (*http.Response, error) {
				markWrite(sendCtx)
				writes++
				return &http.Response{StatusCode: http.StatusUnauthorized, Header: http.Header{}, Body: http.NoBody}, nil
			},
		})
		if err == nil || writes != 1 {
			t.Fatalf("writes=%d err=%v, want 1 write and error", writes, err)
		}
	})

	t.Run("canceled backoff stops immediately with zero further sends", func(t *testing.T) {
		t0 := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
		clk := newFakeClock(t0)
		ctx, cancel := context.WithCancel(t.Context())
		policy := capacityTestPolicy(clk).BindClockAndSleep(clk.Now, func(sleepCtx context.Context, _ time.Duration) error {
			cancel()
			return sleepCtx.Err()
		}, zeroJitter)
		writes := 0
		err := runProviderAttemptsErr(ctx, ProviderAttempt{
			ProviderID: "r", Model: "m", Policy: policy,
			Send: func(sendCtx context.Context) (*http.Response, error) {
				markWrite(sendCtx)
				writes++
				return &http.Response{StatusCode: 503, Header: http.Header{}, Body: http.NoBody}, nil
			},
		})
		if !errors.Is(err, context.Canceled) || writes != 1 {
			t.Fatalf("writes=%d err=%v, want 1 write and context.Canceled", writes, err)
		}
	})
}

type blockingReacquireLease struct {
	released   int
	reacquired int
	held       bool
	block      func(ctx context.Context) error
}

func (l *blockingReacquireLease) ReleaseForWait() {
	l.released++
	l.held = false
}

func (l *blockingReacquireLease) ReacquireAfterWait(ctx context.Context) error {
	l.reacquired++
	if l.block != nil {
		if err := l.block(ctx); err != nil {
			return err
		}
	}
	l.held = true
	return nil
}

func TestCapacitySchedulerBusyReacquirePastExpiryReturnsPromptlyWithoutSendOrLeak(t *testing.T) {
	t0 := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	clk := newFakeClock(t0)
	policy := capacityTestPolicy(clk).BindCapacitySchedule(CapacityRetrySchedule{
		WindowMs:         50,
		InitialBackoffMs: 10,
		MaxBackoffMs:     20,
	})
	lease := &blockingReacquireLease{
		held: true,
		block: func(reacquireCtx context.Context) error {
			// Verify reacquireCtx is bounded by remaining capacity window (~40ms), not unbounded.
			if _, ok := reacquireCtx.Deadline(); !ok {
				t.Error("ReacquireAfterWait context must carry capacity deadline bound")
			}
			<-reacquireCtx.Done()
			return reacquireCtx.Err()
		},
	}
	ctx := WithDispatchLease(WithDeliveryBudget(t.Context(), WithBudgetClock(clk.Now), WithCapacityWindow(50*time.Millisecond)), lease)
	writes := 0
	err := runProviderAttemptsErr(ctx, ProviderAttempt{
		ProviderID: "r", Model: "m", Policy: policy,
		Send: func(sendCtx context.Context) (*http.Response, error) {
			markWrite(sendCtx)
			writes++
			return &http.Response{StatusCode: 503, Header: http.Header{}, Body: http.NoBody}, nil
		},
	})
	if _, ok := failure.AsProviderOverloaded(err); !ok {
		t.Fatalf("err = %v, want ProviderOverloadedError", err)
	}
	if writes != 1 {
		t.Fatalf("writes = %d, want 1 (must not send after busy reacquire expires)", writes)
	}
	if lease.held {
		t.Fatal("dispatch lease leaked after reacquire expiry")
	}
	if lease.released != 1 || lease.reacquired != 1 {
		t.Fatalf("lease released=%d reacquired=%d, want 1/1", lease.released, lease.reacquired)
	}
}

func TestCapacitySchedulerRateWaitCrossingExpiryReturnsWithoutSend(t *testing.T) {
	t0 := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	clk := newFakeClock(t0)
	gate := NewProviderRateGate("")
	gate.now = clk.Now
	gate.jitter = func(window int) int { return window }
	gate.sleep = func(sleepCtx context.Context, d time.Duration) error {
		if deadline, ok := sleepCtx.Deadline(); ok {
			// Simulate the peer-imposed rate wait crossing the bounded admission deadline.
			remaining := time.Until(deadline)
			if remaining > 0 {
				<-sleepCtx.Done()
			}
			return sleepCtx.Err()
		}
		return clk.Sleep(sleepCtx, d)
	}

	policy := ProviderHTTPRetry{
		RateLimit: &ProviderRatePolicy{
			Adaptive:          true,
			Scope:             "provider",
			InitialMs:         100,
			MaxBackoffMs:      1000,
			RecoverySuccesses: 2,
		},
		MaxRetries:  1,
		MaxWaitMs:   1000,
		BackoffMs:   []int{10},
		Statuses:    []int{http.StatusTooManyRequests},
		WaitHeaders: []string{"Retry-After"},
		Capacity: &ProviderCapacityMapping{
			Statuses:    []int{http.StatusServiceUnavailable},
			WaitHeaders: []string{"Retry-After"},
		},
	}.BindRateGate(gate, "opaque-origin").
		BindCapacitySchedule(CapacityRetrySchedule{
			WindowMs:         40,
			InitialBackoffMs: 10,
			MaxBackoffMs:     20,
		}).
		BindClockAndSleep(clk.Now, clk.Sleep, zeroJitter)

	writes := 0
	ctx := WithDeliveryBudget(t.Context(), WithBudgetClock(clk.Now), WithCapacityWindow(40*time.Millisecond))
	err := runProviderAttemptsErr(ctx, ProviderAttempt{
		ProviderID: "r",
		Model:      "m",
		Policy:     policy,
		Send: func(sendCtx context.Context) (*http.Response, error) {
			markWrite(sendCtx)
			writes++
			// Immediately after the 503 write, a peer imposes a 200ms rate-limit cooldown
			// on the shared rate gate that crosses our remaining 30ms capacity window.
			peerAdm, admErr := (ProviderAttempt{ProviderID: "r", Model: "m", Policy: policy}).Admission(t.Context())
			if admErr != nil {
				t.Errorf("peer admission: %v", admErr)
			}
			if limErr := peerAdm.Limited(t.Context(), http.Header{"Retry-After": {"1"}}, policy); limErr != nil {
				t.Errorf("peer limited: %v", limErr)
			}
			return &http.Response{StatusCode: http.StatusServiceUnavailable, Header: http.Header{}, Body: http.NoBody}, nil
		},
	})
	if _, ok := failure.AsProviderOverloaded(err); !ok {
		t.Fatalf("err = %v, want ProviderOverloadedError when peer rate wait crosses capacity expiry", err)
	}
	if writes != 1 {
		t.Fatalf("writes = %d, want 1 (must not send after rate-gate wait crosses capacity expiry)", writes)
	}
}

func TestCapacitySchedulerPreservesDistinctAdmissionErrorAndMixed503Then429Bound(t *testing.T) {
	t.Run("distinct non-timeout admission error is preserved after capacity fault", func(t *testing.T) {
		t0 := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
		clk := newFakeClock(t0)
		gate := NewProviderRateGate("")
		gate.now = clk.Now
		gate.jitter = func(window int) int { return window }
		sentinel := errors.New("rate state storage corrupted")
		sleepCalls := 0
		gate.sleep = func(context.Context, time.Duration) error {
			sleepCalls++
			return sentinel
		}

		policy := ProviderHTTPRetry{
			RateLimit: &ProviderRatePolicy{
				Adaptive:          true,
				Scope:             "provider",
				InitialMs:         10,
				MaxBackoffMs:      100,
				RecoverySuccesses: 2,
			},
			MaxRetries:  1,
			MaxWaitMs:   1000,
			BackoffMs:   []int{10},
			Statuses:    []int{http.StatusTooManyRequests},
			WaitHeaders: []string{"Retry-After"},
			Capacity: &ProviderCapacityMapping{
				Statuses:    []int{http.StatusServiceUnavailable},
				WaitHeaders: []string{"Retry-After"},
			},
		}.BindRateGate(gate, "origin-err").
			BindCapacitySchedule(CapacityRetrySchedule{WindowMs: 500, InitialBackoffMs: 10, MaxBackoffMs: 20}).
			BindClockAndSleep(clk.Now, clk.Sleep, zeroJitter)

		writes := 0
		ctx := WithDeliveryBudget(t.Context(), WithBudgetClock(clk.Now), WithCapacityWindow(500*time.Millisecond))
		err := runProviderAttemptsErr(ctx, ProviderAttempt{
			ProviderID: "r", Model: "m", Policy: policy,
			Send: func(sendCtx context.Context) (*http.Response, error) {
				markWrite(sendCtx)
				writes++
				peerAdm, _ := (ProviderAttempt{ProviderID: "r", Model: "m", Policy: policy}).Admission(t.Context())
				_ = peerAdm.Limited(t.Context(), http.Header{"Retry-After": {"1"}}, policy)
				return &http.Response{StatusCode: http.StatusServiceUnavailable, Header: http.Header{}, Body: http.NoBody}, nil
			},
		})
		if !errors.Is(err, sentinel) {
			t.Fatalf("err = %v, want distinct admission error %v", err, sentinel)
		}
		if writes != 1 || sleepCalls != 1 {
			t.Fatalf("writes=%d sleepCalls=%d, want 1/1", writes, sleepCalls)
		}
	})

	t.Run("mixed 503 then 429 delayed retry retains capacity bound", func(t *testing.T) {
		t0 := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
		clk := newFakeClock(t0)
		gate := NewProviderRateGate("")
		gate.now = clk.Now
		gate.jitter = func(window int) int { return window }
		gate.sleep = func(sleepCtx context.Context, d time.Duration) error {
			if deadline, ok := sleepCtx.Deadline(); ok && time.Until(deadline) > 0 {
				<-sleepCtx.Done()
				return sleepCtx.Err()
			}
			return clk.Sleep(sleepCtx, d)
		}

		policy := ProviderHTTPRetry{
			RateLimit: &ProviderRatePolicy{
				Adaptive:          true,
				Scope:             "provider",
				InitialMs:         100,
				MaxBackoffMs:      1000,
				RecoverySuccesses: 2,
			},
			MaxRetries:  2,
			MaxWaitMs:   1000,
			BackoffMs:   []int{10, 10},
			Statuses:    []int{http.StatusTooManyRequests},
			WaitHeaders: []string{"Retry-After"},
			Capacity: &ProviderCapacityMapping{
				Statuses:    []int{http.StatusServiceUnavailable},
				WaitHeaders: []string{"Retry-After"},
			},
		}.BindRateGate(gate, "origin-mixed").
			BindCapacitySchedule(CapacityRetrySchedule{WindowMs: 40, InitialBackoffMs: 10, MaxBackoffMs: 20}).
			BindClockAndSleep(clk.Now, clk.Sleep, zeroJitter)

		writes := 0
		ctx := WithDeliveryBudget(t.Context(), WithBudgetClock(clk.Now), WithCapacityWindow(40*time.Millisecond))
		err := runProviderAttemptsErr(ctx, ProviderAttempt{
			ProviderID: "r", Model: "m", Policy: policy,
			Send: func(sendCtx context.Context) (*http.Response, error) {
				markWrite(sendCtx)
				writes++
				if writes == 1 {
					return &http.Response{StatusCode: http.StatusServiceUnavailable, Header: http.Header{}, Body: http.NoBody}, nil
				}
				return &http.Response{StatusCode: http.StatusTooManyRequests, Header: http.Header{"Retry-After": {"1"}}, Body: http.NoBody}, nil
			},
		})
		if _, ok := failure.AsProviderOverloaded(err); !ok {
			t.Fatalf("err = %v, want ProviderOverloadedError when 503->429 delayed retry crosses capacity window", err)
		}
		if writes != 2 {
			t.Fatalf("writes = %d, want 2 (503 + 429; delayed retry must not send past capacity expiry)", writes)
		}
	})
}

func TestCapacitySchedulerMixed503ThenNonAdaptive429Bound(t *testing.T) {
	t.Run("mixed 503 then non-adaptive 429 with long Retry-After terminates promptly without late reacquire or stale Retry-After", func(t *testing.T) {
		t0 := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
		clk := newFakeClock(t0)
		lease := &blockingReacquireLease{held: true}
		policy := ProviderHTTPRetry{
			RateLimit: &ProviderRatePolicy{
				Adaptive:          false,
				Scope:             "provider",
				InitialMs:         100,
				MaxBackoffMs:      1000,
				RecoverySuccesses: 2,
			},
			MaxRetries:  2,
			MaxWaitMs:   60000,
			BackoffMs:   []int{10, 20},
			Statuses:    []int{http.StatusTooManyRequests},
			WaitHeaders: []string{"Retry-After"},
			Capacity: &ProviderCapacityMapping{
				Statuses:    []int{http.StatusServiceUnavailable},
				WaitHeaders: []string{"Retry-After"},
			},
		}.BindCapacitySchedule(CapacityRetrySchedule{
			WindowMs:         50,
			InitialBackoffMs: 10,
			MaxBackoffMs:     20,
		}).BindClockAndSleep(clk.Now, clk.Sleep, zeroJitter)

		writes := 0
		ctx := WithDispatchLease(WithDeliveryBudget(t.Context(), WithBudgetClock(clk.Now), WithCapacityWindow(50*time.Millisecond)), lease)
		err := runProviderAttemptsErr(ctx, ProviderAttempt{
			ProviderID: "r", Model: "m", Policy: policy,
			Send: func(sendCtx context.Context) (*http.Response, error) {
				markWrite(sendCtx)
				writes++
				if writes == 1 {
					return &http.Response{StatusCode: http.StatusServiceUnavailable, Header: http.Header{}, Body: http.NoBody}, nil
				}
				return &http.Response{StatusCode: http.StatusTooManyRequests, Header: http.Header{"Retry-After": {"120"}}, Body: http.NoBody}, nil
			},
		})
		rateErr, ok := failure.AsProviderRateLimited(err)
		if !ok {
			t.Fatalf("err = %v, want ProviderRateLimitedError with 429's own Retry-After", err)
		}
		if rateErr.RetryAfter != 120*time.Second {
			t.Fatalf("RetryAfter = %v, want 120s (429's own Retry-After)", rateErr.RetryAfter)
		}
		if writes != 2 {
			t.Fatalf("writes = %d, want 2 (no late write after non-adaptive 429 crosses capacity expiry)", writes)
		}
		if clk.Now().Sub(t0) != 10*time.Millisecond {
			t.Fatalf("clock advanced %v, want 10ms (must not sleep 120s past capacity expiry)", clk.Now().Sub(t0))
		}
		if lease.reacquired != 1 {
			t.Fatalf("lease.reacquired = %d, want 1 (no late reacquire after 429)", lease.reacquired)
		}
	})
}
