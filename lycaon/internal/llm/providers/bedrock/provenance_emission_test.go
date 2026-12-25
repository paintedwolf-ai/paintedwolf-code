package bedrock

import (
	"encoding/json"
	"testing"
	"time"

	brtypes "github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerwire"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestBedrockEmissionCoupledProvenanceHandlesNonVisionUnpairedToolsAndCachePoints(t *testing.T) {
	p := New("bedrock-test", "us-east-1", "", []modelinfo.Entry{
		{ID: "anthropic.claude-sonnet-4-6-v1:0", Capabilities: modelinfo.ModelCapabilities{Vision: modelinfo.Evidence(modelinfo.CapabilityUnsupported, "test")}},
	})

	buildReq := func(followUp string) (modelcall.CompletionRequest, []byte) {
		msgs := []api.Message{
			{Role: api.MessageRoleSystem, Content: "standing A"},
			{Role: api.MessageRoleSystem, Content: "standing B"},
			{Role: api.MessageRoleUser, Content: "user 1", ArtifactIDs: []string{"missing-art"}, PromptCacheBreakpoint: api.PromptCacheTierHistory},
			{Role: api.MessageRoleTool, Content: "unpaired tool", ToolResult: &api.ToolResult{ToolCallID: "no-match", Content: "unpaired tool"}},
			{Role: api.MessageRoleUser, Content: followUp},
		}
		prov := &modelcall.PromptProvenance{
			Sources: []modelcall.PromptSourceEntry{
				{SourceID: "standing:a", Tier: modelcall.PromptSourceTierStanding, MessageIndex: 0},
				{SourceID: "standing:b", Tier: modelcall.PromptSourceTierStanding, MessageIndex: 1},
				{SourceID: "hist:user-1", Tier: modelcall.PromptSourceTierHistory, MessageIndex: 2},
				{SourceID: "hist:unpaired", Tier: modelcall.PromptSourceTierHistory, MessageIndex: 3},
				{SourceID: "hist:user-2", Tier: modelcall.PromptSourceTierHistory, MessageIndex: 4},
			},
		}
		req := modelcall.CompletionRequest{
			Model:          "anthropic.claude-sonnet-4-6-v1:0",
			Messages:       msgs,
			Provenance:     prov,
			ControlCapture: &modelcall.RequestControlCapture{},
		}
		input := p.buildConverseInputWithProvenance(&req, req.Model)

		var sysWire []map[string]any
		for _, sb := range input.System {
			switch v := sb.(type) {
			case *brtypes.SystemContentBlockMemberText:
				sysWire = append(sysWire, map[string]any{"text": v.Value})
			case *brtypes.SystemContentBlockMemberCachePoint:
				sysWire = append(sysWire, map[string]any{"cachePoint": map[string]any{"type": string(v.Value.Type)}})
			}
		}
		var msgsWire []map[string]any
		for _, m := range input.Messages {
			var blocks []map[string]any
			for _, cb := range m.Content {
				switch v := cb.(type) {
				case *brtypes.ContentBlockMemberText:
					blocks = append(blocks, map[string]any{"text": v.Value})
				case *brtypes.ContentBlockMemberCachePoint:
					blocks = append(blocks, map[string]any{"cachePoint": map[string]any{"type": string(v.Value.Type)}})
				}
			}
			msgsWire = append(msgsWire, map[string]any{"role": string(m.Role), "content": blocks})
		}
		body, err := json.Marshal(map[string]any{"system": sysWire, "messages": msgsWire})
		if err != nil {
			t.Fatalf("marshal wire: %v", err)
		}
		req.ControlCapture.RecordDispatchWithDialect(req, modelcall.WireDialectBedrock, body)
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
	if msgBlocks[0].BlockIndex != 0 || msgBlocks[0].Sources[0].SourceID != "hist:user-1" {
		t.Fatalf("unexpected block 0: %+v", msgBlocks[0])
	}
	if msgBlocks[1].BlockIndex != 1 || msgBlocks[1].Sources[0].SourceID != "hist:user-2" {
		t.Fatalf("unexpected block 1 (must ignore mid-message cachePoint and skipped artifact/tool): %+v", msgBlocks[1])
	}

	ledger := providerwire.NewPromptCacheLedger()
	scope := providerwire.PromptCacheScope("bedrock-test", "anthropic.claude-sonnet-4-6-v1:0", modelcall.RequestDebug{SessionID: "s1", AgentType: "a1", Purpose: "turn"})
	t0 := time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)
	ledger.Observe(scope, req1, p.Profile().PromptCache, modelcall.TokenUsage{Present: true, PromptTokens: 200, CacheCreationInputTokens: 200}, t0, t0.Add(time.Second), false)

	req2, _ := buildReq("follow-up v2")
	obs := ledger.Observe(scope, req2, p.Profile().PromptCache, modelcall.TokenUsage{Present: true, PromptTokens: 200, CacheReadInputTokens: 100, CacheCreationInputTokens: 100}, t0.Add(2*time.Second), t0.Add(3*time.Second), false)
	if len(obs.SemanticChanges) != 1 || obs.SemanticChanges[0].SourceID != "hist:user-2" {
		t.Fatalf("expected only hist:user-2 to change, got %+v", obs.SemanticChanges)
	}
}
