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
	now := time.Unix(1000, 0)
	origNow := nowFn
	nowFn = func() time.Time { return now }
	t.Cleanup(func() { nowFn = origNow })

	policy := ProviderHTTPRetry{
		MaxRetries: 4,
		BaseDelay:  Duration(time.Millisecond),
		MaxDelay:   Duration(time.Millisecond),
		Capacity: ProviderCapacityRetry{
			Enabled:     true,
			Window:      Duration(10 * time.Second),
			MaxAttempts: 5,
			BaseDelay:   Duration(time.Millisecond),
			MaxDelay:    Duration(time.Millisecond),
		},
		Rate: ProviderRatePolicy{
			Enabled:           true,
			Adaptive:          true,
			DefaultCooldown:   Duration(time.Millisecond),
			MinCooldown:       Duration(time.Millisecond),
			MaxCooldown:       Duration(time.Millisecond),
			RequestsPerMinute: 60,
			Burst:             10,
			MaxWait:           Duration(5 * time.Second),
		},
	}

	calls := 0
	attempt := ProviderAttempt{
		ProviderID: "fixture",
		Model:      "m",
		Policy:     policy,
		Send: func(context.Context) (*http.Response, error) {
			calls++
			if calls == 1 {
				// First attempt: capacity 503 with its own body.
				return &http.Response{
					StatusCode: http.StatusServiceUnavailable,
					Header:     http.Header{},
					Body:       io.NopCloser(strings.NewReader("overloaded-503-body")),
				}, nil
			}
			// Second attempt: 429 rate-limit with a different body, and advance past capacity window.
			now = now.Add(20 * time.Second)
			return &http.Response{
				StatusCode: http.StatusTooManyRequests,
				Header:     http.Header{"Retry-After": {"0"}},
				Body:       io.NopCloser(strings.NewReader("rate-limited-429-body")),
			}, nil
		},
	}

	resp, err := RunProviderAttempts(t.Context(), attempt)
	if resp != nil {
		_ = resp.Body.Close()
	}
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
