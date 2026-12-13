package openaicompat

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/llm/providerwire"
	"github.com/lycaon/lycaon/pkg/api"
)

func testOpenAIPNG(t *testing.T, r uint8) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 1, 1))
	img.Set(0, 0, color.RGBA{R: r, G: 50, B: 150, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return buf.Bytes()
}

func TestOpenAICompatMergedPreambleAndToolFoldIsolatedEditsAndWireDrift(t *testing.T) {
	prof := providerprofile.OpenAI()
	prof.SystemPreambleOnly = true
	prof.PromptCache = providerprofile.PromptCachePolicy{
		Mode:   providerprofile.PromptCacheExplicitBreakpoints,
		Marker: providerprofile.PromptCacheMarkerCacheControl,
	}
	p := New("openai-merge", "http://127.0.0.1:1", "k", []modelinfo.Entry{
		{ID: "gpt-5.4"},
	}).WithProfile(prof)

	buildReq := func(sysA, sysB, toolOut, foldedSys string, receipts []modelcall.PromptChangeReceipt, tamperWire func([]byte) []byte) modelcall.CompletionRequest {
		msgs := []api.Message{
			{Role: api.MessageRoleSystem, Content: sysA},
			{Role: api.MessageRoleSystem, Content: sysB, PromptCacheBreakpoint: api.PromptCacheTierStanding},
			{Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{{ID: "c1", Name: "read"}}},
			{Role: api.MessageRoleTool, Content: toolOut, ToolResult: &api.ToolResult{ToolCallID: "c1", Tool: "read", Content: toolOut}},
			{Role: api.MessageRoleSystem, Content: foldedSys},
			{Role: api.MessageRoleUser, Content: "go"},
		}
		req := modelcall.CompletionRequest{
			Model:    "gpt-5.4",
			Messages: msgs,
			Provenance: &modelcall.PromptProvenance{
				Sources: []modelcall.PromptSourceEntry{
					{SourceID: "standing:a", Tier: modelcall.PromptSourceTierStanding, MessageIndex: 0},
					{SourceID: "standing:b", Tier: modelcall.PromptSourceTierStanding, MessageIndex: 1},
					{SourceID: "hist:asst", Tier: modelcall.PromptSourceTierHistory, MessageIndex: 2},
					{SourceID: "hist:tool", Tier: modelcall.PromptSourceTierHistory, MessageIndex: 3},
					{SourceID: "hist:folded-sys", Tier: modelcall.PromptSourceTierHistory, MessageIndex: 4},
					{SourceID: "hist:user", Tier: modelcall.PromptSourceTierHistory, MessageIndex: 5},
				},
				Receipts: receipts,
			},
			ControlCapture: &modelcall.RequestControlCapture{},
		}
		body, err := encodeChatCompletionRequestWithProvenance(&req, p, false, controlOpts{})
		if err != nil {
			t.Fatalf("encode: %v", err)
		}
		if tamperWire != nil {
			body = tamperWire(body)
		}
		req.ControlCapture.RecordDispatchWithDialect(req, modelcall.WireDialectOpenAICompat, body)
		return req
	}

	ledger := providerwire.NewPromptCacheLedger()
	scope := providerwire.PromptCacheScope("openai-merge", "gpt-5.4", modelcall.RequestDebug{SessionID: "s1", AgentType: "a1", Purpose: "turn"})
	t0 := time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)
	req1 := buildReq("alpha", "beta", "tool-v1", "note-v1", nil, nil)
	ledger.Observe(scope, req1, p.Profile().PromptCache, modelcall.TokenUsage{Present: true, PromptTokens: 200}, t0, t0.Add(time.Second), false)

	// 1. Isolated edit of standing:b (inside breakpoint-marked []ContentPart merged system)
	// must NOT implicate standing:a.
	req2 := buildReq("alpha", "beta-v2", "tool-v1", "note-v1", nil, nil)
	obs2 := ledger.Observe(scope, req2, p.Profile().PromptCache, modelcall.TokenUsage{Present: true, PromptTokens: 200}, t0.Add(2*time.Second), t0.Add(3*time.Second), false)
	if len(obs2.SemanticChanges) != 1 || obs2.SemanticChanges[0].SourceID != "standing:b" {
		t.Fatalf("isolated preamble edit must only implicate standing:b, got %+v", obs2.SemanticChanges)
	}

	// 2. Isolated edit of folded system row inside tool+system fold must NOT implicate hist:tool.
	req3 := buildReq("alpha", "beta-v2", "tool-v1", "note-v2", nil, nil)
	obs3 := ledger.Observe(scope, req3, p.Profile().PromptCache, modelcall.TokenUsage{Present: true, PromptTokens: 200}, t0.Add(4*time.Second), t0.Add(5*time.Second), false)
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
	req4 := buildReq("alpha-v2", "beta-v2", "tool-v1", "note-v2", authReceipt, func(body []byte) []byte {
		return []byte(strings.Replace(string(body), "beta-v2", "beta-drifted", 1))
	})
	obs4 := ledger.Observe(scope, req4, p.Profile().PromptCache, modelcall.TokenUsage{Present: true, PromptTokens: 200}, t0.Add(6*time.Second), t0.Add(7*time.Second), false)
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
		t.Fatalf("expected adapter_merged_block_drift, got %+v", obs4.SemanticChanges)
	}
}

func TestOpenAICompatMultiPartMessageTracksLaterBlockIndices(t *testing.T) {
	prof := providerprofile.OpenAI()
	prof.ToolResultImages = providerprofile.ToolResultImagesInline
	p := New("openai-multipart", "http://127.0.0.1:1", "k", []modelinfo.Entry{
		{ID: "gpt-5.4", Capabilities: modelinfo.ModelCapabilities{Vision: modelinfo.Evidence(modelinfo.CapabilitySupported, "test")}},
	}).WithProfile(prof)

	img1 := testOpenAIPNG(t, 10)
	img2 := testOpenAIPNG(t, 200)
	providerwire.SetVisualBytesResolver(func(sessionID, artifactID string) ([]byte, string, bool) {
		switch artifactID {
		case "art-v1":
			return img1, "image/png", true
		case "art-v2":
			return img2, "image/png", true
		default:
			return nil, "", false
		}
	})
	t.Cleanup(func() { providerwire.SetVisualBytesResolver(nil) })

	buildReq := func(artID string) modelcall.CompletionRequest {
		msgs := []api.Message{
			{Role: api.MessageRoleSystem, Content: "sys"},
			{Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{{ID: "c1", Name: "snap"}}},
			{Role: api.MessageRoleTool, Content: "same text part 0", ToolResult: &api.ToolResult{
				ToolCallID: "c1",
				Tool:       "snap",
				Content:    "same text part 0",
				Visual:     &api.VisualArtifact{ID: artID, Mime: "image/png", StoreRef: true, Perceive: true, Width: 1, Height: 1},
			}},
		}
		req := modelcall.CompletionRequest{
			Model:    "gpt-5.4",
			Messages: msgs,
			Debug:    modelcall.RequestDebug{SessionID: "s1"},
			Provenance: &modelcall.PromptProvenance{
				Sources: []modelcall.PromptSourceEntry{
					{SourceID: "standing:sys", Tier: modelcall.PromptSourceTierStanding, MessageIndex: 0},
					{SourceID: "hist:asst", Tier: modelcall.PromptSourceTierHistory, MessageIndex: 1},
					{SourceID: "hist:tool-img", Tier: modelcall.PromptSourceTierHistory, MessageIndex: 2},
				},
			},
			ControlCapture: &modelcall.RequestControlCapture{},
		}
		body, err := encodeChatCompletionRequestWithProvenance(&req, p, false, controlOpts{})
		if err != nil {
			t.Fatalf("encode: %v", err)
		}
		req.ControlCapture.RecordDispatchWithDialect(req, modelcall.WireDialectOpenAICompat, body)
		return req
	}

	req1 := buildReq("art-v1")
	var toolPartBlocks []modelcall.WireBlockProvenance
	for _, wb := range req1.ControlCapture.Provenance().WireBlocks {
		if wb.Section == modelcall.ModelInputMessage && wb.MessageIndex == 2 {
			toolPartBlocks = append(toolPartBlocks, wb)
		}
	}
	if len(toolPartBlocks) != 2 || toolPartBlocks[0].BlockIndex != 0 || toolPartBlocks[1].BlockIndex != 1 {
		t.Fatalf("expected 2 content-part blocks (BlockIndex 0 and 1) for inline image tool result, got %+v", toolPartBlocks)
	}

	// Change ONLY part 1 (the image payload) while keeping part 0 text identical.
	ledger := providerwire.NewPromptCacheLedger()
	scope := providerwire.PromptCacheScope("openai-multipart", "gpt-5.4", modelcall.RequestDebug{SessionID: "s1", AgentType: "a1", Purpose: "turn"})
	t0 := time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)
	ledger.Observe(scope, req1, p.Profile().PromptCache, modelcall.TokenUsage{Present: true, PromptTokens: 200}, t0, t0.Add(time.Second), false)

	req2 := buildReq("art-v2")
	obs := ledger.Observe(scope, req2, p.Profile().PromptCache, modelcall.TokenUsage{Present: true, PromptTokens: 200}, t0.Add(2*time.Second), t0.Add(3*time.Second), false)
	if len(obs.SemanticChanges) != 1 || obs.SemanticChanges[0].SourceID != "hist:tool-img" {
		t.Fatalf("mutating BlockIndex 1 must be detected on hist:tool-img, got %+v", obs.SemanticChanges)
	}
}
