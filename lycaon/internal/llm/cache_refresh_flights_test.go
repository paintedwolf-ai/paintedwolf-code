package llm

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/cost"
	"github.com/lycaon/lycaon/internal/llm/cacherefresh"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providerretry"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/test/promptcachesim"
)

type barrierLedgerTracker struct {
	hostRefreshLedgerTracker
	onBegin func()
}

func (b *barrierLedgerTracker) BeginCall(ctx context.Context, ev cost.UsageEvent) error {
	if err := b.hostRefreshLedgerTracker.BeginCall(ctx, ev); err != nil {
		return err
	}
	if b.onBegin != nil {
		b.onBegin()
	}
	return nil
}

func TestServiceCacheRefreshProviderRotationAtLedgerBarrierSendsZero(t *testing.T) {
	t0 := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	clk := promptcachesim.NewFakeClock(t0)

	var oldSends, newSends atomic.Int32
	oldProv := &stubRefreshProvider{
		id:     "anthropic-rot",
		policy: testAnthropicDualTTLPolicy(),
		completeFn: func(_ context.Context, req modelcall.CompletionRequest) (*modelcall.Completion, error) {
			if req.IsCacheRefresh() {
				oldSends.Add(1)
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
	newProv := &stubRefreshProvider{
		id:     "anthropic-rot",
		policy: testAnthropicDualTTLPolicy(),
		completeFn: func(_ context.Context, req modelcall.CompletionRequest) (*modelcall.Completion, error) {
			if req.IsCacheRefresh() {
				newSends.Add(1)
			}
			return &modelcall.Completion{Content: "rotated"}, nil
		},
	}

	reg := newTestRegistry()
	testutil.FailErr(t, "register oldProv", reg.Register(oldProv))
	reg.SetOutboundSecretScreen(NewModelSecretScreen(nil, nil))

	tracker := &barrierLedgerTracker{
		onBegin: func() {
			// Rotate provider in Registry right at the Ledger.BeginCall barrier
			// (after post-admission scope check, immediately before Dispatch).
			_ = reg.Register(newProv)
		},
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
		RatesFor:        func(string, string) cacherefresh.RateSpec { return testRefreshRates() },
		// Use live Registry (ProviderLookup=nil, Screen=nil, CurrentScope=nil) to bind generation through dispatch.
	})
	defer func() { _ = svc.Close(context.Background()) }()

	fg := svc.WrapForegroundProvider(oldProv)
	if _, err := fg.Complete(ctx, makeDualTTLRefreshRequest("sess-rot", "coord", "claude-sonnet-4-6", "standing", "history")); err != nil {
		t.Fatalf("foreground turn 1: %v", err)
	}
	if !svc.CacheRefresh.TransferToPark(cacherefresh.Lease{
		SessionID: "sess-rot", AgentID: "coord", LeaseID: "L-rot",
		Triggers: []cacherefresh.WaitTriggerKind{cacherefresh.TriggerLocalProcess},
	}) {
		t.Fatal("expected park transfer")
	}

	clk.Advance(4*time.Minute + 35*time.Second)
	out := svc.CacheRefresh.Step(ctx, "sess-rot", "coord")
	if out.Succeeded || out.Reason != "dispatch_not_accepted" {
		t.Fatalf("expected dispatch_not_accepted on provider rotation at ledger barrier, got %+v", out)
	}
	if oldSends.Load() != 0 || newSends.Load() != 0 {
		t.Fatalf("provider rotation at ledger barrier must cause 0 physical sends, got old=%d new=%d", oldSends.Load(), newSends.Load())
	}
	tracker.mu.Lock()
	voided := len(tracker.voided)
	tracker.mu.Unlock()
	if voided != 1 {
		t.Fatalf("expected rotated pre-send call voided in ledger, got voided=%d", voided)
	}
}

func TestServiceCacheRefreshFlightBindingCancellationAndSupersession(t *testing.T) {
	t0 := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)

	t.Run("cancellation during screening sends zero and releases flight binding", func(t *testing.T) {
		testCancelDuringScreening(t, t0)
	})
	t.Run("cancellation after screening before admission sends zero and releases flight binding", func(t *testing.T) {
		testCancelAfterScreeningBeforeAdmission(t, t0)
	})
	t.Run("superseded flight and replacement for same agent have isolated flight bindings", func(t *testing.T) {
		testSupersededFlightAndReplacementIsolated(t, t0)
	})
}

func testCancelDuringScreening(t *testing.T, t0 time.Time) {
	t.Helper()
	clk := promptcachesim.NewFakeClock(t0)
	var sends atomic.Int32
	raw := newContentionStubProvider("anthropic-cancel-screen", nil, &sends)

	screenEntered := make(chan *cacherefresh.FlightBinding, 1)
	tracker := &hostRefreshLedgerTracker{}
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
		CurrentScope: func(string, string) cacherefresh.ScopeFingerprint {
			return cacherefresh.ScopeFingerprint{ProviderID: "anthropic-cancel-screen", Model: "claude-sonnet-4-6"}
		},
		RatesFor:       func(string, string) cacherefresh.RateSpec { return testRefreshRates() },
		ProviderLookup: func(string) (modelcall.Provider, error) { return raw, nil },
		Screen: func(sctx context.Context, _ modelcall.CompletionRequest) error {
			screenEntered <- cacherefresh.FlightFromContext(sctx)
			<-sctx.Done()
			return sctx.Err()
		},
	})
	defer func() { _ = svc.Close(context.Background()) }()

	fg := svc.WrapForegroundProvider(raw)
	_, _ = fg.Complete(ctx, makeDualTTLRefreshRequest("sess-cs", "coord", "claude-sonnet-4-6", "standing", "history"))
	if !svc.CacheRefresh.TransferToPark(cacherefresh.Lease{
		SessionID: "sess-cs", AgentID: "coord", LeaseID: "L-cs",
		Triggers: []cacherefresh.WaitTriggerKind{cacherefresh.TriggerLocalProcess},
	}) {
		t.Fatal("expected park transfer")
	}
	clk.Advance(4*time.Minute + 35*time.Second)

	stepDone := make(chan cacherefresh.RefreshOutcome, 1)
	go func() {
		stepDone <- svc.CacheRefresh.Step(ctx, "sess-cs", "coord")
	}()
	flight := <-screenEntered
	svc.CacheRefresh.CancelForForeground("sess-cs", "coord")
	out := <-stepDone
	if !out.Suppressed || sends.Load() != 0 {
		t.Fatalf("expected suppressed 0 sends on cancel during screening, got out=%+v sends=%d", out, sends.Load())
	}
	if _, stillHeld := flight.Approved(); stillHeld {
		t.Fatal("flight binding must be released after cancellation during screening")
	}
}

func testCancelAfterScreeningBeforeAdmission(t *testing.T, t0 time.Time) {
	t.Helper()
	clk := promptcachesim.NewFakeClock(t0)
	var sends atomic.Int32
	raw := newContentionStubProvider("anthropic-cancel-postscreen", nil, &sends)

	var capturedFlight *cacherefresh.FlightBinding
	tracker := &hostRefreshLedgerTracker{}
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
		CurrentScope: func(string, string) cacherefresh.ScopeFingerprint {
			return cacherefresh.ScopeFingerprint{ProviderID: "anthropic-cancel-postscreen", Model: "claude-sonnet-4-6"}
		},
		RatesFor:       func(string, string) cacherefresh.RateSpec { return testRefreshRates() },
		ProviderLookup: func(string) (modelcall.Provider, error) { return raw, nil },
		Screen: func(sctx context.Context, _ modelcall.CompletionRequest) error {
			capturedFlight = cacherefresh.FlightFromContext(sctx)
			// Cancel right as screening completes, before admission/dispatch.
			svc.CacheRefresh.CancelForForeground("sess-cp", "coord")
			return nil
		},
	})
	defer func() { _ = svc.Close(context.Background()) }()

	fg := svc.WrapForegroundProvider(raw)
	_, _ = fg.Complete(ctx, makeDualTTLRefreshRequest("sess-cp", "coord", "claude-sonnet-4-6", "standing", "history"))
	if !svc.CacheRefresh.TransferToPark(cacherefresh.Lease{
		SessionID: "sess-cp", AgentID: "coord", LeaseID: "L-cp",
		Triggers: []cacherefresh.WaitTriggerKind{cacherefresh.TriggerLocalProcess},
	}) {
		t.Fatal("expected park transfer")
	}
	clk.Advance(4*time.Minute + 35*time.Second)

	out := svc.CacheRefresh.Step(ctx, "sess-cp", "coord")
	if !out.Suppressed || sends.Load() != 0 {
		t.Fatalf("expected suppressed 0 sends on cancel after screening, got out=%+v sends=%d", out, sends.Load())
	}
	if capturedFlight == nil {
		t.Fatal("expected flight binding captured during screening")
	}
	if _, stillHeld := capturedFlight.Approved(); stillHeld {
		t.Fatal("flight binding must be released after post-screen cancellation")
	}
}

func testSupersededFlightAndReplacementIsolated(t *testing.T, t0 time.Time) {
	t.Helper()
	clk := promptcachesim.NewFakeClock(t0)
	oldScreenBlocked := make(chan *cacherefresh.FlightBinding, 1)
	releaseOldScreen := make(chan struct{})
	var screenCount atomic.Int32
	var refreshSends atomic.Int32
	var newFlight *cacherefresh.FlightBinding

	raw := newContentionStubProvider("anthropic-supersede", nil, &refreshSends)
	tracker := &hostRefreshLedgerTracker{}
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
		CurrentScope: func(string, string) cacherefresh.ScopeFingerprint {
			return cacherefresh.ScopeFingerprint{ProviderID: "anthropic-supersede", Model: "claude-sonnet-4-6"}
		},
		RatesFor:       func(string, string) cacherefresh.RateSpec { return testRefreshRates() },
		ProviderLookup: func(string) (modelcall.Provider, error) { return raw, nil },
		Screen: func(sctx context.Context, _ modelcall.CompletionRequest) error {
			n := screenCount.Add(1)
			f := cacherefresh.FlightFromContext(sctx)
			if n == 1 {
				oldScreenBlocked <- f
				<-releaseOldScreen
				return nil
			}
			newFlight = f
			return nil
		},
	})
	defer func() { _ = svc.Close(context.Background()) }()

	fg := svc.WrapForegroundProvider(raw)
	_, _ = fg.Complete(ctx, makeDualTTLRefreshRequest("sess-sup", "coord", "claude-sonnet-4-6", "standing", "history-1"))
	if !svc.CacheRefresh.TransferToPark(cacherefresh.Lease{
		SessionID: "sess-sup", AgentID: "coord", LeaseID: "L-old",
		Triggers: []cacherefresh.WaitTriggerKind{cacherefresh.TriggerLocalProcess},
	}) {
		t.Fatal("expected old park transfer")
	}
	clk.Advance(4*time.Minute + 35*time.Second)

	oldDone := make(chan cacherefresh.RefreshOutcome, 1)
	go func() {
		oldDone <- svc.CacheRefresh.Step(ctx, "sess-sup", "coord")
	}()
	oldFlight := <-oldScreenBlocked

	// Supersede old flight with a new foreground turn + new park lease for the SAME agent
	// while the old flight is still blocked in screening!
	_, _ = fg.Complete(ctx, makeDualTTLRefreshRequest("sess-sup", "coord", "claude-sonnet-4-6", "standing", "history-2"))
	if !svc.CacheRefresh.TransferToPark(cacherefresh.Lease{
		SessionID: "sess-sup", AgentID: "coord", LeaseID: "L-new",
		Triggers: []cacherefresh.WaitTriggerKind{cacherefresh.TriggerLocalProcess},
	}) {
		t.Fatal("expected replacement park transfer")
	}
	clk.Advance(4*time.Minute + 35*time.Second)

	// Replacement flight runs and succeeds with its own isolated FlightBinding.
	newOut := svc.CacheRefresh.Step(ctx, "sess-sup", "coord")
	if !newOut.Succeeded || refreshSends.Load() != 1 {
		t.Fatalf("expected replacement flight to succeed cleanly, got out=%+v sends=%d", newOut, refreshSends.Load())
	}

	// Now unblock the superseded old flight: it MUST NOT send or disturb the replacement!
	close(releaseOldScreen)
	oldOut := <-oldDone
	if oldOut.Succeeded || refreshSends.Load() != 1 {
		t.Fatalf("superseded flight must not send or succeed, got oldOut=%+v sends=%d", oldOut, refreshSends.Load())
	}
	if oldFlight == newFlight || oldFlight.Gen == newFlight.Gen {
		t.Fatal("superseded and replacement flights must have distinct FlightBindings")
	}
	if _, held := oldFlight.Approved(); held {
		t.Fatal("old flight binding must be released")
	}
	if _, held := newFlight.Approved(); held {
		t.Fatal("new flight binding must be released")
	}
}

func TestCloseReportsACacheRefreshThatStillRuns(t *testing.T) {
	clk := promptcachesim.NewFakeClock(time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC))
	var sends atomic.Int32
	raw := newContentionStubProvider("anthropic-close", nil, &sends)
	entered, release := make(chan struct{}, 1), make(chan struct{})
	tracker := &hostRefreshLedgerTracker{}
	tick := make(chan time.Time, 1)
	svc := &Service{Capacity: NewCapacityGate(CapacityPolicy{}), Refusals: providerretry.NewModelRefusalGate()}
	svc.AttachCacheRefresh(context.Background(), CacheRefreshWiringConfig{
		Clock:           clk,
		TickCh:          tick,
		Ledger:          tracker,
		Tracker:         tracker,
		SpendSettings:   func(string) (cacherefresh.SpendSettings, int64) { return cacherefresh.SpendSettings{}, 0 },
		ReserveHeadroom: func(string, int64) (func(), bool) { return func() {}, true },
		CurrentScope: func(string, string) cacherefresh.ScopeFingerprint {
			return cacherefresh.ScopeFingerprint{ProviderID: "anthropic-close", Model: "claude-sonnet-4-6"}
		},
		RatesFor:       func(string, string) cacherefresh.RateSpec { return testRefreshRates() },
		ProviderLookup: func(string) (modelcall.Provider, error) { return raw, nil },
		// The screen ignores its context.
		Screen: func(context.Context, modelcall.CompletionRequest) error {
			entered <- struct{}{}
			<-release
			return context.Canceled
		},
	})
	fg := svc.WrapForegroundProvider(raw)
	_, _ = fg.Complete(t.Context(), makeDualTTLRefreshRequest("sess-close", "coord", "claude-sonnet-4-6", "standing", "history"))
	if !svc.CacheRefresh.TransferToPark(cacherefresh.Lease{
		SessionID: "sess-close", AgentID: "coord", LeaseID: "L-close",
		Triggers: []cacherefresh.WaitTriggerKind{cacherefresh.TriggerLocalProcess},
	}) {
		t.Fatal("expected park transfer")
	}
	clk.Advance(4*time.Minute + 35*time.Second)
	tick <- clk.Now()
	testutil.Receive(t, "the refresh screens its request", entered)
	over, end := context.WithCancel(t.Context())
	end()
	if err := svc.Close(over); !errors.Is(err, context.Canceled) {
		t.Errorf("close = %v, want its time's end while the refresh runs", err)
	}
	close(release)
	testutil.FailErr(t, "close with time", svc.Close(t.Context()))
}
