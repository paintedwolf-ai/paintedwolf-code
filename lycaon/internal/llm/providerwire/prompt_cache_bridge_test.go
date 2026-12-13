package providerwire

import (
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestDecision001OmitsTopLevelRequestMarkerCoveringVolatileTail(t *testing.T) {
	msgs := []api.Message{
		{Role: api.MessageRoleSystem, Content: "standing", PromptCacheBreakpoint: api.PromptCacheTierStanding},
		{Role: api.MessageRoleUser, Content: "history", PromptCacheBreakpoint: api.PromptCacheTierHistory},
		{Role: api.MessageRoleSystem, Content: "volatile tail"},
	}
	req := modelcall.CompletionRequest{Model: "claude-sonnet-4-6", Messages: msgs}

	// 1. Direct Claude Messages (explicit breakpoints) must NOT set RequestMarker.
	explicitPolicy := providerprofile.PromptCachePolicy{
		Mode: providerprofile.PromptCacheExplicitBreakpoints,
		Lifetime: providerprofile.PromptCacheLifetime{
			Standing: providerprofile.CacheDuration(time.Hour),
			History:  providerprofile.CacheDuration(5 * time.Minute),
		},
	}
	proj := ProjectPromptCache(req, explicitPolicy, modelinfo.ModelCapabilities{})
	if proj.RequestMarker {
		t.Fatalf("explicit breakpoints must omit top-level RequestMarker covering volatile tail: %+v", proj)
	}
	if len(proj.Breakpoints) != 2 || proj.Breakpoints[0].Index != 0 || proj.Breakpoints[1].Index != 1 {
		t.Fatalf("expected standing + history breakpoints only, got %+v", proj.Breakpoints)
	}

	// 2. Marker-capable proxy classified as automatic (e.g. OpenRouter Anthropic)
	// must also omit RequestMarker when explicit boundaries cover prefix before volatile tail.
	proxyPolicy := providerprofile.PromptCachePolicy{
		Mode:          providerprofile.PromptCacheAutomaticPrefix,
		Marker:        providerprofile.PromptCacheMarkerCacheControl,
		RequestMarker: true,
	}
	proxyProj := ProjectPromptCache(req, proxyPolicy, modelinfo.ModelCapabilities{})
	if proxyProj.RequestMarker {
		t.Fatalf("marker-capable proxy must omit top-level RequestMarker when explicit boundaries precede volatile tail: %+v", proxyProj)
	}
	if len(proxyProj.Breakpoints) != 2 {
		t.Fatalf("expected 2 explicit boundaries on proxy, got %+v", proxyProj.Breakpoints)
	}
}

func TestBridgePlannerLookback19Vs20Vs21ParallelToolsAndNova(t *testing.T) {
	// Helper to build alternating user/assistant messages after a standing + prior history boundary.
	buildAlternating := func(extraTurns int) ([]api.Message, []PromptCacheBreakpoint) {
		msgs := []api.Message{
			{ID: "sys", Role: api.MessageRoleSystem, Content: "standing", PromptCacheBreakpoint: api.PromptCacheTierStanding},
			{ID: "prior-h", Role: api.MessageRoleUser, Content: "prior history"},
		}
		for i := range extraTurns {
			role := api.MessageRoleAssistant
			if i%2 == 1 {
				role = api.MessageRoleUser
			}
			msgs = append(msgs, api.Message{ID: fmt.Sprintf("m-%d", i), Role: role, Content: fmt.Sprintf("step %d", i)})
		}
		msgs[len(msgs)-1].PromptCacheBreakpoint = api.PromptCacheTierHistory
		bps := []PromptCacheBreakpoint{
			{Index: 0, Tier: api.PromptCacheTierStanding, Lifetime: time.Hour},
			{Index: len(msgs) - 1, Tier: api.PromptCacheTierHistory, Lifetime: 5 * time.Minute},
		}
		return msgs, bps
	}

	t.Run("Claude distance 19 hits within inclusive 20-block lookback; distance 20 requires a bridge", func(t *testing.T) {
		msgs19, bps19 := buildAlternating(19)
		res19 := PlanCheckpointsWithBridge(BridgePlanInput{
			Messages:             msgs19,
			BaseBreakpoints:      bps19,
			MaxSlots:             4,
			LookbackLimit:        20,
			CollapseLikeToolRuns: true,
			PriorBoundaryID:      "prior-h",
			HistoryLifetime:      5 * time.Minute,
		})
		if res19.UsedBridgeSlot || res19.Constraint != BridgeWithinLookback || res19.Distance != 19 {
			t.Fatalf("dist=19: expected BridgeWithinLookback without bridge, got %+v", res19)
		}

		// Distance 20 exceeds 0..19 lookback (current block counts as 1 of 20) -> MUST bridge!
		msgs20, bps20 := buildAlternating(20)
		res20 := PlanCheckpointsWithBridge(BridgePlanInput{
			Messages:             msgs20,
			BaseBreakpoints:      bps20,
			MaxSlots:             4,
			LookbackLimit:        20,
			CollapseLikeToolRuns: true,
			PriorBoundaryID:      "prior-h",
			HistoryLifetime:      5 * time.Minute,
		})
		if !res20.UsedBridgeSlot || res20.Constraint != BridgeApplied || res20.BridgeIndex != 1 || res20.Distance != 20 {
			t.Fatalf("dist=20: expected BridgeApplied at index 1, got %+v", res20)
		}
	})

	t.Run("Claude 30 distinct alternating positions exceeds lookback and places bridge on prior surviving boundary", func(t *testing.T) {
		msgs, bps := buildAlternating(30)
		res := PlanCheckpointsWithBridge(BridgePlanInput{
			Messages:             msgs,
			BaseBreakpoints:      bps,
			MaxSlots:             4,
			LookbackLimit:        20,
			CollapseLikeToolRuns: true,
			PriorBoundaryID:      "prior-h",
			HistoryLifetime:      5 * time.Minute,
		})
		if !res.UsedBridgeSlot || res.Constraint != BridgeApplied || res.BridgeIndex != 1 || len(res.Breakpoints) != 3 {
			t.Fatalf("30 distinct alternating positions must place bridge at index 1, got %+v", res)
		}
		if res.Breakpoints[1].Index != 1 || res.Breakpoints[1].Lifetime != 5*time.Minute {
			t.Fatalf("bridge checkpoint mismatch: %+v", res.Breakpoints)
		}
	})

	t.Run("30 parallel tool uses + 30 tool results collapse on Claude (width != distance)", func(t *testing.T) {
		msgs := []api.Message{
			{ID: "sys", Role: api.MessageRoleSystem, Content: "standing", PromptCacheBreakpoint: api.PromptCacheTierStanding},
			{ID: "prior-h", Role: api.MessageRoleUser, Content: "prior history"},
		}
		calls := make([]api.ToolCall, 30)
		for i := range 30 {
			calls[i] = api.ToolCall{ID: fmt.Sprintf("c%d", i), Name: "read"}
		}
		msgs = append(msgs, api.Message{ID: "asst-parallel", Role: api.MessageRoleAssistant, ToolCalls: calls})
		for i := range 30 {
			msgs = append(msgs, api.Message{
				ID:         fmt.Sprintf("tr-%d", i),
				Role:       api.MessageRoleTool,
				Content:    "ok",
				ToolResult: &api.ToolResult{ToolCallID: fmt.Sprintf("c%d", i), Content: "ok"},
			})
		}
		msgs[len(msgs)-1].PromptCacheBreakpoint = api.PromptCacheTierHistory
		bps := []PromptCacheBreakpoint{
			{Index: 0, Tier: api.PromptCacheTierStanding, Lifetime: time.Hour},
			{Index: len(msgs) - 1, Tier: api.PromptCacheTierHistory, Lifetime: 5 * time.Minute},
		}
		res := PlanCheckpointsWithBridge(BridgePlanInput{
			Messages:             msgs,
			BaseBreakpoints:      bps,
			MaxSlots:             4,
			LookbackLimit:        20,
			CollapseLikeToolRuns: true,
			PriorBoundaryID:      "prior-h",
			HistoryLifetime:      5 * time.Minute,
		})
		// Collapsed distance = 2 (1 tool_use_run + 1 tool_result_run) <= 20!
		if res.UsedBridgeSlot || res.Distance != 2 || res.Constraint != BridgeWithinLookback {
			t.Fatalf("30 parallel tool uses/results should collapse to distance 2 on Claude, got %+v", res)
		}
	})

	t.Run("exact-only route (Nova, LookbackLimit=0) places bridge even at distance 1, and slot limit reports typed constraint", func(t *testing.T) {
		msgs, bps := buildAlternating(1)
		res := PlanCheckpointsWithBridge(BridgePlanInput{
			Messages:        msgs,
			BaseBreakpoints: bps,
			MaxSlots:        4,
			LookbackLimit:   0,
			PriorBoundaryID: "prior-h",
			HistoryLifetime: 5 * time.Minute,
		})
		if !res.UsedBridgeSlot || res.Constraint != BridgeApplied || res.BridgeIndex != 1 {
			t.Fatalf("exact-only route must place bridge at dist=1, got %+v", res)
		}

		// When MaxSlots == 2 (standing + current history already consume all slots),
		// bridge reports typed BridgeSlotLimit constraint.
		resFull := PlanCheckpointsWithBridge(BridgePlanInput{
			Messages:        msgs,
			BaseBreakpoints: bps,
			MaxSlots:        2,
			LookbackLimit:   0,
			PriorBoundaryID: "prior-h",
			HistoryLifetime: 5 * time.Minute,
		})
		if resFull.UsedBridgeSlot || resFull.Constraint != BridgeSlotLimit {
			t.Fatalf("expected BridgeSlotLimit when all slots occupied, got %+v", resFull)
		}
	})
}

func makeBridgeTestTurn1(sess, agentID, cacheNS, model string) modelcall.CompletionRequest {
	cc := &modelcall.RequestControlCapture{}
	cc.RecordEmittedHistoryBoundary(2, "h2", 1)
	return modelcall.CompletionRequest{
		Model:          model,
		ControlCapture: cc,
		Debug:          modelcall.RequestDebug{SessionID: sess, AgentType: "worker", Purpose: "turn"},
		Provenance: &modelcall.PromptProvenance{
			AgentID:        agentID,
			CacheNamespace: cacheNS,
		},
		Tools: []tools.ToolMeta{{Name: "read", Description: "read file", ArgsSchema: map[string]any{"type": "object"}}},
		Messages: []api.Message{
			{ID: "sys", Role: api.MessageRoleSystem, Content: strings.Repeat("standing ", 400), PromptCacheBreakpoint: api.PromptCacheTierStanding},
			{ID: "h1", Role: api.MessageRoleAssistant, Content: "calling read", ToolCalls: []api.ToolCall{{ID: "tc1", Name: "read", Args: map[string]any{"path": "a.go"}}}},
			{ID: "h2", Role: api.MessageRoleTool, ToolResult: &api.ToolResult{
				Tool: "read", ToolCallID: "tc1", Content: "ok",
				Visual: &api.VisualArtifact{ID: "v1", Mime: "image/png", Bytes: []byte("png-a"), Perceive: true},
			}, PromptCacheBreakpoint: api.PromptCacheTierHistory},
		},
	}
}

func extendBridgeTestAlternating(base modelcall.CompletionRequest, extra int) modelcall.CompletionRequest {
	msgs := make([]api.Message, len(base.Messages), len(base.Messages)+extra)
	copy(msgs, base.Messages)
	msgs[len(msgs)-1].PromptCacheBreakpoint = api.PromptCacheTierNone
	for i := range extra {
		role := api.MessageRoleUser
		if i%2 == 1 {
			role = api.MessageRoleAssistant
		}
		msgs = append(msgs, api.Message{ID: fmt.Sprintf("x-%d", i), Role: role, Content: fmt.Sprintf("turn %d", i)})
	}
	msgs[len(msgs)-1].PromptCacheBreakpoint = api.PromptCacheTierHistory
	out := base
	out.Messages = msgs
	return out
}

func TestBridgeLiveScopeDigestNovaAndExpiry(t *testing.T) {
	ClearCommittedHistoryBoundaries()
	t.Cleanup(ClearCommittedHistoryBoundaries)

	claudePolicy := providerprofile.PromptCachePolicy{
		Profile: "anthropic",
		Mode:    providerprofile.PromptCacheExplicitBreakpoints,
		Lifetime: providerprofile.PromptCacheLifetime{
			Standing: providerprofile.CacheDuration(time.Hour),
			History:  providerprofile.CacheDuration(5 * time.Minute),
		},
	}
	novaPolicy := providerprofile.PromptCachePolicy{
		Profile:   "bedrock",
		Mode:      providerprofile.PromptCacheExplicitBreakpoints,
		ColdAfter: providerprofile.CacheDuration(5 * time.Minute),
	}

	t.Run("changed tool args under same ID, changed tool schema, media, or controls invalidate bridge", func(t *testing.T) {
		verifyBridgeDigestInvalidation(t, claudePolicy)
	})
	t.Run("same-type peer workers, route switches, and credential namespaces stay isolated", func(t *testing.T) {
		verifyBridgeScopeIsolation(t, claudePolicy)
	})
	t.Run("Bedrock Nova exact-only lookup and minimum token threshold", func(t *testing.T) {
		verifyBridgeNovaThresholds(t, novaPolicy)
	})
	t.Run("PC02-consistent Claude model minimum bounds including Opus 4.5, older Haiku, and unsourced versions", func(t *testing.T) {
		verifyBridgeClaudeMinBounds(t)
	})
	t.Run("zero cached tokens, standing-only 1h write, or adapter-omitted marker never seed a bridge", func(t *testing.T) {
		verifyBridgeCoverageGuards(t, claudePolicy, novaPolicy)
	})
	t.Run("expired boundary is evicted on lookup and failed/late NotePromptCacheUsage never overwrites", func(t *testing.T) {
		verifyBridgeExpiryAndFailure(t, claudePolicy)
	})
	t.Run("unencodable nested args or tool schema refuses boundary storage and bridge recomputation", func(t *testing.T) {
		verifyBridgeInvalidEncodingRefusesStoreAndBridge(t, claudePolicy)
	})
}

func verifyBridgeDigestInvalidation(t *testing.T, claudePolicy providerprofile.PromptCachePolicy) {
	t.Helper()
	req1 := makeBridgeTestTurn1("s-digest", "w1", "ns1", "claude-sonnet-4-6")
	recordCommittedHistoryBoundary("anthropic-a", req1, claudePolicy, modelcall.TokenUsage{PromptTokens: 3500, CacheCreationInputTokens: 3500, Present: true}, time.Now().UTC())

	req2 := extendBridgeTestAlternating(req1, 22)
	projOK := ProjectPromptCacheForRoute("anthropic-a", req2, claudePolicy, modelinfo.ModelCapabilities{})
	if projOK.BridgeConstraint != BridgeApplied || projOK.BridgeIndex != 2 {
		t.Fatalf("unchanged prefix expected BridgeApplied at 2, got %+v", projOK)
	}

	reqArgs := extendBridgeTestAlternating(req1, 22)
	reqArgs.Messages[1].ToolCalls = []api.ToolCall{{ID: "tc1", Name: "read", Args: map[string]any{"path": "b.go"}}}
	if proj := ProjectPromptCacheForRoute("anthropic-a", reqArgs, claudePolicy, modelinfo.ModelCapabilities{}); proj.BridgeConstraint != BridgePriorNotSurviving || proj.BridgeIndex != -1 {
		t.Fatalf("changed tool args under same ID must invalidate bridge, got %+v", proj)
	}

	reqTool := extendBridgeTestAlternating(req1, 22)
	reqTool.Tools = []tools.ToolMeta{{Name: "read", Description: "read file v2", ArgsSchema: map[string]any{"type": "object"}}}
	if proj := ProjectPromptCacheForRoute("anthropic-a", reqTool, claudePolicy, modelinfo.ModelCapabilities{}); proj.BridgeConstraint != BridgePriorNotSurviving {
		t.Fatalf("changed tool schema must invalidate bridge, got %+v", proj)
	}

	reqMedia := extendBridgeTestAlternating(req1, 22)
	trCopy := *reqMedia.Messages[2].ToolResult
	trCopy.Visual = &api.VisualArtifact{ID: "v1", Mime: "image/png", Bytes: []byte("png-b"), Perceive: true}
	reqMedia.Messages[2].ToolResult = &trCopy
	if proj := ProjectPromptCacheForRoute("anthropic-a", reqMedia, claudePolicy, modelinfo.ModelCapabilities{}); proj.BridgeConstraint != BridgePriorNotSurviving {
		t.Fatalf("changed visual media must invalidate bridge, got %+v", proj)
	}

	reqCtrl := extendBridgeTestAlternating(req1, 22)
	reqCtrl.Think = modelcall.ThinkHigh
	if proj := ProjectPromptCacheForRoute("anthropic-a", reqCtrl, claudePolicy, modelinfo.ModelCapabilities{}); proj.BridgeConstraint != BridgePriorNotSurviving {
		t.Fatalf("changed controls must invalidate bridge, got %+v", proj)
	}
}

func verifyBridgeScopeIsolation(t *testing.T, claudePolicy providerprofile.PromptCachePolicy) {
	t.Helper()
	req1 := makeBridgeTestTurn1("s-iso", "worker-1", "cred-a", "claude-sonnet-4-6")
	recordCommittedHistoryBoundary("route-a", req1, claudePolicy, modelcall.TokenUsage{PromptTokens: 3500, CacheCreationInputTokens: 3500, Present: true}, time.Now().UTC())

	reqPeer := extendBridgeTestAlternating(makeBridgeTestTurn1("s-iso", "worker-2", "cred-a", "claude-sonnet-4-6"), 22)
	if proj := ProjectPromptCacheForRoute("route-a", reqPeer, claudePolicy, modelinfo.ModelCapabilities{}); proj.BridgeIndex != -1 {
		t.Fatalf("peer worker-2 must not see worker-1 boundary: %+v", proj)
	}

	reqRoute := extendBridgeTestAlternating(req1, 22)
	if proj := ProjectPromptCacheForRoute("route-b", reqRoute, claudePolicy, modelinfo.ModelCapabilities{}); proj.BridgeIndex != -1 {
		t.Fatalf("route-b must not see route-a boundary: %+v", proj)
	}

	reqCred := extendBridgeTestAlternating(makeBridgeTestTurn1("s-iso", "worker-1", "cred-b", "claude-sonnet-4-6"), 22)
	if proj := ProjectPromptCacheForRoute("route-a", reqCred, claudePolicy, modelinfo.ModelCapabilities{}); proj.BridgeIndex != -1 {
		t.Fatalf("cred-b must not see cred-a boundary: %+v", proj)
	}
}

func verifyBridgeNovaThresholds(t *testing.T, novaPolicy providerprofile.PromptCachePolicy) {
	t.Helper()
	reqNova := makeBridgeTestTurn1("s-nova", "w1", "ns1", "amazon.nova-pro-v1:0")
	recordCommittedHistoryBoundary("bedrock-1", reqNova, novaPolicy, modelcall.TokenUsage{PromptTokens: 1500, CacheCreationInputTokens: 1500, Present: true}, time.Now().UTC())
	if proj := ProjectPromptCacheForRoute("bedrock-1", extendBridgeTestAlternating(reqNova, 1), novaPolicy, modelinfo.ModelCapabilities{}); proj.BridgeConstraint != BridgeApplied || proj.BridgeIndex != 2 {
		t.Fatalf("Nova exact-only must bridge at distance 1, got %+v", proj)
	}

	reqNovaSmall := makeBridgeTestTurn1("s-nova-small", "w1", "ns1", "amazon.nova-pro-v1:0")
	recordCommittedHistoryBoundary("bedrock-1", reqNovaSmall, novaPolicy, modelcall.TokenUsage{PromptTokens: 500, CacheCreationInputTokens: 500, Present: true}, time.Now().UTC())
	if proj := ProjectPromptCacheForRoute("bedrock-1", extendBridgeTestAlternating(reqNovaSmall, 1), novaPolicy, modelinfo.ModelCapabilities{}); proj.BridgeConstraint != BridgeBelowMinPrefix || proj.BridgeIndex != -1 {
		t.Fatalf("Nova below 1000 tokens must report BridgeBelowMinPrefix, got %+v", proj)
	}

	reqNovaBig := makeBridgeTestTurn1("s-nova-big", "w1", "ns1", "amazon.nova-pro-v1:0")
	recordCommittedHistoryBoundary("bedrock-1", reqNovaBig, novaPolicy, modelcall.TokenUsage{PromptTokens: 25000, CacheCreationInputTokens: 25000, Present: true}, time.Now().UTC())
	if proj := ProjectPromptCacheForRoute("bedrock-1", extendBridgeTestAlternating(reqNovaBig, 1), novaPolicy, modelinfo.ModelCapabilities{}); proj.BridgeConstraint != BridgeAboveMaxPrefix || proj.BridgeIndex != -1 {
		t.Fatalf("Nova above 20000 tokens must report BridgeAboveMaxPrefix, got %+v", proj)
	}
}

func verifyBridgeClaudeMinBounds(t *testing.T) {
	t.Helper()
	cases := []struct {
		model   string
		wantMin int
	}{
		{"claude-opus-4-5", 4096},
		{"claude-opus-4-6", 4096},
		{"claude-haiku-4-5", 4096},
		{"claude-sonnet-4-6", 2048},
		{"claude-3-5-haiku-20241022", 2048},
		{"claude-3-haiku-20240307", 2048},
		{"claude-sonnet-4-5", 1024},
		{"claude-opus-4-1", 1024},
		{"claude-opus-4-7", 0}, // unsourced version must not guess
	}
	for _, tc := range cases {
		if got := claudeMinEligibleTokens(tc.model); got != tc.wantMin {
			t.Fatalf("claudeMinEligibleTokens(%q) = %d, want %d", tc.model, got, tc.wantMin)
		}
	}
}

func verifyBridgeCoverageGuards(t *testing.T, claudePolicy, novaPolicy providerprofile.PromptCachePolicy) {
	t.Helper()
	reqZero := makeBridgeTestTurn1("s-zero-cache", "w1", "ns1", "claude-sonnet-4-6")
	recordCommittedHistoryBoundary("anthropic-a", reqZero, claudePolicy, modelcall.TokenUsage{PromptTokens: 5000, Present: true}, time.Now().UTC())
	if proj := ProjectPromptCacheForRoute("anthropic-a", extendBridgeTestAlternating(reqZero, 22), claudePolicy, modelinfo.ModelCapabilities{}); proj.BridgeIndex != -1 {
		t.Fatalf("zero cached tokens must never seed a bridge, got %+v", proj)
	}

	reqStandingOnly := makeBridgeTestTurn1("s-standing-only", "w1", "ns1", "claude-sonnet-4-6")
	recordCommittedHistoryBoundary("anthropic-a", reqStandingOnly, claudePolicy, modelcall.TokenUsage{
		PromptTokens: 4000, CacheCreationInputTokens: 2500, CacheCreation1HInputTokens: 2500, Present: true,
	}, time.Now().UTC())
	if proj := ProjectPromptCacheForRoute("anthropic-a", extendBridgeTestAlternating(reqStandingOnly, 22), claudePolicy, modelinfo.ModelCapabilities{}); proj.BridgeIndex != -1 {
		t.Fatalf("standing-only 1h write must not seed a history bridge, got %+v", proj)
	}

	reqOmitted := makeBridgeTestTurn1("s-omitted", "w1", "ns1", "claude-sonnet-4-6")
	reqOmitted.ControlCapture = &modelcall.RequestControlCapture{}
	recordCommittedHistoryBoundary("anthropic-a", reqOmitted, claudePolicy, modelcall.TokenUsage{PromptTokens: 4000, CacheCreationInputTokens: 3500, Present: true}, time.Now().UTC())
	if proj := ProjectPromptCacheForRoute("anthropic-a", extendBridgeTestAlternating(reqOmitted, 22), claudePolicy, modelinfo.ModelCapabilities{}); proj.BridgeIndex != -1 {
		t.Fatalf("adapter-omitted history marker must not seed a bridge, got %+v", proj)
	}

	reqNilCC := makeBridgeTestTurn1("s-nil-cc", "w1", "ns1", "claude-sonnet-4-6")
	reqNilCC.ControlCapture = nil
	recordCommittedHistoryBoundary("anthropic-a", reqNilCC, claudePolicy, modelcall.TokenUsage{PromptTokens: 4000, CacheCreationInputTokens: 3500, Present: true}, time.Now().UTC())
	if proj := ProjectPromptCacheForRoute("anthropic-a", extendBridgeTestAlternating(reqNilCC, 22), claudePolicy, modelinfo.ModelCapabilities{}); proj.BridgeIndex != -1 {
		t.Fatalf("nil adapter capture must fail closed and not seed a bridge, got %+v", proj)
	}

	reqStandRead := makeBridgeTestTurn1("s-stand-read", "w1", "ns1", "claude-sonnet-4-6")
	recordCommittedHistoryBoundary("anthropic-a", reqStandRead, claudePolicy, modelcall.TokenUsage{PromptTokens: 1000, CacheReadInputTokens: 1000, Present: true}, time.Now().UTC())
	if proj := ProjectPromptCacheForRoute("anthropic-a", extendBridgeTestAlternating(reqStandRead, 22), claudePolicy, modelinfo.ModelCapabilities{}); proj.BridgeIndex != -1 {
		t.Fatalf("standing-only read with zero writes must not seed a history bridge, got %+v", proj)
	}

	reqSameTTLStand := makeBridgeTestTurn1("s-same-ttl-stand", "w1", "ns1", "claude-sonnet-4-6")
	recordCommittedHistoryBoundary("anthropic-a", reqSameTTLStand, novaPolicy, modelcall.TokenUsage{PromptTokens: 4000, CacheCreationInputTokens: 1000, Present: true}, time.Now().UTC())
	if proj := ProjectPromptCacheForRoute("anthropic-a", extendBridgeTestAlternating(reqSameTTLStand, 1), novaPolicy, modelinfo.ModelCapabilities{}); proj.BridgeIndex != -1 {
		t.Fatalf("same-TTL standing-only write with uncached target must not seed a history bridge, got %+v", proj)
	}

	reqMixedPartial := makeBridgeTestTurn1("s-mixed-partial", "w1", "ns1", "claude-sonnet-4-6")
	recordCommittedHistoryBoundary("anthropic-a", reqMixedPartial, claudePolicy, modelcall.TokenUsage{PromptTokens: 4000, CacheReadInputTokens: 2000, CacheCreationInputTokens: 1200, Present: true}, time.Now().UTC())
	if proj := ProjectPromptCacheForRoute("anthropic-a", extendBridgeTestAlternating(reqMixedPartial, 22), claudePolicy, modelinfo.ModelCapabilities{}); proj.BridgeIndex != -1 {
		t.Fatalf("mixed read+write leaving final target uncached must not seed a bridge, got %+v", proj)
	}

	verifyBridgeTailAndMissingTotalGuards(t, claudePolicy)
}

func verifyBridgeTailAndMissingTotalGuards(t *testing.T, claudePolicy providerprofile.PromptCachePolicy) {
	t.Helper()
	reqBridgeWithTail := makeBridgeTestTurn1("s-bridge-tail", "w1", "ns1", "claude-sonnet-4-6")
	reqBridgeWithTail.Messages = append(reqBridgeWithTail.Messages, api.Message{
		ID:      "tail-1",
		Role:    api.MessageRoleSystem,
		Content: strings.Repeat("volatile tail context ", 20),
	})
	ccBridgeTail := &modelcall.RequestControlCapture{}
	ccBridgeTail.RecordEmittedHistoryBoundary(2, "h2", 2)
	reqBridgeWithTail.ControlCapture = ccBridgeTail
	recordCommittedHistoryBoundary("anthropic-a", reqBridgeWithTail, claudePolicy, modelcall.TokenUsage{
		PromptTokens: 2130, CacheReadInputTokens: 2000, CacheCreationInputTokens: 100, Present: true,
	}, time.Now().UTC())
	if proj := ProjectPromptCacheForRoute("anthropic-a", extendBridgeTestAlternating(reqBridgeWithTail, 22), claudePolicy, modelinfo.ModelCapabilities{}); proj.BridgeIndex != -1 {
		t.Fatalf("ambiguous bridge+tail partial coverage must decline to advance, got %+v", proj)
	}

	reqMissingTotal := makeBridgeTestTurn1("s-missing-total", "w1", "ns1", "claude-sonnet-4-6")
	recordCommittedHistoryBoundary("anthropic-a", reqMissingTotal, claudePolicy, modelcall.TokenUsage{PromptTokens: 0, CacheCreationInputTokens: 3500, Present: true}, time.Now().UTC())
	if proj := ProjectPromptCacheForRoute("anthropic-a", extendBridgeTestAlternating(reqMissingTotal, 22), claudePolicy, modelinfo.ModelCapabilities{}); proj.BridgeIndex != -1 {
		t.Fatalf("missing PromptTokens total must not seed a bridge, got %+v", proj)
	}

	reqDualTailOK := makeBridgeTestTurn1("s-dual-tail-ok", "w1", "ns1", "claude-sonnet-4-6")
	reqDualTailOK.Messages = append(reqDualTailOK.Messages, api.Message{ID: "tail-1", Role: api.MessageRoleSystem, Content: "volatile tail"})
	recordCommittedHistoryBoundary("anthropic-a", reqDualTailOK, claudePolicy, modelcall.TokenUsage{
		PromptTokens: 4100, CacheReadInputTokens: 2000, CacheCreationInputTokens: 2000, Present: true,
	}, time.Now().UTC())
	if proj := ProjectPromptCacheForRoute("anthropic-a", extendBridgeTestAlternating(makeBridgeTestTurn1("s-dual-tail-ok", "w1", "ns1", "claude-sonnet-4-6"), 22), claudePolicy, modelinfo.ModelCapabilities{}); proj.BridgeConstraint != BridgeApplied || proj.BridgeIndex != 2 {
		t.Fatalf("unambiguous dual-TTL sole 5m marker with nonempty tail should seed bridge, got %+v", proj)
	}
}

func verifyBridgeExpiryAndFailure(t *testing.T, claudePolicy providerprofile.PromptCachePolicy) {
	t.Helper()
	reqExp := makeBridgeTestTurn1("s-exp", "w1", "ns1", "claude-sonnet-4-6")
	past := time.Now().UTC().Add(-10 * time.Minute)
	recordCommittedHistoryBoundary("anthropic-a", reqExp, claudePolicy, modelcall.TokenUsage{PromptTokens: 4000, CacheCreationInputTokens: 3500, Present: true}, past)
	if proj := ProjectPromptCacheForRoute("anthropic-a", extendBridgeTestAlternating(reqExp, 22), claudePolicy, modelinfo.ModelCapabilities{}); proj.BridgeIndex != -1 {
		t.Fatalf("expired prior boundary must be evicted, got %+v", proj)
	}

	reqFail := makeBridgeTestTurn1("s-fail", "w1", "ns1", "claude-sonnet-4-6")
	NotePromptCacheUsage("anthropic-a", reqFail, providerprofile.Profile{PromptCache: claudePolicy}, modelcall.TokenUsage{PromptTokens: 4000, CacheCreationInputTokens: 3500, Present: true}, time.Now().UTC(), true)
	if proj := ProjectPromptCacheForRoute("anthropic-a", extendBridgeTestAlternating(reqFail, 22), claudePolicy, modelinfo.ModelCapabilities{}); proj.BridgeIndex != -1 {
		t.Fatalf("failed completion must not seed prior boundary, got %+v", proj)
	}
}

func verifyBridgeInvalidEncodingRefusesStoreAndBridge(t *testing.T, claudePolicy providerprofile.PromptCachePolicy) {
	t.Helper()
	// Invalid nested tool-call arg (NaN) must prevent storing a boundary.
	reqBadArg := makeBridgeTestTurn1("s-bad-arg", "w1", "ns1", "claude-sonnet-4-6")
	reqBadArg.Messages[1].ToolCalls = []api.ToolCall{{ID: "tc1", Name: "read", Args: map[string]any{"bad": math.NaN()}}}
	recordCommittedHistoryBoundary("anthropic-a", reqBadArg, claudePolicy, modelcall.TokenUsage{PromptTokens: 3500, CacheCreationInputTokens: 3500, Present: true}, time.Now().UTC())
	keyBadArg := priorBoundaryScopeKey("anthropic-a", reqBadArg, claudePolicy)
	if _, ok := globalPriorBoundaryStore.lookup(keyBadArg, time.Now().UTC()); ok {
		t.Fatal("invalid nested tool arg must refuse storing prior boundary")
	}

	// Invalid nested tool schema (chan int) must prevent storing a boundary.
	reqBadSchema := makeBridgeTestTurn1("s-bad-schema", "w1", "ns1", "claude-sonnet-4-6")
	reqBadSchema.Tools = []tools.ToolMeta{{Name: "read", ArgsSchema: map[string]any{"bad": make(chan int)}}}
	recordCommittedHistoryBoundary("anthropic-a", reqBadSchema, claudePolicy, modelcall.TokenUsage{PromptTokens: 3500, CacheCreationInputTokens: 3500, Present: true}, time.Now().UTC())
	keyBadSchema := priorBoundaryScopeKey("anthropic-a", reqBadSchema, claudePolicy)
	if _, ok := globalPriorBoundaryStore.lookup(keyBadSchema, time.Now().UTC()); ok {
		t.Fatal("invalid nested tool schema must refuse storing prior boundary")
	}

	// Valid Turn 1 stored -> Turn 2 with invalid nested schema or arg must refuse bridge on recomputation.
	reqValid := makeBridgeTestTurn1("s-bad-recomp", "w1", "ns1", "claude-sonnet-4-6")
	recordCommittedHistoryBoundary("anthropic-a", reqValid, claudePolicy, modelcall.TokenUsage{PromptTokens: 3500, CacheCreationInputTokens: 3500, Present: true}, time.Now().UTC())
	reqRecompBadSchema := extendBridgeTestAlternating(reqValid, 22)
	reqRecompBadSchema.Tools = []tools.ToolMeta{{Name: "read", ArgsSchema: map[string]any{"bad": make(chan int)}}}
	if proj := ProjectPromptCacheForRoute("anthropic-a", reqRecompBadSchema, claudePolicy, modelinfo.ModelCapabilities{}); proj.BridgeConstraint != BridgePriorNotSurviving || proj.BridgeIndex != -1 {
		t.Fatalf("failed schema recomputation must refuse bridge, got %+v", proj)
	}
	reqRecompBadArg := extendBridgeTestAlternating(reqValid, 22)
	reqRecompBadArg.Messages[1].ToolCalls = []api.ToolCall{{ID: "tc1", Name: "read", Args: map[string]any{"bad": math.NaN()}}}
	if proj := ProjectPromptCacheForRoute("anthropic-a", reqRecompBadArg, claudePolicy, modelinfo.ModelCapabilities{}); proj.BridgeConstraint != BridgePriorNotSurviving || proj.BridgeIndex != -1 {
		t.Fatalf("failed nested arg recomputation must refuse bridge, got %+v", proj)
	}

	// Direct PlanCheckpointsWithBridge with zero PriorPrefixDigest must also refuse bridge when encoding fails.
	res := PlanCheckpointsWithBridge(BridgePlanInput{
		Messages: reqRecompBadArg.Messages,
		BaseBreakpoints: []PromptCacheBreakpoint{
			{Index: 0, Tier: api.PromptCacheTierStanding, Lifetime: time.Hour},
			{Index: len(reqRecompBadArg.Messages) - 1, Tier: api.PromptCacheTierHistory, Lifetime: 5 * time.Minute},
		},
		MaxSlots:        4,
		LookbackLimit:   20,
		PriorBoundaryID: "h2",
		HistoryLifetime: 5 * time.Minute,
	})
	if res.UsedBridgeSlot || res.Constraint != BridgePriorNotSurviving {
		t.Fatalf("zero PriorPrefixDigest with unencodable row must still refuse bridge, got %+v", res)
	}
}

func TestPlanCheckpointsWithBridgeProjectedWirePositions(t *testing.T) {
	t.Run("mixed multi-block assistant rows respect exact physical 19 vs 20 lookback boundary", func(t *testing.T) {
		verifyProjectedBoundary19Vs20(t)
	})
	t.Run("seven text+tool_use/tool_result exchanges have 21 physical positions and emit bridge", func(t *testing.T) {
		verifyProjectedSevenExchanges(t)
	})
	t.Run("unrepresentable prior boundary (omitted unpaired tool or thinking-only) reports BridgeIneligiblePosition", func(t *testing.T) {
		verifyProjectedUnrepresentablePrior(t)
	})
	t.Run("OpenAI preserves 3-slot limit separately from Claude and Bedrock 4-slot limits", func(t *testing.T) {
		verifyOpenAIAndClaudeSlotLimits(t)
	})
}

func verifyProjectedBoundary19Vs20(t *testing.T) {
	t.Helper()
	build := func(includeFifthThinking bool) ([]api.Message, []ProjectedWirePosition, []PromptCacheBreakpoint) {
		msgs := []api.Message{
			{ID: "sys", Role: api.MessageRoleSystem, Content: "standing", PromptCacheBreakpoint: api.PromptCacheTierStanding},
			{ID: "prior-h", Role: api.MessageRoleUser, Content: "prior history"},
		}
		positions := []ProjectedWirePosition{
			{SourceIndex: 0, Section: "system", Markable: true},
			{SourceIndex: 1, Section: "messages", Markable: true},
		}
		for ex := range 5 {
			asstIdx := len(msgs)
			msgs = append(msgs, api.Message{
				ID:        fmt.Sprintf("asst-%d", ex),
				Role:      api.MessageRoleAssistant,
				Content:   fmt.Sprintf("step %d", ex),
				ToolCalls: []api.ToolCall{{ID: fmt.Sprintf("c-%d", ex), Name: "read"}},
			})
			if ex < 4 || includeFifthThinking {
				positions = append(positions, ProjectedWirePosition{SourceIndex: asstIdx, Section: "messages", Markable: false})
			}
			positions = append(positions,
				ProjectedWirePosition{SourceIndex: asstIdx, Section: "messages", Markable: true},
				ProjectedWirePosition{SourceIndex: asstIdx, Section: "messages", CollapsedKind: "tool_use", Markable: true},
			)
			trIdx := len(msgs)
			msgs = append(msgs, api.Message{
				ID:         fmt.Sprintf("tr-%d", ex),
				Role:       api.MessageRoleTool,
				ToolResult: &api.ToolResult{ToolCallID: fmt.Sprintf("c-%d", ex), Content: "ok"},
			})
			positions = append(positions, ProjectedWirePosition{SourceIndex: trIdx, Section: "messages", CollapsedKind: "tool_result", Markable: true})
		}
		lastIdx := len(msgs) - 1
		msgs[lastIdx].PromptCacheBreakpoint = api.PromptCacheTierHistory
		bps := []PromptCacheBreakpoint{
			{Index: 0, Tier: api.PromptCacheTierStanding, Lifetime: time.Hour},
			{Index: lastIdx, Tier: api.PromptCacheTierHistory, Lifetime: 5 * time.Minute},
		}
		return msgs, positions, bps
	}

	msgs19, pos19, bps19 := build(false)
	res19 := PlanCheckpointsWithBridge(BridgePlanInput{
		Messages: msgs19, ProjectedPositions: pos19, BaseBreakpoints: bps19,
		MaxSlots: 4, LookbackLimit: 20, CollapseLikeToolRuns: true, PriorBoundaryID: "prior-h", HistoryLifetime: 5 * time.Minute,
	})
	if res19.UsedBridgeSlot || res19.Constraint != BridgeWithinLookback || res19.Distance != 19 {
		t.Fatalf("physical dist=19: want BridgeWithinLookback without bridge, got %+v", res19)
	}

	msgs20, pos20, bps20 := build(true)
	res20 := PlanCheckpointsWithBridge(BridgePlanInput{
		Messages: msgs20, ProjectedPositions: pos20, BaseBreakpoints: bps20,
		MaxSlots: 4, LookbackLimit: 20, CollapseLikeToolRuns: true, PriorBoundaryID: "prior-h", HistoryLifetime: 5 * time.Minute,
	})
	if !res20.UsedBridgeSlot || res20.Constraint != BridgeApplied || res20.BridgeIndex != 1 || res20.Distance != 20 {
		t.Fatalf("physical dist=20: want BridgeApplied at index 1, got %+v", res20)
	}
}

func verifyProjectedSevenExchanges(t *testing.T) {
	t.Helper()
	msgs := []api.Message{
		{ID: "sys", Role: api.MessageRoleSystem, Content: "standing", PromptCacheBreakpoint: api.PromptCacheTierStanding},
		{ID: "prior-h", Role: api.MessageRoleUser, Content: "prior history"},
	}
	positions := []ProjectedWirePosition{
		{SourceIndex: 0, Section: "system", Markable: true},
		{SourceIndex: 1, Section: "messages", Markable: true},
	}
	for ex := range 7 {
		asstIdx := len(msgs)
		msgs = append(msgs, api.Message{
			ID:        fmt.Sprintf("a-%d", ex),
			Role:      api.MessageRoleAssistant,
			Content:   fmt.Sprintf("thinking aloud %d", ex),
			ToolCalls: []api.ToolCall{{ID: fmt.Sprintf("call-%d", ex), Name: "read"}},
		})
		positions = append(positions,
			ProjectedWirePosition{SourceIndex: asstIdx, Section: "messages", Markable: true},
			ProjectedWirePosition{SourceIndex: asstIdx, Section: "messages", CollapsedKind: "tool_use", Markable: true},
		)
		trIdx := len(msgs)
		msgs = append(msgs, api.Message{
			ID:         fmt.Sprintf("t-%d", ex),
			Role:       api.MessageRoleTool,
			ToolResult: &api.ToolResult{ToolCallID: fmt.Sprintf("call-%d", ex), Content: "ok"},
		})
		positions = append(positions, ProjectedWirePosition{SourceIndex: trIdx, Section: "messages", CollapsedKind: "tool_result", Markable: true})
	}
	lastIdx := len(msgs) - 1
	msgs[lastIdx].PromptCacheBreakpoint = api.PromptCacheTierHistory
	res := PlanCheckpointsWithBridge(BridgePlanInput{
		Messages: msgs, ProjectedPositions: positions,
		BaseBreakpoints: []PromptCacheBreakpoint{
			{Index: 0, Tier: api.PromptCacheTierStanding, Lifetime: time.Hour},
			{Index: lastIdx, Tier: api.PromptCacheTierHistory, Lifetime: 5 * time.Minute},
		},
		MaxSlots: 4, LookbackLimit: 20, CollapseLikeToolRuns: true, PriorBoundaryID: "prior-h", HistoryLifetime: 5 * time.Minute,
	})
	if !res.UsedBridgeSlot || res.Constraint != BridgeApplied || res.BridgeIndex != 1 || res.Distance != 21 {
		t.Fatalf("7 multi-block exchanges: want BridgeApplied at index 1 with dist=21, got %+v", res)
	}
}

func verifyProjectedUnrepresentablePrior(t *testing.T) {
	t.Helper()
	msgs := []api.Message{
		{ID: "sys", Role: api.MessageRoleSystem, Content: "standing", PromptCacheBreakpoint: api.PromptCacheTierStanding},
		{ID: "u-0", Role: api.MessageRoleUser, Content: "hello"},
		{ID: "unpaired", Role: api.MessageRoleTool, ToolResult: &api.ToolResult{ToolCallID: "missing", Content: "orphan"}},
		{ID: "thinking-only", Role: api.MessageRoleAssistant},
		{ID: "cur", Role: api.MessageRoleUser, Content: "latest", PromptCacheBreakpoint: api.PromptCacheTierHistory},
	}
	positions := []ProjectedWirePosition{
		{SourceIndex: 0, Section: "system", Markable: true},
		{SourceIndex: 1, Section: "messages", Markable: true},
		{SourceIndex: 3, Section: "messages", Markable: false},
		{SourceIndex: 4, Section: "messages", Markable: true},
	}
	bps := []PromptCacheBreakpoint{
		{Index: 0, Tier: api.PromptCacheTierStanding, Lifetime: time.Hour},
		{Index: 4, Tier: api.PromptCacheTierHistory, Lifetime: 5 * time.Minute},
	}
	for _, priorID := range []string{"unpaired", "thinking-only"} {
		res := PlanCheckpointsWithBridge(BridgePlanInput{
			Messages: msgs, ProjectedPositions: positions, BaseBreakpoints: bps,
			MaxSlots: 4, LookbackLimit: 0, PriorBoundaryID: priorID, HistoryLifetime: 5 * time.Minute,
		})
		if res.UsedBridgeSlot || res.Constraint != BridgeIneligiblePosition {
			t.Fatalf("priorID=%q: want BridgeIneligiblePosition, got %+v", priorID, res)
		}
	}
}

func verifyOpenAIAndClaudeSlotLimits(t *testing.T) {
	t.Helper()
	if OpenAIExplicitBreakpointLimit != 3 {
		t.Fatalf("OpenAIExplicitBreakpointLimit = %d, want 3", OpenAIExplicitBreakpointLimit)
	}
	if AnthropicExplicitBreakpointLimit != 4 || BedrockCacheCheckpointLimit != 4 {
		t.Fatalf("Anthropic=%d Bedrock=%d, want 4", AnthropicExplicitBreakpointLimit, BedrockCacheCheckpointLimit)
	}
	openAIRules := explicitProfileBridgeRules(providerprofile.PromptCachePolicy{
		Profile: "openai",
		Mode:    providerprofile.PromptCacheExplicitBreakpoints,
		Marker:  providerprofile.PromptCacheMarkerBreakpoint,
	}, "gpt-5.6")
	if openAIRules.MaxSlots != 3 || openAIRules.LookbackLimit != 0 {
		t.Fatalf("openAI rules = %+v, want MaxSlots=3 LookbackLimit=0", openAIRules)
	}
	claudeRules := explicitProfileBridgeRules(providerprofile.PromptCachePolicy{
		Profile: "anthropic",
		Mode:    providerprofile.PromptCacheExplicitBreakpoints,
	}, "claude-sonnet-4-6")
	if claudeRules.MaxSlots != 4 || claudeRules.LookbackLimit != 20 {
		t.Fatalf("claude rules = %+v, want MaxSlots=4 LookbackLimit=20", claudeRules)
	}
}
