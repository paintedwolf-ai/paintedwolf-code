package anthropic

import (
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerwire"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

func TestAnthropicEmissionCoupledProvenanceHandlesUnresolvedArtifactsAndUnpairedTools(t *testing.T) {
	// Non-vision model: ArtifactIDs must NOT emit phantom image blocks that shift
	// the next coalesced user message's BlockIndex. Unpaired tool results must
	// also be omitted without shifting following blocks.
	p := New("anthropic-test", "http://127.0.0.1:1", "k", []modelinfo.Entry{
		{ID: "claude-sonnet-4-6", Capabilities: modelinfo.ModelCapabilities{Vision: modelinfo.Evidence(modelinfo.CapabilityUnsupported, "test")}},
	})

	buildReq := func(followUpText string) (modelcall.CompletionRequest, []byte) {
		msgs := []api.Message{
			{Role: api.MessageRoleSystem, Content: "standing rules"},
			{Role: api.MessageRoleUser, Content: "first user msg", ArtifactIDs: []string{"art-missing-1", "art-missing-2"}},
			{Role: api.MessageRoleTool, Content: "orphan tool result", ToolResult: &api.ToolResult{ToolCallID: "orphan-call", Content: "orphan tool result"}},
			{Role: api.MessageRoleUser, Content: followUpText},
		}
		prov := &modelcall.PromptProvenance{
			Sources: []modelcall.PromptSourceEntry{
				{SourceID: "standing:rules", Tier: modelcall.PromptSourceTierStanding, MessageIndex: 0},
				{SourceID: "hist:user-1", Tier: modelcall.PromptSourceTierHistory, MessageIndex: 1},
				{SourceID: "hist:orphan-tool", Tier: modelcall.PromptSourceTierHistory, MessageIndex: 2},
				{SourceID: "hist:user-2", Tier: modelcall.PromptSourceTierHistory, MessageIndex: 3},
			},
		}
		req := modelcall.CompletionRequest{
			Model:          "claude-sonnet-4-6",
			Messages:       msgs,
			Provenance:     prov,
			ControlCapture: &modelcall.RequestControlCapture{},
		}
		wireReq := p.prepareWithProvenance(&req, false)
		body, err := literaljson.Marshal(wireReq)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		req.ControlCapture.RecordDispatchWithDialect(req, modelcall.WireDialectAnthropic, body)
		return req, body
	}

	req1, _ := buildReq("follow-up v1")
	cap1 := req1.ControlCapture.Provenance()
	if cap1 == nil {
		t.Fatal("expected captured provenance")
	}
	var msgBlocks []modelcall.WireBlockProvenance
	for _, wb := range cap1.WireBlocks {
		if wb.Section == modelcall.ModelInputMessage {
			msgBlocks = append(msgBlocks, wb)
		}
	}
	if len(msgBlocks) != 2 {
		t.Fatalf("expected 2 emitted message blocks, got %d: %+v", len(msgBlocks), msgBlocks)
	}
	if msgBlocks[0].MessageIndex != 0 || msgBlocks[0].BlockIndex != 0 || msgBlocks[0].Sources[0].SourceID != "hist:user-1" {
		t.Fatalf("unexpected block 0: %+v", msgBlocks[0])
	}
	if msgBlocks[1].MessageIndex != 0 || msgBlocks[1].BlockIndex != 1 || msgBlocks[1].Sources[0].SourceID != "hist:user-2" {
		t.Fatalf("unexpected block 1: %+v", msgBlocks[1])
	}

	ledger := providerwire.NewPromptCacheLedger()
	scope := providerwire.PromptCacheScope("anthropic-test", "claude-sonnet-4-6", modelcall.RequestDebug{SessionID: "s1", AgentType: "a1", Purpose: "turn"})
	t0 := time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)
	ledger.Observe(scope, req1, p.Profile().PromptCache, modelcall.TokenUsage{Present: true, PromptTokens: 200, CacheCreationInputTokens: 200}, t0, t0.Add(time.Second), false)

	req2, _ := buildReq("follow-up v2")
	obs := ledger.Observe(scope, req2, p.Profile().PromptCache, modelcall.TokenUsage{Present: true, PromptTokens: 200, CacheReadInputTokens: 100, CacheCreationInputTokens: 100}, t0.Add(2*time.Second), t0.Add(3*time.Second), false)
	if len(obs.SemanticChanges) != 1 || obs.SemanticChanges[0].SourceID != "hist:user-2" {
		t.Fatalf("expected only hist:user-2 to change, got %+v", obs.SemanticChanges)
	}
	if obs.SemanticChanges[0].Cause != observability.BreakCauseHostEdit {
		t.Fatalf("expected host_edit cause, got %+v", obs.SemanticChanges[0])
	}
}
