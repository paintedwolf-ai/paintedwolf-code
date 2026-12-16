package providerretry

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestValidateHTTPRetry(t *testing.T) {
	good := ProviderHTTPRetry{
		MaxRetries:  2,
		MaxWaitMs:   60000,
		BackoffMs:   []int{1000, 2000},
		Statuses:    []int{429, 503},
		WaitHeaders: []string{"Retry-After"},
	}
	if err := ValidateHTTPRetry(good); err != nil {
		t.Fatalf("good policy: %v", err)
	}
	disabled := ProviderHTTPRetry{
		MaxRetries:  0,
		MaxWaitMs:   30000,
		Statuses:    []int{429, 503},
		WaitHeaders: []string{"Retry-After"},
	}
	if err := ValidateHTTPRetry(disabled); err != nil {
		t.Fatalf("disabled policy: %v", err)
	}
	badBackoff := good
	badBackoff.BackoffMs = []int{1000}
	if err := ValidateHTTPRetry(badBackoff); err == nil {
		t.Fatal("expected backoff length error")
	}
	emptyStatuses := good
	emptyStatuses.Statuses = nil
	if err := ValidateHTTPRetry(emptyStatuses); err == nil {
		t.Fatal("expected empty statuses error")
	}
}

func TestWaitDurationHeaders(t *testing.T) {
	policy := ProviderHTTPRetry{
		MaxRetries:  2,
		MaxWaitMs:   5000,
		BackoffMs:   []int{1000, 2000},
		Statuses:    []int{429},
		WaitHeaders: []string{"Retry-After"},
	}
	hdr := http.Header{}
	hdr.Set("Retry-After", "2")
	if got := waitDuration(policy, 0, hdr); got != 2*time.Second {
		t.Fatalf("Retry-After = %v want 2s", got)
	}

	msPolicy := policy
	msPolicy.WaitHeaders = []string{"retry-after-ms"}
	hdr = http.Header{}
	hdr.Set("retry-after-ms", "1500")
	if got := waitDuration(msPolicy, 0, hdr); got != 1500*time.Millisecond {
		t.Fatalf("retry-after-ms = %v want 1.5s", got)
	}

	together := policy
	together.WaitHeaders = []string{"x-ratelimit-reset", "Retry-After"}
	hdr = http.Header{}
	hdr.Set("x-ratelimit-reset", "3")
	if got := waitDuration(together, 0, hdr); got != 3*time.Second {
		t.Fatalf("x-ratelimit-reset = %v want 3s", got)
	}

	allDeadlines := together
	hdr = http.Header{}
	hdr.Set("x-ratelimit-reset", "1")
	hdr.Set("Retry-After", "9")
	if got := waitDuration(allDeadlines, 0, hdr); got != 9*time.Second {
		t.Fatalf("longest server deadline = %v want 9s", got)
	}

	capPolicy := policy
	capPolicy.MaxWaitMs = 500
	hdr = http.Header{}
	hdr.Set("Retry-After", "10")
	if got := waitDuration(capPolicy, 0, hdr); got != 10*time.Second {
		t.Fatalf("server deadline = %v want 10s", got)
	}

	noHdr := policy
	got := waitDuration(noHdr, 0, http.Header{})
	if got < time.Second || got > time.Second+250*time.Millisecond {
		t.Fatalf("backoff+jitter = %v want ~1s..1.25s", got)
	}
}

func TestRateHeadersRejectInvalidDurationsAndAcceptFractionalReset(t *testing.T) {
	for _, value := range []string{"NaN", "+Inf", "-1", "1e100", "invalid"} {
		if _, ok := parseWaitHeaderAt("x-ratelimit-reset", http.Header{"X-Ratelimit-Reset": []string{value}}, time.Time{}); ok {
			t.Fatalf("accepted invalid reset %q", value)
		}
	}
	if got, ok := parseWaitHeaderAt("x-ratelimit-reset", http.Header{"X-Ratelimit-Reset": []string{"1.25"}}, time.Time{}); !ok || got != 1250*time.Millisecond {
		t.Fatalf("fractional reset=%v valid=%v", got, ok)
	}
}

func TestShouldRetryFaultSpendsTheStatusBudget(t *testing.T) {
	policy := ProviderHTTPRetry{
		MaxRetries:  2,
		MaxWaitMs:   1000,
		BackoffMs:   []int{1, 1},
		Statuses:    []int{429, 503},
		WaitHeaders: []string{"Retry-After"},
	}
	if !ShouldRetryFault(policy, 0, statusFault(429, nil)) {
		t.Fatal("attempt 0 + 429 should retry")
	}
	if ShouldRetryFault(policy, 2, statusFault(429, nil)) {
		t.Fatal("attempt 2 should not retry when max_retries=2")
	}
	if ShouldRetryFault(policy, 0, statusFault(400, nil)) {
		t.Fatal("400 should not retry")
	}
	disabled := policy
	disabled.MaxRetries = 0
	if ShouldRetryFault(disabled, 0, statusFault(429, nil)) {
		t.Fatal("max_retries 0 should not retry")
	}
}

func TestHTTPRetryCapacitySchedule(t *testing.T) {
	policy := ProviderHTTPRetry{
		MaxRetries:  3,
		MaxWaitMs:   1000,
		BackoffMs:   []int{1, 1, 1},
		Statuses:    []int{429},
		WaitHeaders: []string{"Retry-After"},
		Capacity: &ProviderCapacityMapping{
			Statuses:    []int{503},
			WaitHeaders: []string{"Retry-After"},
		},
	}.BindCapacitySchedule(CapacityRetrySchedule{WindowMs: 300_000, InitialBackoffMs: 2000, MaxBackoffMs: 60_000})
	if err := ValidateHTTPRetry(policy); err != nil {
		t.Fatalf("valid split policy: %v", err)
	}
	if !ShouldRetryFault(policy, 2, statusFault(429, nil)) {
		t.Fatal("throttle attempt 2 of 3 should retry")
	}
	if !ShouldRetryFault(policy, 1, statusFault(503, nil)) {
		t.Fatal("capacity status 503 should be eligible for host capacity retry")
	}
	disabled := policy.Clone()
	disabled.Capacity.Disabled = true
	if ShouldRetryFault(disabled, 0, statusFault(503, nil)) {
		t.Fatal("disabled capacity mapping must not retry 503")
	}
	if retryReasonForFault(statusFault(429, nil)) != RetryReasonStatus {
		t.Fatal("429 reason should be status")
	}
	if retryReasonForFault(statusFault(503, nil)) != RetryReasonCapacity {
		t.Fatal("503 reason should be capacity")
	}
	if retryReasonForFault(statusFault(529, nil)) != RetryReasonCapacity {
		t.Fatal("529 reason should be capacity")
	}
	if retryReasonForFault(Fault{Kind: FaultSilent}) != RetryReasonSilent {
		t.Fatal("a silent provider should be named as such, not as a status retry")
	}
	if retryReasonForFault(Fault{Kind: FaultUnreachable}) != RetryReasonUnreachable {
		t.Fatal("an undelivered request should be named as such")
	}
	if retryReasonForFault(Fault{Kind: FaultInterrupted}) != RetryReasonInterrupted {
		t.Fatal("an interrupted response should be named as such")
	}
	if !(Fault{Kind: FaultInterrupted}).Transport() {
		t.Fatal("FaultInterrupted should be a transport fault")
	}
	withInterrupted := policy
	withInterrupted.Transport = &ProviderTransportRetry{
		MaxRetries: 1,
		MaxWaitMs:  1000,
		BackoffMs:  []int{1},
		Faults:     []FaultKind{FaultInterrupted},
	}
	if err := ValidateHTTPRetry(withInterrupted); err != nil {
		t.Fatalf("valid interrupted transport policy: %v", err)
	}
	if !ShouldRetryFault(withInterrupted, 0, Fault{Kind: FaultInterrupted}) {
		t.Fatal("FaultInterrupted attempt 0 should retry")
	}

	overlap := policy
	overlap.Statuses = []int{429, 503}
	if err := ValidateHTTPRetry(overlap); err == nil {
		t.Fatal("expected overlap error")
	}
	emptyCap := policy
	emptyCap.Capacity = &ProviderCapacityMapping{}
	if err := ValidateHTTPRetry(emptyCap); err == nil {
		t.Fatal("expected empty capacity statuses error")
	}
}

func TestProviderHTTPRetryIsZeroClone(t *testing.T) {
	var z ProviderHTTPRetry
	if !z.IsZero() {
		t.Fatal("empty should be zero")
	}
	p := ProviderHTTPRetry{
		MaxRetries:  0,
		MaxWaitMs:   30000,
		Statuses:    []int{429},
		WaitHeaders: []string{"Retry-After"},
	}
	if p.IsZero() {
		t.Fatal("bedrock-shaped disabled policy must not be IsZero")
	}
	c := p.Clone()
	c.Statuses[0] = 500
	if p.Statuses[0] != 429 {
		t.Fatal("Clone must deep-copy Statuses")
	}
}

// Dispatch retries a fault exactly when ShouldRetryFault allows it. The
// faults are every class the attempt classifier yields across the HTTP status
// space, plus an undelivered request, under ordinary, released (capacity
// status in the ordinary list), mapped and disabled capacity policies.
func TestDispatchFollowsShouldRetryFault(t *testing.T) {
	schedule := CapacityRetrySchedule{WindowMs: 300_000, InitialBackoffMs: 2000, MaxBackoffMs: 60_000}
	base := ProviderHTTPRetry{MaxRetries: 1, MaxWaitMs: 1000, BackoffMs: []int{1}, WaitHeaders: []string{"Retry-After"}}
	released := base.Clone()
	released.Statuses = []int{429, 500, 503, HTTPStatusAnthropicOverloaded}
	unnamed := base.Clone()
	unnamed.Statuses = []int{429, 500}
	mapped := unnamed.Clone()
	mapped.Capacity = &ProviderCapacityMapping{Statuses: []int{503}, WaitHeaders: []string{"Retry-After"}}
	disabled := mapped.Clone()
	disabled.Capacity.Disabled = true

	type stimulus struct {
		fault Fault
		send  func() (*http.Response, error)
	}
	var stimuli []stimulus
	classes := map[FaultKind]bool{}
	for status := http.StatusMultipleChoices; status <= 599; status++ {
		fault := statusFault(status, nil)
		classes[fault.Kind] = true
		stimuli = append(stimuli, stimulus{fault: fault, send: func() (*http.Response, error) {
			return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("{}"))}, nil
		}})
	}
	stimuli = append(stimuli, stimulus{fault: Fault{Kind: FaultUnreachable}, send: func() (*http.Response, error) {
		return nil, errors.New("dial refused")
	}})
	if len(classes) < 3 {
		t.Fatalf("status space yields fault classes %v", classes)
	}

	for name, policy := range map[string]ProviderHTTPRetry{"released": released, "unnamed": unnamed, "mapped": mapped, "disabled": disabled} {
		bound := policy.BindCapacitySchedule(schedule).BindClockAndSleep(nil, func(context.Context, time.Duration) error { return nil }, func(time.Duration) time.Duration { return 0 })
		for _, s := range stimuli {
			sends := 0
			resp, _ := RunProviderAttempts(context.Background(), ProviderAttempt{
				ProviderID: "p", Model: "m", Policy: bound,
				Send: func(context.Context) (*http.Response, error) {
					sends++
					if sends == 1 {
						return s.send()
					}
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("{}"))}, nil
				},
			})
			if resp != nil {
				_ = resp.Body.Close()
			}
			if want := ShouldRetryFault(bound, 0, s.fault); (sends > 1) != want {
				t.Errorf("%s policy, %s fault (status %d): dispatch sent %d times, ShouldRetryFault = %v", name, s.fault.Kind, s.fault.Status, sends, want)
			}
		}
	}
}
