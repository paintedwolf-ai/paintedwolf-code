package llm

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/llm/cacherefresh"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providerretry"
	"github.com/lycaon/lycaon/internal/llm/providers/anthropic"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/promptcachesim"
)

func TestServiceCacheRefreshStandingSplitAndPartialCoverage(t *testing.T) {
	t0 := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	clk := promptcachesim.NewFakeClock(t0)

	var nextUsage modelcall.TokenUsage
	raw := &stubRefreshProvider{
		id:     "anthropic-split",
		policy: testAnthropicDualTTLPolicy(),
		completeFn: func(_ context.Context, _ modelcall.CompletionRequest) (*modelcall.Completion, error) {
			return &modelcall.Completion{Content: "ok", Usage: nextUsage}, nil
		},
	}

	scope := cacherefresh.ScopeFingerprint{
		ProviderID:     "anthropic-split",
		Model:          "claude-sonnet-4-6",
		CacheNamespace: "ns-v1",
		Credential:     "cred-v1",
	}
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
		CurrentScope:    func(string, string) cacherefresh.ScopeFingerprint { return scope },
		RatesFor:        func(string, string) cacherefresh.RateSpec { return testRefreshRates() },
		ProviderLookup:  func(string) (modelcall.Provider, error) { return raw, nil },
		Screen:          func(context.Context, modelcall.CompletionRequest) error { return nil },
	})
	defer func() { _ = svc.Close(context.Background()) }()

	fg := svc.WrapForegroundProvider(raw)

	// 1. Cold standing (4000 1h) + 5m history (6000) establishes standingSplitRecord.
	nextUsage = modelcall.TokenUsage{
		Present: true, PromptTokens: 10000,
		CacheCreationInputTokens: 10000, CacheCreation1HInputTokens: 4000,
	}
	if _, err := fg.Complete(ctx, makeDualTTLRefreshRequest("sess-split", "coord", "claude-sonnet-4-6", "standing-v1", "history-1")); err != nil {
		t.Fatalf("cold turn: %v", err)
	}
	if !svc.CacheRefresh.HasHandoff("sess-split", "coord") {
		t.Fatal("expected valid handoff after cold standing + 5m history write")
	}

	// 2. Warm prior-history hit + new 1h write for uncovered suffix MUST be declined
	// (never omit the new 1h write from deltas or authorize replay of uncovered suffix).
	nextUsage = modelcall.TokenUsage{
		Present: true, PromptTokens: 12000,
		CacheReadInputTokens:       6000,
		CacheCreationInputTokens:   6000,
		CacheCreation1HInputTokens: 2000,
	}
	if _, err := fg.Complete(ctx, makeDualTTLRefreshRequest("sess-split", "coord", "claude-sonnet-4-6", "standing-v1", "history-2")); err != nil {
		t.Fatalf("mixed warm+1h turn: %v", err)
	}
	if svc.CacheRefresh.HasHandoff("sess-split", "coord") {
		t.Fatal("mixed warm read + new 1h write must be declined (no handoff)")
	}

	// 3. Warm hit at an earlier checkpoint leaving trailing history suffix uncovered
	// (last message is history breakpoint, PromptTokens > totalCached) MUST be declined.
	nextUsage = modelcall.TokenUsage{
		Present: true, PromptTokens: 12000,
		CacheReadInputTokens: 10000,
	}
	if _, err := fg.Complete(ctx, makeDualTTLRefreshRequest("sess-split", "coord", "claude-sonnet-4-6", "standing-v1", "history-uncovered")); err != nil {
		t.Fatalf("uncovered suffix turn: %v", err)
	}
	if svc.CacheRefresh.HasHandoff("sess-split", "coord") {
		t.Fatal("warm hit at earlier checkpoint with uncovered suffix must not authorize replay")
	}

	// 4. Valid warm standing (4000) + warm prior history (6000) with matching digest/scope/TTL
	// MUST succeed (even with hist5M == 0, HistoryDeltaTokens = priorHistoryRead = 6000).
	nextUsage = modelcall.TokenUsage{
		Present: true, PromptTokens: 10000,
		CacheReadInputTokens: 10000,
	}
	if _, err := fg.Complete(ctx, makeDualTTLRefreshRequest("sess-split", "coord", "claude-sonnet-4-6", "standing-v1", "history-warm")); err != nil {
		t.Fatalf("valid warm turn: %v", err)
	}
	if !svc.CacheRefresh.HasHandoff("sess-split", "coord") {
		t.Fatal("expected valid warm standing + prior history read to produce handoff")
	}

	// 5. Standing revision invalidates standingSplitRecord -> warm read declined.
	if _, err := fg.Complete(ctx, makeDualTTLRefreshRequest("sess-split", "coord", "claude-sonnet-4-6", "standing-v2-changed", "history-warm")); err != nil {
		t.Fatalf("standing revision turn: %v", err)
	}
	if svc.CacheRefresh.HasHandoff("sess-split", "coord") {
		t.Fatal("standing revision must invalidate standingSplitRecord")
	}

	// Re-establish cold standing record for credential invalidation check.
	nextUsage = modelcall.TokenUsage{
		Present: true, PromptTokens: 10000,
		CacheCreationInputTokens: 10000, CacheCreation1HInputTokens: 4000,
	}
	_, _ = fg.Complete(ctx, makeDualTTLRefreshRequest("sess-split", "coord", "claude-sonnet-4-6", "standing-v2-changed", "history-1"))
	if !svc.CacheRefresh.HasHandoff("sess-split", "coord") {
		t.Fatal("expected re-established cold handoff")
	}

	// 6. Credential change invalidates standingSplitRecord -> warm read declined.
	scope.Credential = "cred-v2"
	nextUsage = modelcall.TokenUsage{
		Present: true, PromptTokens: 10000,
		CacheReadInputTokens: 10000,
	}
	_, _ = fg.Complete(ctx, makeDualTTLRefreshRequest("sess-split", "coord", "claude-sonnet-4-6", "standing-v2-changed", "history-warm"))
	if svc.CacheRefresh.HasHandoff("sess-split", "coord") {
		t.Fatal("credential change must invalidate standingSplitRecord")
	}

	// Re-establish cold standing record for namespace invalidation check.
	nextUsage = modelcall.TokenUsage{
		Present: true, PromptTokens: 10000,
		CacheCreationInputTokens: 10000, CacheCreation1HInputTokens: 4000,
	}
	_, _ = fg.Complete(ctx, makeDualTTLRefreshRequest("sess-split", "coord", "claude-sonnet-4-6", "standing-v2-changed", "history-1"))
	if !svc.CacheRefresh.HasHandoff("sess-split", "coord") {
		t.Fatal("expected re-established cold handoff before namespace change")
	}

	// 7. Namespace change invalidates standingSplitRecord -> warm read declined.
	scope.CacheNamespace = "ns-v2"
	nextUsage = modelcall.TokenUsage{
		Present: true, PromptTokens: 10000,
		CacheReadInputTokens: 10000,
	}
	_, _ = fg.Complete(ctx, makeDualTTLRefreshRequest("sess-split", "coord", "claude-sonnet-4-6", "standing-v2-changed", "history-warm"))
	if svc.CacheRefresh.HasHandoff("sess-split", "coord") {
		t.Fatal("namespace change must invalidate standingSplitRecord")
	}
}

type blockingTailStreamProvider struct {
	*stubRefreshProvider
	releaseClose chan struct{}
}

func (p *blockingTailStreamProvider) Stream(_ context.Context, _ modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	ch := make(chan modelcall.StreamChunk, 2)
	go func() {
		defer close(ch)
		ch <- modelcall.StreamChunk{
			Content: "calling tool",
			Done:    true,
			Usage: modelcall.TokenUsage{
				Present:                    true,
				PromptTokens:               30000,
				CompletionTokens:           50,
				CacheCreationInputTokens:   30000,
				CacheCreation1HInputTokens: 20000,
			},
		}
		<-p.releaseClose
	}()
	return ch, nil
}

func TestForegroundStreamRecordsCandidateBeforeTerminalChunk(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	clk := promptcachesim.NewFakeClock(time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC))
	releaseClose := make(chan struct{})
	defer close(releaseClose)

	stub := &blockingTailStreamProvider{
		stubRefreshProvider: &stubRefreshProvider{
			id:     "anthropic-stream-order",
			policy: testAnthropicDualTTLPolicy(),
		},
		releaseClose: releaseClose,
	}
	tracker := &hostRefreshLedgerTracker{}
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
			return cacherefresh.ScopeFingerprint{ProviderID: "anthropic-stream-order", Model: "claude-sonnet-4-6"}
		},
		RatesFor:       func(string, string) cacherefresh.RateSpec { return testRefreshRates() },
		ProviderLookup: func(string) (modelcall.Provider, error) { return stub, nil },
		Screen:         func(context.Context, modelcall.CompletionRequest) error { return nil },
	})
	defer func() { _ = svc.Close(context.Background()) }()

	fg := svc.WrapForegroundProvider(stub)
	stream, err := fg.Stream(ctx, makeDualTTLRefreshRequest("sess-stream-order", "coord", "claude-sonnet-4-6", "standing", "history"))
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	var gotDone bool
	for chunk := range stream {
		if chunk.Done {
			gotDone = true
			// Inner provider channel is still open; TransferToPark MUST succeed
			// immediately on the terminal chunk without racing channel close.
			if !svc.CacheRefresh.TransferToPark(cacherefresh.Lease{
				SessionID: "sess-stream-order",
				AgentID:   "coord",
				LeaseID:   "L-stream-order",
				Triggers:  []cacherefresh.WaitTriggerKind{cacherefresh.TriggerSessionProgram},
			}) {
				t.Fatal("TransferToPark returned false on terminal chunk before inner stream closed")
			}
			break
		}
	}
	if !gotDone {
		t.Fatal("expected terminal chunk")
	}
	if !svc.CacheRefresh.HasActivePark("sess-stream-order", "coord") {
		t.Fatal("expected active park after terminal-chunk TransferToPark")
	}
}

func defaultStandingSplitScope() cacherefresh.ScopeFingerprint {
	return cacherefresh.ScopeFingerprint{
		ProviderID:     "anthropic-split",
		Model:          "claude-sonnet-4-6",
		CacheNamespace: "anthropic-split|claude-sonnet-4-6|explicit_breakpoints",
		Route:          "https://api.anthropic.com",
		Credential:     "gen:1|trust:remote",
		Policy:         "rev:1|srev:1",
		Controls:       "thinking:off",
		Lineage:        "ord:1|seq:1",
	}
}

func newStandingSplitStubProvider(mu *sync.Mutex, turnIdx *int, refreshSends *atomic.Int32) *stubRefreshProvider {
	return &stubRefreshProvider{
		id:     "anthropic-split",
		policy: testAnthropicDualTTLPolicy(),
		completeFn: func(_ context.Context, req modelcall.CompletionRequest) (*modelcall.Completion, error) {
			if req.IsCacheRefresh() {
				refreshSends.Add(1)
				return &modelcall.Completion{
					Usage: modelcall.TokenUsage{Present: true, PromptTokens: 30000, CacheReadInputTokens: 30000},
				}, nil
			}
			mu.Lock()
			*turnIdx++
			n := *turnIdx
			mu.Unlock()
			if n == 1 {
				return &modelcall.Completion{
					Content: "turn1",
					Usage: modelcall.TokenUsage{
						Present:                    true,
						PromptTokens:               24000,
						CompletionTokens:           40,
						CacheCreationInputTokens:   24000,
						CacheCreation1HInputTokens: 20000,
					},
				}, nil
			}
			return &modelcall.Completion{
				Content: "turn2",
				Usage: modelcall.TokenUsage{
					Present:                  true,
					PromptTokens:             30000,
					CompletionTokens:         40,
					CacheReadInputTokens:     24000,
					CacheCreationInputTokens: 6000,
				},
			}, nil
		},
	}
}

func TestStandingSplitReuseInvalidationAndLineageBinding(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	clk := promptcachesim.NewFakeClock(time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC))

	var mu sync.Mutex
	curScope := defaultStandingSplitScope()
	var turnIdx int
	var refreshSends atomic.Int32
	stub := newStandingSplitStubProvider(&mu, &turnIdx, &refreshSends)

	tracker := &hostRefreshLedgerTracker{}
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
			mu.Lock()
			defer mu.Unlock()
			return curScope
		},
		RatesFor:       func(string, string) cacherefresh.RateSpec { return testRefreshRates() },
		ProviderLookup: func(string) (modelcall.Provider, error) { return stub, nil },
		Screen:         func(context.Context, modelcall.CompletionRequest) error { return nil },
	})
	defer func() { _ = svc.Close(context.Background()) }()

	fg := svc.WrapForegroundProvider(stub)
	baseTool := []tools.ToolMeta{{Name: "read_file", Description: "read"}}

	seedCold := func(sessID string, baseScope cacherefresh.ScopeFingerprint) {
		mu.Lock()
		turnIdx = 0
		curScope = baseScope
		mu.Unlock()
		req := makeDualTTLRefreshRequest(sessID, "coord", "claude-sonnet-4-6", "standing-v1", "history-1")
		req.Tools = baseTool
		if _, err := fg.Complete(ctx, req); err != nil {
			t.Fatalf("cold turn (%s): %v", sessID, err)
		}
	}

	// 1. Advancing transcript Lineage reuses standing split AND keeps parked
	// CandidatePrefix strictly Lineage-bound.
	seedCold("sess-lineage", curScope)
	mu.Lock()
	curScope.Lineage = "ord:3|seq:3"
	mu.Unlock()
	warmReq := makeDualTTLRefreshRequest("sess-lineage", "coord", "claude-sonnet-4-6", "standing-v1", "history-2")
	warmReq.Tools = baseTool
	if _, err := fg.Complete(ctx, warmReq); err != nil {
		t.Fatalf("warm turn: %v", err)
	}
	if !svc.CacheRefresh.TransferToPark(cacherefresh.Lease{
		SessionID: "sess-lineage", AgentID: "coord", LeaseID: "L-lin",
		Triggers: []cacherefresh.WaitTriggerKind{cacherefresh.TriggerLocalProcess},
	}) {
		t.Fatal("expected standing split reuse across advancing transcript lineage")
	}
	// Mutating Lineage while parked MUST suppress refresh with 0 sends.
	mu.Lock()
	curScope.Lineage = "ord:3|seq:99"
	mu.Unlock()
	clk.Advance(4*time.Minute + 35*time.Second)
	out := svc.CacheRefresh.Step(ctx, "sess-lineage", "coord")
	if !out.Suppressed || out.Reason != "scope_changed" || refreshSends.Load() != 0 {
		t.Fatalf("expected parked candidate to remain lineage-bound (scope_changed, 0 sends), got out=%+v sends=%d", out, refreshSends.Load())
	}

	// 2. Credential, Policy, standing content, and Tools changes MUST each
	// invalidate standing split reuse immediately.
	cases := []struct {
		name   string
		mutate func(s *cacherefresh.ScopeFingerprint, req *modelcall.CompletionRequest)
	}{
		{
			name: "credential_change",
			mutate: func(s *cacherefresh.ScopeFingerprint, _ *modelcall.CompletionRequest) {
				s.Credential = "gen:2|trust:remote"
			},
		},
		{
			name: "policy_change",
			mutate: func(s *cacherefresh.ScopeFingerprint, _ *modelcall.CompletionRequest) {
				s.Policy = "rev:2|srev:1"
			},
		},
		{
			name: "standing_content_change",
			mutate: func(_ *cacherefresh.ScopeFingerprint, req *modelcall.CompletionRequest) {
				req.Messages[0].Content = "standing-v2"
			},
		},
		{
			name: "tools_change",
			mutate: func(_ *cacherefresh.ScopeFingerprint, req *modelcall.CompletionRequest) {
				req.Tools = []tools.ToolMeta{{Name: "read_file", Description: "read"}, {Name: "write_file", Description: "write"}}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sessID := "sess-" + tc.name
			base := cacherefresh.ScopeFingerprint{
				ProviderID:     "anthropic-split",
				Model:          "claude-sonnet-4-6",
				CacheNamespace: "anthropic-split|claude-sonnet-4-6|explicit_breakpoints",
				Route:          "https://api.anthropic.com",
				Credential:     "gen:1|trust:remote",
				Policy:         "rev:1|srev:1",
				Controls:       "thinking:off",
				Lineage:        "ord:1|seq:1",
			}
			seedCold(sessID, base)
			// Consume turn 1 handoff so only a valid turn 2 candidate can arm park.
			svc.CacheRefresh.DropHandoff(sessID, "coord")

			nextScope := base
			nextScope.Lineage = "ord:3|seq:3"
			nextReq := makeDualTTLRefreshRequest(sessID, "coord", "claude-sonnet-4-6", "standing-v1", "history-2")
			nextReq.Tools = baseTool
			tc.mutate(&nextScope, &nextReq)
			mu.Lock()
			curScope = nextScope
			mu.Unlock()
			if _, err := fg.Complete(ctx, nextReq); err != nil {
				t.Fatalf("warm turn (%s): %v", tc.name, err)
			}
			if svc.CacheRefresh.TransferToPark(cacherefresh.Lease{
				SessionID: sessID, AgentID: "coord", LeaseID: "L-" + tc.name,
				Triggers: []cacherefresh.WaitTriggerKind{cacherefresh.TriggerLocalProcess},
			}) {
				t.Fatalf("expected standing split invalidation on %s (TransferToPark must return false)", tc.name)
			}
		})
	}
}
