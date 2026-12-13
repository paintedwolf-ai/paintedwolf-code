package ollama

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerwire"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

func testPNGBytes(t *testing.T, r uint8) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 1, 1))
	img.Set(0, 0, color.RGBA{R: r, G: 100, B: 200, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return buf.Bytes()
}

func TestOllamaPreparedToolImageEmissionAndFollowingRowMapping(t *testing.T) {
	ctx := context.Background()
	pngData := testPNGBytes(t, 42)
	providerwire.SetVisualBytesResolver(func(sessionID, artifactID string) ([]byte, string, bool) {
		if sessionID == "s1" && artifactID == "art-1" {
			return pngData, "image/png", true
		}
		return nil, "", false
	})
	t.Cleanup(func() { providerwire.SetVisualBytesResolver(nil) })

	t.Run("dropped image on non-vision model emits no synthetic turn", func(t *testing.T) {
		p := New("ollama-novision", "http://127.0.0.1:1", "", []modelinfo.Entry{
			{ID: "qwen3:8b", ContextLength: 32768, Capabilities: modelinfo.ModelCapabilities{Vision: modelinfo.Evidence(modelinfo.CapabilityUnsupported, "test")}},
		})
		msgs := []api.Message{
			{Role: api.MessageRoleSystem, Content: "sys"},
			{Role: api.MessageRoleTool, Content: "tool out", ToolResult: &api.ToolResult{
				ToolCallID: "c1",
				Tool:       "inspect",
				Content:    "tool out",
				Visual:     &api.VisualArtifact{ID: "art-1", Mime: "image/png", StoreRef: true, Perceive: true, Width: 1, Height: 1},
			}},
			{Role: api.MessageRoleUser, Content: "following user"},
		}
		req := modelcall.CompletionRequest{
			Model:    "qwen3:8b",
			Messages: msgs,
			Debug:    modelcall.RequestDebug{SessionID: "s1"},
			Provenance: &modelcall.PromptProvenance{
				Sources: []modelcall.PromptSourceEntry{
					{SourceID: "standing:sys", Tier: modelcall.PromptSourceTierStanding, MessageIndex: 0},
					{SourceID: "hist:tool", Tier: modelcall.PromptSourceTierHistory, MessageIndex: 1},
					{SourceID: "hist:user", Tier: modelcall.PromptSourceTierHistory, MessageIndex: 2},
				},
			},
			ControlCapture: &modelcall.RequestControlCapture{},
		}
		payload, _, err := p.prepareWithProvenance(ctx, &req, false)
		if err != nil {
			t.Fatalf("prepare: %v", err)
		}
		body, _ := literaljson.Marshal(payload)
		req.ControlCapture.RecordDispatchWithDialect(req, modelcall.WireDialectOllama, body)

		if len(payload.Messages) != 3 {
			t.Fatalf("expected 3 wire messages (no synthetic image turn), got %d", len(payload.Messages))
		}
		wb := req.ControlCapture.Provenance().WireBlocks
		if len(wb) != 3 {
			t.Fatalf("expected 3 wire blocks, got %d: %+v", len(wb), wb)
		}
		if wb[2].ProviderInserted || wb[2].MessageIndex != 2 || wb[2].Sources[0].SourceID != "hist:user" {
			t.Fatalf("expected following row at index 2 mapped to hist:user, got %+v", wb[2])
		}
	})

	t.Run("attached prepared image emits ProviderInserted turn before following row", func(t *testing.T) {
		p := New("ollama-vision", "http://127.0.0.1:1", "", []modelinfo.Entry{
			{ID: "qwen3-vl:8b", ContextLength: 32768, Capabilities: modelinfo.ModelCapabilities{Vision: modelinfo.Evidence(modelinfo.CapabilitySupported, "test")}},
		})
		buildReq := func(followUp string) modelcall.CompletionRequest {
			msgs := []api.Message{
				{Role: api.MessageRoleSystem, Content: "sys"},
				{Role: api.MessageRoleTool, Content: "tool out", ToolResult: &api.ToolResult{
					ToolCallID: "c1",
					Tool:       "inspect",
					Content:    "tool out",
					Visual:     &api.VisualArtifact{ID: "art-1", Mime: "image/png", StoreRef: true, Perceive: true, Width: 1, Height: 1},
				}},
				{Role: api.MessageRoleUser, Content: followUp},
			}
			req := modelcall.CompletionRequest{
				Model:    "qwen3-vl:8b",
				Messages: msgs,
				Debug:    modelcall.RequestDebug{SessionID: "s1"},
				Provenance: &modelcall.PromptProvenance{
					Sources: []modelcall.PromptSourceEntry{
						{SourceID: "standing:sys", Tier: modelcall.PromptSourceTierStanding, MessageIndex: 0},
						{SourceID: "hist:tool", Tier: modelcall.PromptSourceTierHistory, MessageIndex: 1},
						{SourceID: "hist:user", Tier: modelcall.PromptSourceTierHistory, MessageIndex: 2},
					},
				},
				ControlCapture: &modelcall.RequestControlCapture{},
			}
			payload, _, err := p.prepareWithProvenance(ctx, &req, false)
			if err != nil {
				t.Fatalf("prepare: %v", err)
			}
			body, _ := literaljson.Marshal(payload)
			req.ControlCapture.RecordDispatchWithDialect(req, modelcall.WireDialectOllama, body)
			return req
		}

		req1 := buildReq("follow-up v1")
		wb := req1.ControlCapture.Provenance().WireBlocks
		if len(wb) != 4 {
			t.Fatalf("expected 4 wire blocks (sys, tool, inserted-image, user), got %d: %+v", len(wb), wb)
		}
		if !wb[2].ProviderInserted || wb[2].MessageIndex != 2 {
			t.Fatalf("expected wire index 2 to be ProviderInserted, got %+v", wb[2])
		}
		if wb[3].ProviderInserted || wb[3].MessageIndex != 3 || wb[3].Sources[0].SourceID != "hist:user" {
			t.Fatalf("expected following row at wire index 3 mapped to hist:user, got %+v", wb[3])
		}

		ledger := providerwire.NewPromptCacheLedger()
		scope := providerwire.PromptCacheScope("ollama-vision", "qwen3-vl:8b", modelcall.RequestDebug{SessionID: "s1", AgentType: "a1", Purpose: "turn"})
		t0 := time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)
		ledger.Observe(scope, req1, p.Profile().PromptCache, modelcall.TokenUsage{Present: true, PromptTokens: 100}, t0, t0.Add(time.Second), false)

		req2 := buildReq("follow-up v2")
		obs := ledger.Observe(scope, req2, p.Profile().PromptCache, modelcall.TokenUsage{Present: true, PromptTokens: 100}, t0.Add(2*time.Second), t0.Add(3*time.Second), false)
		if len(obs.SemanticChanges) != 1 || obs.SemanticChanges[0].SourceID != "hist:user" {
			t.Fatalf("expected only hist:user to change, got %+v", obs.SemanticChanges)
		}
	})
}

func TestOllamaMergedPreambleAndToolFoldIsolatedEditsAndWireDrift(t *testing.T) {
	ctx := context.Background()
	p := New("ollama-merge", "http://127.0.0.1:1", "", []modelinfo.Entry{
		{ID: "qwen3:8b", ContextLength: 32768},
	})

	buildReq := func(sysA, sysB, toolOut, foldedSys string, receipts []modelcall.PromptChangeReceipt, tamperWire func([]byte) []byte) modelcall.CompletionRequest {
		msgs := []api.Message{
			{Role: api.MessageRoleSystem, Content: sysA},
			{Role: api.MessageRoleSystem, Content: sysB},
			{Role: api.MessageRoleTool, Content: toolOut, ToolResult: &api.ToolResult{ToolCallID: "c1", Tool: "read", Content: toolOut}},
			{Role: api.MessageRoleSystem, Content: foldedSys},
			{Role: api.MessageRoleUser, Content: "go"},
		}
		req := modelcall.CompletionRequest{
			Model:    "qwen3:8b",
			Messages: msgs,
			Provenance: &modelcall.PromptProvenance{
				Sources: []modelcall.PromptSourceEntry{
					{SourceID: "standing:a", Tier: modelcall.PromptSourceTierStanding, MessageIndex: 0},
					{SourceID: "standing:b", Tier: modelcall.PromptSourceTierStanding, MessageIndex: 1},
					{SourceID: "hist:tool", Tier: modelcall.PromptSourceTierHistory, MessageIndex: 2},
					{SourceID: "hist:folded-sys", Tier: modelcall.PromptSourceTierHistory, MessageIndex: 3},
					{SourceID: "hist:user", Tier: modelcall.PromptSourceTierHistory, MessageIndex: 4},
				},
				Receipts: receipts,
			},
			ControlCapture: &modelcall.RequestControlCapture{},
		}
		payload, _, err := p.prepareWithProvenance(ctx, &req, false)
		if err != nil {
			t.Fatalf("prepare: %v", err)
		}
		body, _ := literaljson.Marshal(payload)
		if tamperWire != nil {
			body = tamperWire(body)
		}
		req.ControlCapture.RecordDispatchWithDialect(req, modelcall.WireDialectOllama, body)
		return req
	}

	ledger := providerwire.NewPromptCacheLedger()
	scope := providerwire.PromptCacheScope("ollama-merge", "qwen3:8b", modelcall.RequestDebug{SessionID: "s1", AgentType: "a1", Purpose: "turn"})
	t0 := time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)
	req1 := buildReq("alpha", "beta", "tool-v1", "note-v1", nil, nil)
	ledger.Observe(scope, req1, p.Profile().PromptCache, modelcall.TokenUsage{Present: true, PromptTokens: 100}, t0, t0.Add(time.Second), false)

	// 1. Isolated edit of standing:a must NOT implicate standing:b.
	req2 := buildReq("alpha-v2", "beta", "tool-v1", "note-v1", nil, nil)
	obs2 := ledger.Observe(scope, req2, p.Profile().PromptCache, modelcall.TokenUsage{Present: true, PromptTokens: 100}, t0.Add(2*time.Second), t0.Add(3*time.Second), false)
	if len(obs2.SemanticChanges) != 1 || obs2.SemanticChanges[0].SourceID != "standing:a" {
		t.Fatalf("isolated preamble edit must only implicate standing:a, got %+v", obs2.SemanticChanges)
	}

	// 2. Isolated edit of folded system row must NOT implicate hist:tool.
	req3 := buildReq("alpha-v2", "beta", "tool-v1", "note-v2", nil, nil)
	obs3 := ledger.Observe(scope, req3, p.Profile().PromptCache, modelcall.TokenUsage{Present: true, PromptTokens: 100}, t0.Add(4*time.Second), t0.Add(5*time.Second), false)
	if len(obs3.SemanticChanges) != 1 || obs3.SemanticChanges[0].SourceID != "hist:folded-sys" {
		t.Fatalf("isolated folded-sys edit must only implicate hist:folded-sys, got %+v", obs3.SemanticChanges)
	}

	// 3. Simultaneous authorized edit of standing:a + unexplained wire drift on standing:b.
	authReceipt := []modelcall.PromptChangeReceipt{{
		Kind:     modelcall.ReceiptStandingDecision,
		Tier:     modelcall.PromptSourceTierStanding,
		SourceID: "standing:a",
		Reason:   "authorized_a",
	}}
	req4 := buildReq("alpha-v3", "beta", "tool-v1", "note-v2", authReceipt, func(body []byte) []byte {
		return []byte(strings.Replace(string(body), "beta", "beta-drifted", 1))
	})
	obs4 := ledger.Observe(scope, req4, p.Profile().PromptCache, modelcall.TokenUsage{Present: true, PromptTokens: 100}, t0.Add(6*time.Second), t0.Add(7*time.Second), false)
	if obs4.UnattributedEdits == 0 {
		t.Fatalf("expected unexplained wire drift to be caught, got %+v", obs4.SemanticChanges)
	}
	foundDrift := false
	for _, ch := range obs4.SemanticChanges {
		if ch.ReceiptReason == "adapter_merged_block_drift" && ch.Unattributed {
			foundDrift = true
		}
	}
	if !foundDrift {
		t.Fatalf("expected adapter_merged_block_drift in changes, got %+v", obs4.SemanticChanges)
	}
}
