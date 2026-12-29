package providerretry

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestCapacityWindowExpiryPreservesCapacityFaultBodyOverLater429Body(t *testing.T) {
	t0 := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	clk := newFakeClock(t0)
	policy := capacityTestPolicy(clk).BindCapacitySchedule(CapacityRetrySchedule{
		WindowMs:         10_000,
		InitialBackoffMs: 1_000,
		MaxBackoffMs:     2_000,
	})
	gate := NewProviderRateGate("fixture", ProviderRatePolicy{
		RequestsPerMinute: 60,
		Adaptive:          true,
	}, clk.Now, clk.Sleep)
	policy = policy.BindRateGate(gate)

	calls := 0
	attempt := ProviderAttempt{
		ProviderID: "fixture",
		Model:      "m",
		Policy:     policy,
		Send: func(context.Context) (*http.Response, error) {
			calls++
			if calls == 1 {
				return &http.Response{
					StatusCode: http.StatusServiceUnavailable,
					Header:     http.Header{},
					Body:       io.NopCloser(strings.NewReader("overloaded-503-body")),
				}, nil
			}
			clk.Advance(20 * time.Second)
			return &http.Response{
				StatusCode: http.StatusTooManyRequests,
				Header:     http.Header{"Retry-After": {"0"}},
				Body:       io.NopCloser(strings.NewReader("rate-limited-429-body")),
			}, nil
		},
	}

	ctx := WithDeliveryBudget(t.Context(), WithBudgetClock(clk.Now), WithCapacityWindow(10*time.Second))
	err := runProviderAttemptsErr(ctx, attempt)
	if err == nil {
		t.Fatal("expected capacity exhaustion error, got nil")
	}
	msg := err.Error()
	if !strings.Contains(msg, "overloaded-503-body") {
		t.Fatalf("exhausted capacity error lost its 503 body: %v", err)
	}
	if strings.Contains(msg, "rate-limited-429-body") {
		t.Fatalf("exhausted capacity error mixed in later 429 body: %v", err)
	}
}
