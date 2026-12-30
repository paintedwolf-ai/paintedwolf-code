package providerretry

import (
	"context"
	"fmt"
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
	gate := NewProviderRateGate(t.TempDir())
	gate.now = clk.Now
	gate.jitter = func(int) int { return 0 }
	gate.sleep = clk.Sleep
	policy.RateLimit = &ProviderRatePolicy{
		Adaptive:          true,
		Scope:             "provider",
		InitialMs:         1000,
		MaxBackoffMs:      8000,
		RecoverySuccesses: 2,
	}
	policy = policy.BindRateGate(gate, "https://provider.example:443")

	calls := 0
	attempt := ProviderAttempt{
		ProviderID: "fixture",
		Model:      "m",
		Policy:     policy,
		Describe: func(status int, body []byte) error {
			return fmt.Errorf("status=%d body=%s", status, string(body))
		},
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
	if calls != 2 {
		t.Fatalf("send calls = %d, want 2 (initial 503 followed by 429)", calls)
	}
	msg := err.Error()
	if !strings.Contains(msg, "overloaded-503-body") {
		t.Fatalf("exhausted capacity error lost its 503 body: %v", err)
	}
	if strings.Contains(msg, "rate-limited-429-body") {
		t.Fatalf("exhausted capacity error mixed in later 429 body: %v", err)
	}
}
