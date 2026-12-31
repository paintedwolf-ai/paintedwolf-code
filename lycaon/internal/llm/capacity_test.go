package llm

import (
	"context"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/llm/providerretry"
	"github.com/lycaon/lycaon/internal/testutil"
)

func testCapacityPolicy() CapacityPolicy {
	return CapacityPolicy{
		Retry: providerretry.CapacityRetrySchedule{
			WindowMs:         500,
			InitialBackoffMs: 1,
			MaxBackoffMs:     10,
		},
		CooldownMs: 5,
	}
}

func TestValidateCapacityPolicy(t *testing.T) {
	if err := ValidateCapacityPolicy(testCapacityPolicy()); err != nil {
		t.Fatalf("valid: %v", err)
	}
	disabled := CapacityPolicy{
		Retry:      providerretry.CapacityRetrySchedule{WindowMs: 0},
		CooldownMs: 30,
	}
	if err := ValidateCapacityPolicy(disabled); err != nil {
		t.Fatalf("capacity retries disabled: %v", err)
	}
	invalid := testCapacityPolicy()
	invalid.Retry.InitialBackoffMs = 0
	if err := ValidateCapacityPolicy(invalid); err == nil {
		t.Fatal("expected initial_backoff_ms error when window_ms > 0")
	}
}

// A local block overrides only the keys it declares; the rest keep the ship
// catalog's values, which are the only source of the schedule.
func TestLocalCapacityBlockKeepsShipKeysItLeavesOut(t *testing.T) {
	ship := ProviderCapacityConfig{
		Retry:    providerretry.CapacityRetrySchedule{WindowMs: 300_000, InitialBackoffMs: 2000, MaxBackoffMs: 60_000},
		Cooldown: CapacityCooldownConfig{OverloadedMs: 30_000, SilentMs: 60_000},
	}
	shipPolicy, err := ship.Policy()
	testutil.FailErr(t, "ship policy", err)
	cooldownOnly, err := ProviderCapacityConfig{Cooldown: CapacityCooldownConfig{OverloadedMs: 10_000}}.Over(shipPolicy)
	testutil.FailErr(t, "cooldown override", err)
	if cooldownOnly.Retry != ship.Retry || cooldownOnly.CooldownMs != 10_000 || cooldownOnly.SilentMs != 10_000 {
		t.Fatalf("cooldown-only override = %+v", cooldownOnly)
	}
	retry := providerretry.CapacityRetrySchedule{WindowMs: 120_000, InitialBackoffMs: 500, MaxBackoffMs: 15_000}
	retryOnly, err := ProviderCapacityConfig{Retry: retry}.Over(shipPolicy)
	testutil.FailErr(t, "retry override", err)
	if retryOnly.Retry != retry || retryOnly.CooldownMs != 30_000 || retryOnly.SilentMs != 60_000 {
		t.Fatalf("retry-only override = %+v", retryOnly)
	}
	if none, err := (ProviderCapacityConfig{}).Over(shipPolicy); err != nil || none != shipPolicy {
		t.Fatalf("absent override = %+v, %v; want %+v", none, err, shipPolicy)
	}
}

// The ship catalog is the only source of the schedule, so a ship block
// without its retry schedule or overload cooldown is refused.
func TestShipCapacityBlockIsRequired(t *testing.T) {
	complete := ProviderCapacityConfig{
		Retry:    providerretry.CapacityRetrySchedule{WindowMs: 300_000, InitialBackoffMs: 2000, MaxBackoffMs: 60_000},
		Cooldown: CapacityCooldownConfig{OverloadedMs: 30_000},
	}
	noRetry := complete
	noRetry.Retry = providerretry.CapacityRetrySchedule{}
	noCooldown := complete
	noCooldown.Cooldown = CapacityCooldownConfig{SilentMs: 60_000}
	for name, block := range map[string]ProviderCapacityConfig{"absent": {}, "no retry": noRetry, "no cooldown": noCooldown} {
		if policy, err := block.Policy(); err == nil {
			t.Fatalf("%s ship block resolved to %+v; want an error", name, policy)
		}
	}
	providers := "providers:\n  - id: hosted\n    kind: openai\n    base_url: https://example.invalid/v1\n    api_key_env: \"\"\n    models: []\n" + MinimalShipHTTPRetryYAML
	stageShipProviders(t, providers+"provider_capacity:\n  retry:\n    window_ms: 1000\n    initial_backoff_ms: 10\n    max_backoff_ms: 100\n  cooldown:\n    overloaded_ms: 1000\n")
	if _, err := NewProviderCatalogAt(filepath.Join(t.TempDir(), "providers.local.yaml")); err != nil {
		t.Fatalf("catalog with a complete ship block: %v", err)
	}
	stageShipProviders(t, providers+"provider_capacity:\n  cooldown:\n    overloaded_ms: 1000\n")
	if _, err := NewProviderCatalogAt(filepath.Join(t.TempDir(), "providers.local.yaml")); err == nil {
		t.Fatal("catalog with a ship block lacking its retry schedule loaded")
	}
}

// The registry binds the catalog's schedule onto every provider's retries.
func TestCatalogCapacityScheduleBindsProviderRetries(t *testing.T) {
	customCfg := ProviderCapacityConfig{
		Retry: providerretry.CapacityRetrySchedule{
			WindowMs:         120_000,
			InitialBackoffMs: 500,
			MaxBackoffMs:     15_000,
		},
		Cooldown: CapacityCooldownConfig{
			OverloadedMs: 10_000,
			SilentMs:     25_000,
		},
	}
	custom, err := customCfg.Policy()
	if err != nil {
		t.Fatalf("custom capacity policy: %v", err)
	}
	t0 := time.Date(2026, 12, 14, 18, 0, 0, 0, time.UTC)
	now := t0
	cat := &ProviderCatalog{}
	cat.state.Store(&catalogState{capacity: custom})
	core := &registryCore{catalog: cat}
	bound := core.providerRetryPolicy(CatalogEntry{
		ID:        "gateway",
		HTTPRetry: hostedRetryProfileForTest().HTTPRetry,
	}).BindClockAndSleep(func() time.Time { return now }, nil, func(time.Duration) time.Duration { return 0 })

	budget := &providerretry.DeliveryBudget{}
	delay, _, allowed, _ := bound.PlanCapacityRetry(context.Background(), budget, "gateway", "m", providerretry.FaultForStatus(503, nil))
	if !allowed || delay != 500*time.Millisecond {
		t.Fatalf("first custom retry = (allowed=%v, delay=%v), want (true, 500ms)", allowed, delay)
	}
	now = t0.Add(119_900 * time.Millisecond)
	_, _, allowed, _ = bound.PlanCapacityRetry(context.Background(), budget, "gateway", "m", providerretry.FaultForStatus(503, nil))
	if allowed {
		t.Fatal("expected custom 120s window to reject retry past remaining budget")
	}
	unbound := hostedRetryProfileForTest().HTTPRetry
	if _, _, allowed, _ := unbound.PlanCapacityRetry(context.Background(), &providerretry.DeliveryBudget{}, "gateway", "m", providerretry.FaultForStatus(503, nil)); allowed {
		t.Fatal("a policy with no bound schedule retried capacity")
	}
}

func TestCapacityGateNilIsNoop(t *testing.T) {
	var g *CapacityGate
	if err := g.Await(context.Background(), "p", "m"); err != nil {
		t.Fatalf("Await: %v", err)
	}
	g.NoteFailure("p", "m", &failure.ProviderOverloadedError{Status: 503})
	g.NoteSuccess("p", "m")
	g.Reset()
}

// Silence rests a slot longer than an overload: it costs the whole header bound
// before anything is learned, so reissuing into it immediately spends that again.
func TestCapacityGateCoolsSilenceLongerThanOverload(t *testing.T) {
	policy := testCapacityPolicy()
	policy.CooldownMs = 5
	policy.SilentMs = 60
	g := NewCapacityGate(policy)

	g.NoteFailure("p", "m", &failure.ProviderSilentError{ProviderID: "p"})
	g.mu.Lock()
	silentUntil, okSilent := g.slots[capacitySlotKey("p", "m")]
	g.mu.Unlock()
	if !okSilent {
		t.Fatal("a silent provider must cool its slot")
	}

	g2 := NewCapacityGate(policy)
	g2.NoteFailure("p", "m", &failure.ProviderOverloadedError{Status: 503})
	g2.mu.Lock()
	overUntil, okOver := g2.slots[capacitySlotKey("p", "m")]
	g2.mu.Unlock()
	if !okOver {
		t.Fatal("an overloaded provider must cool its slot")
	}
	if !silentUntil.After(overUntil) {
		t.Fatalf("silence cooldown %v must outlast the overload cooldown %v", silentUntil, overUntil)
	}
}

// An absent silent_ms reuses the overload schedule rather than disabling the cooldown.
func TestCapacityCooldownDefaultsSilenceToTheOverloadSchedule(t *testing.T) {
	cfg := ProviderCapacityConfig{
		Retry:    testCapacityPolicy().Retry,
		Cooldown: CapacityCooldownConfig{OverloadedMs: 30000},
	}
	policy, err := cfg.Policy()
	if err != nil {
		t.Fatalf("Policy: %v", err)
	}
	if policy.SilentMs != 30000 {
		t.Fatalf("SilentMs = %d, want the overload cooldown 30000", policy.SilentMs)
	}
}

func TestCapacityGateCooldown(t *testing.T) {
	g := NewCapacityGate(testCapacityPolicy())
	g.NoteFailure("together", "gpt-oss", &failure.ProviderRateLimitedError{Status: 429})
	if err := g.Await(context.Background(), "together", "gpt-oss"); err != nil {
		t.Fatalf("429 must not open a cooldown: %v", err)
	}

	var seen []providerretry.RetryAttempt
	ctx := providerretry.WithRetryObserver(t.Context(), func(a providerretry.RetryAttempt) {
		seen = append(seen, a)
	})
	g.NoteFailure("together", "gpt-oss", &failure.ProviderOverloadedError{Status: 503})
	if err := g.Await(ctx, "together", "gpt-oss"); err != nil {
		t.Fatalf("Await: %v", err)
	}
	if len(seen) != 1 || seen[0].Reason != providerretry.RetryReasonCooldown || seen[0].Wait <= 0 || seen[0].MaxAttempts != 0 {
		t.Fatalf("observed %+v want one positive cooldown wait with MaxAttempts=0", seen)
	}
	if seen[0].NextRetryAt.IsZero() || seen[0].Delivery.Writes != 0 {
		t.Fatalf("cooldown must publish non-zero NextRetryAt and 0 writes before first send: %+v", seen[0])
	}

	// Verify reserved NextRetryAt includes spacing for a second peer on the same scope.
	t0 := time.Date(2026, 12, 13, 6, 0, 0, 0, time.UTC)
	spaced := NewCapacityGate(CapacityPolicy{
		CooldownMs: 5000,
		Retry:      providerretry.CapacityRetrySchedule{WindowMs: 300000, InitialBackoffMs: 2000, MaxBackoffMs: 60000},
	})
	spaced.now = func() time.Time { return t0 }
	spaced.wait = func(context.Context, time.Duration) error { return nil }
	spaced.NoteFailure("together", "gpt-oss", &failure.ProviderOverloadedError{Status: 503})
	var peer1, peer2 []providerretry.RetryAttempt
	if err := spaced.Await(providerretry.WithRetryObserver(t.Context(), func(a providerretry.RetryAttempt) { peer1 = append(peer1, a) }), "together", "gpt-oss"); err != nil {
		t.Fatalf("peer1 Await: %v", err)
	}
	if err := spaced.Await(providerretry.WithRetryObserver(t.Context(), func(a providerretry.RetryAttempt) { peer2 = append(peer2, a) }), "together", "gpt-oss"); err != nil {
		t.Fatalf("peer2 Await: %v", err)
	}
	if len(peer1) != 1 || len(peer2) != 1 {
		t.Fatalf("peer1=%+v peer2=%+v, want 1 event each", peer1, peer2)
	}
	if !peer1[0].NextRetryAt.Equal(t0.Add(5 * time.Second)) {
		t.Fatalf("peer1 NextRetryAt = %v, want %v", peer1[0].NextRetryAt, t0.Add(5*time.Second))
	}
	if !peer2[0].NextRetryAt.After(peer1[0].NextRetryAt) || peer2[0].Delivery.Writes != 0 {
		t.Fatalf("peer2 NextRetryAt = %v (writes=%d), want strictly spaced after peer1 (%v) with 0 writes", peer2[0].NextRetryAt, peer2[0].Delivery.Writes, peer1[0].NextRetryAt)
	}

	g.NoteFailure("together", "gpt-oss", &failure.ProviderOverloadedError{Status: 503})
	g.NoteSuccess("together", "gpt-oss")
	if err := g.Await(context.Background(), "together", "gpt-oss"); err != nil {
		t.Fatalf("success must clear cooldown: %v", err)
	}
}

func TestCapacityGateResetClearsSlots(t *testing.T) {
	t0 := time.Date(2026, 12, 13, 6, 0, 0, 0, time.UTC)
	policy := testCapacityPolicy()
	policy.Retry.WindowMs = 30000
	policy.CooldownMs = 5000
	g := NewCapacityGate(policy)
	g.now = func() time.Time { return t0 }
	waited := 0
	g.wait = func(context.Context, time.Duration) error {
		waited++
		return nil
	}
	g.NoteFailure("p", "m", &failure.ProviderOverloadedError{Status: 503})
	if err := g.Await(context.Background(), "p", "m"); err != nil {
		t.Fatalf("Await before Reset: %v", err)
	}
	if waited != 1 {
		t.Fatalf("waited before Reset = %d, want 1", waited)
	}
	g.NoteFailure("p", "m", &failure.ProviderOverloadedError{Status: 503})
	g.Reset()
	waited = 0
	if err := g.Await(context.Background(), "p", "m"); err != nil {
		t.Fatalf("Reset must clear cooldown: %v", err)
	}
	if waited != 0 {
		t.Fatalf("Await waited %d times after Reset, want 0", waited)
	}
}

func TestExhaustedHTTPError(t *testing.T) {
	if _, ok := failure.AsProviderRateLimited(providerretry.ExhaustedHTTPError("p", "m", 429, 3, nil)); !ok {
		t.Fatal("429 must be rate limited")
	}
	if _, ok := failure.AsProviderOverloaded(providerretry.ExhaustedHTTPError("p", "m", 503, 3, nil)); !ok {
		t.Fatal("503 must be overloaded")
	}
	if _, ok := failure.AsProviderOverloaded(providerretry.ExhaustedHTTPError("p", "m", 529, 3, nil)); !ok {
		t.Fatal("529 must be overloaded")
	}
	server, ok := failure.AsProviderServer(providerretry.ExhaustedHTTPError("p", "m", 502, 3, nil))
	if !ok {
		t.Fatal("502 must be a provider server error")
	}
	if server.ProviderID != "p" || server.Model != "m" || server.Status != 502 || server.Attempts != 3 {
		t.Fatalf("server error = %+v", server)
	}
}

// A released device file that names 503 among its ordinary statuses keeps
// retrying it, on the ship catalog's capacity schedule rather than its
// ordinary backoff. A capacity status the policy does not name ends the call
// after one send with the typed overload.
func TestReleasedOrdinaryCapacityStatusRetriesOnTheCapacitySchedule(t *testing.T) {
	provider := func(id, statuses string) string {
		return "  - id: " + id + "\n    kind: anthropic\n    base_url: https://" + id + ".example\n    api_key_env: ANTHROPIC_API_KEY\n" +
			"    models:\n      - id: m\n    http_retry:\n      max_retries: 2\n      max_wait_ms: 60000\n" +
			"      backoff_ms: [1000, 2000]\n      statuses: [" + statuses + "]\n      wait_headers: [Retry-After]\n"
	}
	path := filepath.Join(t.TempDir(), "providers.local.yaml")
	writeProvidersLocal(t, path, []byte("providers:\n"+provider("listed", "429, 500, 502, 503, 504")+provider("unlisted", "429, 500, 502, 504")))
	catalog, err := NewProviderCatalogAt(path)
	testutil.FailErr(t, "load released-shape providers", err)
	schedule := catalog.CapacityPolicy().Retry
	core := &registryCore{catalog: catalog}
	for id, want := range map[string]struct {
		sends int
		slept []time.Duration
	}{
		"listed":   {sends: 2, slept: []time.Duration{schedule.InitialBackoff()}},
		"unlisted": {sends: 1},
	} {
		entry, ok := catalog.Get(id)
		if !ok {
			t.Fatalf("%s not loaded", id)
		}
		var slept []time.Duration
		policy := core.providerRetryPolicy(entry).BindClockAndSleep(nil, func(_ context.Context, d time.Duration) error {
			slept = append(slept, d)
			return nil
		}, func(time.Duration) time.Duration { return 0 })
		sends := 0
		resp, err := providerretry.RunProviderAttempts(context.Background(), providerretry.ProviderAttempt{
			ProviderID: id, Model: "m", Policy: policy,
			Send: func(context.Context) (*http.Response, error) {
				sends++
				status := http.StatusOK
				if sends == 1 {
					status = http.StatusServiceUnavailable
				}
				return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("{}"))}, nil
			},
		})
		if resp != nil {
			_ = resp.Body.Close()
		}
		if sends != want.sends || !slices.Equal(slept, want.slept) {
			t.Fatalf("%s: sends = %d, waits = %v; want %d sends, waits %v", id, sends, slept, want.sends, want.slept)
		}
		var overloaded *failure.ProviderOverloadedError
		if (want.sends == 1) != errors.As(err, &overloaded) {
			t.Fatalf("%s: err = %v", id, err)
		}
	}
}
