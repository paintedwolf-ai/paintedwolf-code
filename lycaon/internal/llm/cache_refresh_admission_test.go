package llm

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/llm/cacherefresh"
	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/llm/providerretry"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/promptcachesim"
)

type transformingSecretScreen struct{}

func (transformingSecretScreen) Screen(_ context.Context, _ ScreenDestination, req modelcall.CompletionRequest) (modelcall.CompletionRequest, error) {
	mutated := req
	mutated.Messages = append([]api.Message(nil), req.Messages...)
	if len(mutated.Messages) > 0 {
		mutated.Messages[0].Content = "[REDACTED_BY_SCREEN]"
	}
	return mutated, nil
}

type stubRefreshProvider struct {
	id         string
	capGroup   *modelcall.CapacityGroup
	policy     providerprofile.PromptCachePolicy
	completeFn func(ctx context.Context, req modelcall.CompletionRequest) (*modelcall.Completion, error)
}

func (p *stubRefreshProvider) ID() string                    { return p.id }
func (p *stubRefreshProvider) Models() []modelcall.ModelInfo { return nil }
func (p *stubRefreshProvider) Profile() providerprofile.Profile {
	return providerprofile.Profile{PromptCache: p.policy}
}
func (p *stubRefreshProvider) CapacityGroup() *modelcall.CapacityGroup { return p.capGroup }
func (p *stubRefreshProvider) PreparedWireBytes(modelcall.CompletionRequest) (int, error) {
	return 1024, nil
}
func (p *stubRefreshProvider) CheckRefreshEligibility(req modelcall.CompletionRequest) (bool, string) {
	if p.policy.ForModel(req.Model).Mode != providerprofile.PromptCacheExplicitBreakpoints {
		return false, "prompt_cache_mode_ineligible"
	}
	return true, ""
}
func (p *stubRefreshProvider) Complete(ctx context.Context, req modelcall.CompletionRequest) (*modelcall.Completion, error) {
	return p.completeFn(ctx, req)
}
func (p *stubRefreshProvider) Stream(context.Context, modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	return nil, errors.New("stream unused")
}

func makeDualTTLRefreshRequest(sessionID, agentID, model, standing, history string) modelcall.CompletionRequest {
	thinkOff := false
	return modelcall.CompletionRequest{
		Model:            model,
		ThinkingOverride: &modelcall.ThinkingOverride{Enabled: &thinkOff},
		Debug:            modelcall.RequestDebug{SessionID: sessionID, AgentType: "worker", Purpose: "turn"},
		Provenance:       &modelcall.PromptProvenance{AgentID: agentID},
		Messages: []api.Message{
			{ID: "sys", Role: api.MessageRoleSystem, Content: standing, PromptCacheBreakpoint: api.PromptCacheTierStanding},
			{ID: "h1", Role: api.MessageRoleUser, Content: history, PromptCacheBreakpoint: api.PromptCacheTierHistory},
		},
	}
}

func TestServiceCacheRefreshTransformingOutboundScreenFailsClosed(t *testing.T) {
	t0 := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	clk := promptcachesim.NewFakeClock(t0)

	var refreshSends atomic.Int32
	raw := &stubRefreshProvider{
		id:     "anthropic-screen",
		policy: testAnthropicDualTTLPolicy(),
		completeFn: func(_ context.Context, req modelcall.CompletionRequest) (*modelcall.Completion, error) {
			if req.IsCacheRefresh() {
				refreshSends.Add(1)
			}
			return &modelcall.Completion{
				Content: "ok",
				Usage: modelcall.TokenUsage{
					Present:                    true,
					PromptTokens:               10000,
					CacheCreationInputTokens:   10000,
					CacheCreation1HInputTokens: 4000,
				},
			}, nil
		},
	}

	reg := newTestRegistry()
	reg.SetOutboundSecretScreen(transformingSecretScreen{})
	tracker := &hostRefreshLedgerTracker{}
	scope := cacherefresh.ScopeFingerprint{
		ProviderID:     "anthropic-screen",
		Model:          "claude-sonnet-4-6",
		CacheNamespace: "anthropic-screen|claude-sonnet-4-6|explicit_breakpoints",
		Route:          "https://api.anthropic.com",
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	svc := &Service{
		Registry: reg,
		Capacity: NewCapacityGate(CapacityPolicy{}),
		Refusals: providerretry.NewModelRefusalGate(),
	}
	svc.AttachCacheRefresh(ctx, CacheRefreshWiringConfig{
		Clock:           clk,
		TickCh:          make(chan time.Time),
		Ledger:          tracker,
		Tracker:         tracker,
		SpendSettings:   func(string) (cacherefresh.SpendSettings, int64) { return cacherefresh.SpendSettings{}, 0 },
		ReserveHeadroom: func(string, int64) (func(), bool) { return func() {}, true },
		CurrentScope:    func(string, string) cacherefresh.ScopeFingerprint { return scope },
		RatesFor:        func(string, string) cacherefresh.RateSpec { return testRefreshRates() },
		ProviderLookup:  func(string) (modelcall.Provider, error) { return raw, nil },
		// Leave Screen nil to exercise the real Registry.ScreenOutbound + mutation fail-closed path.
	})
	defer func() { _ = svc.Close(context.Background()) }()

	fg := svc.WrapForegroundProvider(raw)
	req := makeDualTTLRefreshRequest("sess-screen", "agent-1", "claude-sonnet-4-6", "standing prefix", "history prefix")
	if _, err := fg.Complete(ctx, req); err != nil {
		t.Fatalf("foreground complete: %v", err)
	}
	if !svc.CacheRefresh.TransferToPark(cacherefresh.Lease{
		SessionID: "sess-screen",
		AgentID:   "agent-1",
		LeaseID:   "lease-screen-1",
		Triggers:  []cacherefresh.WaitTriggerKind{cacherefresh.TriggerLocalProcess},
	}) {
		t.Fatal("expected park transfer")
	}

	clk.Advance(4*time.Minute + 35*time.Second)
	out := svc.CacheRefresh.Step(ctx, "sess-screen", "agent-1")
	if !out.Suppressed || !out.EndedForPark || out.Reason != "screening_failed" {
		t.Fatalf("expected screening_failed fail-closed suppression, got %+v", out)
	}
	if refreshSends.Load() != 0 {
		t.Fatalf("transforming outbound screen must cause 0 original sends, got %d", refreshSends.Load())
	}
}

func TestServiceCacheRefreshModelSpecificCooldown(t *testing.T) {
	t0 := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	clk := promptcachesim.NewFakeClock(t0)

	var sendsByModel sync.Map
	raw := &stubRefreshProvider{
		id:     "anthropic-cool",
		policy: testAnthropicDualTTLPolicy(),
		completeFn: func(_ context.Context, req modelcall.CompletionRequest) (*modelcall.Completion, error) {
			if req.IsCacheRefresh() {
				v, _ := sendsByModel.LoadOrStore(req.Model, &atomic.Int32{})
				v.(*atomic.Int32).Add(1)
				return &modelcall.Completion{
					Usage: modelcall.TokenUsage{
						Present:              true,
						PromptTokens:         10000,
						CacheReadInputTokens: 10000,
					},
				}, nil
			}
			return &modelcall.Completion{
				Content: "ok",
				Usage: modelcall.TokenUsage{
					Present:                    true,
					PromptTokens:               10000,
					CacheCreationInputTokens:   10000,
					CacheCreation1HInputTokens: 4000,
				},
			}, nil
		},
	}

	tracker := &hostRefreshLedgerTracker{}
	capGate := NewCapacityGate(CapacityPolicy{CooldownMs: 60000})
	capGate.now = clk.Now

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	svc := &Service{
		Capacity: capGate,
		Refusals: providerretry.NewModelRefusalGate(),
	}
	svc.AttachCacheRefresh(ctx, CacheRefreshWiringConfig{
		Clock:           clk,
		TickCh:          make(chan time.Time),
		Ledger:          tracker,
		Tracker:         tracker,
		SpendSettings:   func(string) (cacherefresh.SpendSettings, int64) { return cacherefresh.SpendSettings{}, 0 },
		ReserveHeadroom: func(string, int64) (func(), bool) { return func() {}, true },
		CurrentScope: func(_ string, agentID string) cacherefresh.ScopeFingerprint {
			model := "claude-sonnet-4-6"
			if agentID == "agent-haiku" {
				model = "claude-haiku-4-5"
			}
			return cacherefresh.ScopeFingerprint{
				ProviderID:     "anthropic-cool",
				Model:          model,
				CacheNamespace: "anthropic-cool|" + model + "|explicit_breakpoints",
			}
		},
		RatesFor:       func(string, string) cacherefresh.RateSpec { return testRefreshRates() },
		ProviderLookup: func(string) (modelcall.Provider, error) { return raw, nil },
		Screen:         func(context.Context, modelcall.CompletionRequest) error { return nil },
	})
	defer func() { _ = svc.Close(context.Background()) }()

	fg := svc.WrapForegroundProvider(raw)
	if _, err := fg.Complete(ctx, makeDualTTLRefreshRequest("sess-cool", "agent-sonnet", "claude-sonnet-4-6", "standing", "history")); err != nil {
		t.Fatalf("foreground sonnet: %v", err)
	}
	if _, err := fg.Complete(ctx, makeDualTTLRefreshRequest("sess-cool", "agent-haiku", "claude-haiku-4-5", "standing", "history")); err != nil {
		t.Fatalf("foreground haiku: %v", err)
	}
	if !svc.CacheRefresh.TransferToPark(cacherefresh.Lease{
		SessionID: "sess-cool", AgentID: "agent-sonnet", LeaseID: "L-sonnet",
		Triggers: []cacherefresh.WaitTriggerKind{cacherefresh.TriggerLocalProcess},
	}) {
		t.Fatal("expected sonnet park")
	}
	if !svc.CacheRefresh.TransferToPark(cacherefresh.Lease{
		SessionID: "sess-cool", AgentID: "agent-haiku", LeaseID: "L-haiku",
		Triggers: []cacherefresh.WaitTriggerKind{cacherefresh.TriggerLocalProcess},
	}) {
		t.Fatal("expected haiku park")
	}

	// Advance to due time and put ONLY claude-sonnet-4-6 into model-specific cooldown.
	clk.Advance(4*time.Minute + 35*time.Second)
	capGate.NoteFailure("anthropic-cool", "claude-sonnet-4-6", &failure.ProviderOverloadedError{ProviderID: "anthropic-cool", Model: "claude-sonnet-4-6", Status: 503})

	outSonnet := svc.CacheRefresh.Step(ctx, "sess-cool", "agent-sonnet")
	if !outSonnet.Suppressed || outSonnet.Reason != "model_in_cooldown" {
		t.Fatalf("expected cooled-down model suppressed with model_in_cooldown, got %+v", outSonnet)
	}
	if v, ok := sendsByModel.Load("claude-sonnet-4-6"); ok && v.(*atomic.Int32).Load() != 0 {
		t.Fatalf("cooled-down model must have 0 physical sends, got %d", v.(*atomic.Int32).Load())
	}

	outHaiku := svc.CacheRefresh.Step(ctx, "sess-cool", "agent-haiku")
	if !outHaiku.Succeeded {
		t.Fatalf("expected unaffected model on same provider to refresh, got %+v", outHaiku)
	}
	vHaiku, ok := sendsByModel.Load("claude-haiku-4-5")
	if !ok || vHaiku.(*atomic.Int32).Load() != 1 {
		t.Fatalf("expected 1 physical send for unaffected model, got ok=%v", ok)
	}
}

func newContentionStubProvider(id string, group *modelcall.CapacityGroup, refreshSends *atomic.Int32) *stubRefreshProvider {
	return &stubRefreshProvider{
		id:       id,
		capGroup: group,
		policy:   testAnthropicDualTTLPolicy(),
		completeFn: func(_ context.Context, req modelcall.CompletionRequest) (*modelcall.Completion, error) {
			if req.IsCacheRefresh() {
				refreshSends.Add(1)
				return &modelcall.Completion{
					Usage: modelcall.TokenUsage{Present: true, PromptTokens: 10000, CacheReadInputTokens: 10000},
				}, nil
			}
			return &modelcall.Completion{
				Content: "ok",
				Usage: modelcall.TokenUsage{
					Present: true, PromptTokens: 10000,
					CacheCreationInputTokens: 10000, CacheCreation1HInputTokens: 4000,
				},
			}, nil
		},
	}
}

func TestServiceCacheRefreshContentionUnderSharedCapacityKey(t *testing.T) {
	t0 := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	clk := promptcachesim.NewFakeClock(t0)

	fgEntered := make(chan struct{})
	fgRelease := make(chan struct{})
	var refreshSendsB, refreshSendsC atomic.Int32

	sharedGroup := modelcall.NewCapacityGroup()
	independentGroup := modelcall.NewCapacityGroup()

	provA := &stubRefreshProvider{
		id:       "anthropic-a",
		capGroup: sharedGroup,
		policy:   testAnthropicDualTTLPolicy(),
		completeFn: func(_ context.Context, _ modelcall.CompletionRequest) (*modelcall.Completion, error) {
			close(fgEntered)
			<-fgRelease
			return &modelcall.Completion{Content: "fg-done"}, nil
		},
	}
	provB := newContentionStubProvider("anthropic-b", sharedGroup, &refreshSendsB)
	provC := newContentionStubProvider("anthropic-c", independentGroup, &refreshSendsC)

	// Assert runtime CapacityKey identity BEFORE exercising the gate.
	if modelcall.CapacityKey(provA) != modelcall.CapacityKey(provB) {
		t.Fatalf("alias providers must share CapacityKey: A=%q B=%q", modelcall.CapacityKey(provA), modelcall.CapacityKey(provB))
	}
	if modelcall.CapacityKey(provA) == modelcall.CapacityKey(provC) {
		t.Fatalf("independent provider must have distinct CapacityKey: A=%q C=%q", modelcall.CapacityKey(provA), modelcall.CapacityKey(provC))
	}

	tracker := &hostRefreshLedgerTracker{}
	scopeB := cacherefresh.ScopeFingerprint{
		ProviderID: "anthropic-b", Model: "claude-sonnet-4-6", CacheNamespace: "ns-b",
	}
	scopeC := cacherefresh.ScopeFingerprint{
		ProviderID: "anthropic-c", Model: "claude-sonnet-4-6", CacheNamespace: "ns-c",
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	svc := &Service{
		Capacity: NewCapacityGate(CapacityPolicy{}),
		Refusals: providerretry.NewModelRefusalGate(),
	}
	svc.AttachCacheRefresh(ctx, CacheRefreshWiringConfig{
		Clock:           clk,
		TickCh:          make(chan time.Time),
		Ledger:          tracker,
		Tracker:         tracker,
		SpendSettings:   func(string) (cacherefresh.SpendSettings, int64) { return cacherefresh.SpendSettings{}, 0 },
		ReserveHeadroom: func(string, int64) (func(), bool) { return func() {}, true },
		CurrentScope: func(sessionID, _ string) cacherefresh.ScopeFingerprint {
			if sessionID == "sess-c" {
				return scopeC
			}
			return scopeB
		},
		RatesFor: func(string, string) cacherefresh.RateSpec { return testRefreshRates() },
		ProviderLookup: func(id string) (modelcall.Provider, error) {
			switch id {
			case "anthropic-a":
				return provA, nil
			case "anthropic-c":
				return provC, nil
			default:
				return provB, nil
			}
		},
		Screen: func(context.Context, modelcall.CompletionRequest) error { return nil },
	})
	defer func() { _ = svc.Close(context.Background()) }()

	fgA := svc.WrapForegroundProvider(provA)
	fgB := svc.WrapForegroundProvider(provB)
	fgC := svc.WrapForegroundProvider(provC)
	// Verify production foreground decorator preserves runtime CapacityGroup identity.
	if modelcall.CapacityKey(fgA) != modelcall.CapacityKey(provA) {
		t.Fatalf("WrapForegroundProvider lost CapacityGroup identity: wrapped=%q raw=%q", modelcall.CapacityKey(fgA), modelcall.CapacityKey(provA))
	}

	if _, err := fgB.Complete(ctx, makeDualTTLRefreshRequest("sess-b", "coord", "claude-sonnet-4-6", "standing", "history")); err != nil {
		t.Fatalf("foreground B: %v", err)
	}
	if _, err := fgC.Complete(ctx, makeDualTTLRefreshRequest("sess-c", "coord", "claude-sonnet-4-6", "standing", "history")); err != nil {
		t.Fatalf("foreground C: %v", err)
	}
	if !svc.CacheRefresh.TransferToPark(cacherefresh.Lease{
		SessionID: "sess-b", AgentID: "coord", LeaseID: "L-b",
		Triggers: []cacherefresh.WaitTriggerKind{cacherefresh.TriggerLocalProcess},
	}) {
		t.Fatal("expected park transfer for B")
	}
	if !svc.CacheRefresh.TransferToPark(cacherefresh.Lease{
		SessionID: "sess-c", AgentID: "coord", LeaseID: "L-c",
		Triggers: []cacherefresh.WaitTriggerKind{cacherefresh.TriggerLocalProcess},
	}) {
		t.Fatal("expected park transfer for C")
	}

	// Start a foreground call on provA holding the shared CapacityGroup.
	fgDone := make(chan struct{})
	go func() {
		defer close(fgDone)
		_, _ = fgA.Complete(ctx, makeDualTTLRefreshRequest("sess-a", "coord", "claude-sonnet-4-6", "s", "h"))
	}()
	<-fgEntered

	clk.Advance(4*time.Minute + 35*time.Second)
	outB := svc.CacheRefresh.Step(ctx, "sess-b", "coord")
	if !outB.Suppressed || outB.Reason != "no_spare_capacity" || outB.EndedForPark {
		t.Fatalf("expected non-blocking no_spare_capacity suppression under shared CapacityGroup, got %+v", outB)
	}
	if refreshSendsB.Load() != 0 {
		t.Fatalf("expected 0 refresh sends while foreground holds shared CapacityGroup, got %d", refreshSendsB.Load())
	}

	// Independent-group control: provC MUST NOT be blocked by provA's shared group!
	outC := svc.CacheRefresh.Step(ctx, "sess-c", "coord")
	if !outC.Succeeded || refreshSendsC.Load() != 1 {
		t.Fatalf("independent CapacityGroup must refresh normally while shared group is busy, got out=%+v sends=%d", outC, refreshSendsC.Load())
	}

	// Release foreground call -> next Step on provB acquires spare slot and succeeds.
	close(fgRelease)
	<-fgDone

	outB2 := svc.CacheRefresh.Step(ctx, "sess-b", "coord")
	if !outB2.Succeeded || refreshSendsB.Load() != 1 {
		t.Fatalf("expected refresh to succeed after shared CapacityGroup released, got out=%+v sends=%d", outB2, refreshSendsB.Load())
	}
}

const refreshOutcomeProvider = "anthropic-outcome"
const refreshOutcomeModel = "claude-sonnet-4-6"

type refreshOutcomeHarness struct {
	svc     *Service
	clock   *promptcachesim.FakeClock
	gate    *CapacityGate
	tracker *hostRefreshLedgerTracker
	sends   atomic.Int32
}

// newRefreshOutcomeHarness parks one agent whose refresh sends answer with
// refreshResult and advances to the refresh due time.
func newRefreshOutcomeHarness(t *testing.T, refreshResult func() (*modelcall.Completion, error)) *refreshOutcomeHarness {
	t.Helper()
	h := &refreshOutcomeHarness{
		clock:   promptcachesim.NewFakeClock(time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)),
		tracker: &hostRefreshLedgerTracker{},
	}
	h.gate = NewCapacityGate(CapacityPolicy{CooldownMs: 60000})
	h.gate.now = h.clock.Now
	raw := &stubRefreshProvider{
		id:     refreshOutcomeProvider,
		policy: testAnthropicDualTTLPolicy(),
		completeFn: func(_ context.Context, req modelcall.CompletionRequest) (*modelcall.Completion, error) {
			if req.IsCacheRefresh() {
				h.sends.Add(1)
				return refreshResult()
			}
			return &modelcall.Completion{Content: "ok", Usage: modelcall.TokenUsage{
				Present: true, PromptTokens: 10000, CacheCreationInputTokens: 10000, CacheCreation1HInputTokens: 4000,
			}}, nil
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	h.svc = &Service{Capacity: h.gate, Refusals: providerretry.NewModelRefusalGate()}
	h.svc.AttachCacheRefresh(ctx, CacheRefreshWiringConfig{
		Clock:           h.clock,
		TickCh:          make(chan time.Time),
		Ledger:          h.tracker,
		Tracker:         h.tracker,
		SpendSettings:   func(string) (cacherefresh.SpendSettings, int64) { return cacherefresh.SpendSettings{}, 0 },
		ReserveHeadroom: func(string, int64) (func(), bool) { return func() {}, true },
		CurrentScope: func(string, string) cacherefresh.ScopeFingerprint {
			return cacherefresh.ScopeFingerprint{
				ProviderID:     refreshOutcomeProvider,
				Model:          refreshOutcomeModel,
				CacheNamespace: refreshOutcomeProvider + "|" + refreshOutcomeModel + "|explicit_breakpoints",
			}
		},
		RatesFor:       func(string, string) cacherefresh.RateSpec { return testRefreshRates() },
		ProviderLookup: func(string) (modelcall.Provider, error) { return raw, nil },
		Screen:         func(context.Context, modelcall.CompletionRequest) error { return nil },
	})
	t.Cleanup(func() { _ = h.svc.Close(context.Background()) })
	fg := h.svc.WrapForegroundProvider(raw)
	if _, err := fg.Complete(ctx, makeDualTTLRefreshRequest("sess", "agent", refreshOutcomeModel, "standing", "history")); err != nil {
		t.Fatalf("foreground: %v", err)
	}
	if !h.svc.CacheRefresh.TransferToPark(cacherefresh.Lease{
		SessionID: "sess", AgentID: "agent", LeaseID: "L1",
		Triggers: []cacherefresh.WaitTriggerKind{cacherefresh.TriggerLocalProcess},
	}) {
		t.Fatal("expected a park")
	}
	h.clock.Advance(4*time.Minute + 35*time.Second)
	return h
}

// An overloaded refresh cools the slot as a foreground overload would, so
// later refreshes respect it, and it holds no wakeup a foreground retry would
// be spaced behind.
func TestCacheRefreshOverloadCoolsSlotWithoutReservingWakeups(t *testing.T) {
	h := newRefreshOutcomeHarness(t, func() (*modelcall.Completion, error) {
		return nil, &failure.ProviderOverloadedError{ProviderID: refreshOutcomeProvider, Model: refreshOutcomeModel, Status: 529}
	})
	out := h.svc.CacheRefresh.Step(context.Background(), "sess", "agent")
	if !out.Attempted || out.Succeeded || h.sends.Load() != 1 {
		t.Fatalf("overloaded refresh outcome = %+v after %d sends", out, h.sends.Load())
	}
	if !h.gate.InCooldown(refreshOutcomeProvider, refreshOutcomeModel) {
		t.Fatal("an overloaded refresh left the slot open")
	}
	desired := h.clock.Now().Add(time.Second)
	if wakeAt, ok := h.gate.ReserveWakeupWithin(refreshOutcomeProvider, refreshOutcomeModel, desired, time.Time{}, false); !ok || !wakeAt.Equal(desired) {
		t.Fatalf("foreground wakeup = %v, %v; want %v unspaced", wakeAt, ok, desired)
	}
}

// A refresh withheld by closed shared admission spends nothing and keeps its
// park, so it refreshes once admission reopens.
func TestCacheRefreshDeferredByClosedAdmissionKeepsPark(t *testing.T) {
	closed := true
	h := newRefreshOutcomeHarness(t, func() (*modelcall.Completion, error) {
		if closed {
			return nil, providerretry.ErrAdmissionClosed
		}
		return &modelcall.Completion{Usage: modelcall.TokenUsage{Present: true, PromptTokens: 10000, CacheReadInputTokens: 10000}}, nil
	})
	out := h.svc.CacheRefresh.Step(context.Background(), "sess", "agent")
	if !out.Suppressed || out.EndedForPark || out.Reason != "admission_closed" {
		t.Fatalf("deferred refresh outcome = %+v", out)
	}
	h.tracker.mu.Lock()
	voided, recorded := len(h.tracker.voided), len(h.tracker.recorded)
	h.tracker.mu.Unlock()
	if voided != 1 || recorded != 0 {
		t.Fatalf("deferred refresh ledger voided=%d recorded=%d", voided, recorded)
	}
	if h.gate.InCooldown(refreshOutcomeProvider, refreshOutcomeModel) {
		t.Fatal("a withheld refresh cooled the slot")
	}
	closed = false
	if out := h.svc.CacheRefresh.Step(context.Background(), "sess", "agent"); !out.Succeeded {
		t.Fatalf("refresh after admission reopened = %+v", out)
	}
}
