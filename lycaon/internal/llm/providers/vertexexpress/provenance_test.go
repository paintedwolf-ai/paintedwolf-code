package vertexexpress

import (
	"encoding/json"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestVertexSystemToolsAndCoalescedMessagesProvenanceIsolation(t *testing.T) {
	p := New("vertex-test", "https://example.invalid", "k", []modelinfo.Entry{{ID: "gemini-2.5-pro"}})
	defer p.CloseIdleConnections()

	buildReq := func(tool2Desc, user1Text string) (modelcall.CompletionRequest, []byte) {
		req := modelcall.CompletionRequest{
			Model: "gemini-2.5-pro",
			Tools: []tools.ToolMeta{
				{Name: "read", Description: "Read file", ArgsSchema: map[string]any{"type": "object"}},
				{Name: "write", Description: tool2Desc, ArgsSchema: map[string]any{"type": "object"}},
			},
			Messages: []api.Message{
				{ID: "core", Role: api.MessageRoleSystem, Content: "core-v1\n"},
				{ID: "agents", Role: api.MessageRoleSystem, Content: "agents-unchanged\n", PromptCacheBreakpoint: api.PromptCacheTierStanding},
				// User message with an unresolved artifact (no vision/resolver -> emits 1 text part, not 2!).
				{ID: "u1", Role: api.MessageRoleUser, Ord: 1, Content: user1Text, ArtifactIDs: []string{"unresolved-art"}},
				// Unmatched tool response (no pending call -> skipped completely by ProjectMessages!).
				{ID: "orphan-tool", Role: api.MessageRoleTool, Ord: 2, Content: "ignored", ToolResult: &api.ToolResult{Tool: "read", Content: "ignored"}},
				{ID: "u2", Role: api.MessageRoleUser, Ord: 3, Content: "user-neighbor-unchanged"},
				{ID: "m1", Role: api.MessageRoleAssistant, Ord: 4, Content: "model-reply-unchanged"},
			},
			Provenance: &modelcall.PromptProvenance{
				Sources: []modelcall.PromptSourceEntry{
					{SourceID: "tool:read", Tier: modelcall.PromptSourceTierTools, RowKind: "tool", MessageIndex: -1},
					{SourceID: "tool:write", Tier: modelcall.PromptSourceTierTools, RowKind: "tool", MessageIndex: -1},
					{SourceID: "standing:core", Tier: modelcall.PromptSourceTierStanding, RowKind: "system", MessageIndex: 0},
					{SourceID: "standing:agents", Tier: modelcall.PromptSourceTierStanding, RowKind: "system", MessageIndex: 1},
					{SourceID: "history:u1", Tier: modelcall.PromptSourceTierHistory, RowKind: "user", OrdFrom: 1, OrdThrough: 1, MessageIndex: 2},
					{SourceID: "history:orphan-tool", Tier: modelcall.PromptSourceTierHistory, RowKind: "tool", OrdFrom: 2, OrdThrough: 2, MessageIndex: 3},
					{SourceID: "history:u2", Tier: modelcall.PromptSourceTierHistory, RowKind: "user", OrdFrom: 3, OrdThrough: 3, MessageIndex: 4},
					{SourceID: "history:m1", Tier: modelcall.PromptSourceTierHistory, RowKind: "assistant", OrdFrom: 4, OrdThrough: 4, MessageIndex: 5},
				},
			},
		}
		wire := p.prepareWithProvenance(&req)
		body, err := json.Marshal(wire)
		testutil.FailErr(t, "marshal vertex wire", err)
		return req, body
	}

	req1, body1 := buildReq("Write file v1", "user-1-v1")
	req2, body2 := buildReq("Write file v2", "user-1-v2")

	cap1 := &modelcall.RequestControlCapture{}
	cap1.RecordDispatchWithDialect(req1, modelcall.WireDialectVertexExpress, body1)
	cap2 := &modelcall.RequestControlCapture{}
	cap2.RecordDispatchWithDialect(req2, modelcall.WireDialectVertexExpress, body2)

	wb1 := cap1.Provenance().WireBlocks
	wb2 := cap2.Provenance().WireBlocks
	// 2 system parts + 2 tools + 2 coalesced user parts (u1, u2; orphan-tool skipped!) + 1 model part (m1) = 7 blocks.
	if len(wb1) != 7 || len(wb2) != 7 {
		t.Fatalf("expected 7 WireBlocks (skipping unmatched tool & unresolved artifact), got %d and %d", len(wb1), len(wb2))
	}
	byID := func(blocks []modelcall.WireBlockProvenance, id string) modelcall.WireBlockProvenance {
		for _, wb := range blocks {
			for _, sp := range wb.Sources {
				if sp.SourceID == id {
					return wb
				}
			}
		}
		t.Fatalf("missing wire block for %s", id)
		return modelcall.WireBlockProvenance{}
	}

	if byID(wb1, "tool:read").ContentDigest == ([32]byte{}) || byID(wb1, "tool:read").ContentDigest != byID(wb2, "tool:read").ContentDigest {
		t.Fatalf("unchanged tool:read digest changed or zero")
	}
	if byID(wb1, "tool:write").ContentDigest == byID(wb2, "tool:write").ContentDigest {
		t.Fatalf("edited tool:write digest did not change")
	}
	u1b1, u1b2 := byID(wb1, "history:u1"), byID(wb2, "history:u1")
	u2b1, u2b2 := byID(wb1, "history:u2"), byID(wb2, "history:u2")
	m1b1, m1b2 := byID(wb1, "history:m1"), byID(wb2, "history:m1")
	if u1b1.MessageIndex != 0 || u1b1.BlockIndex != 0 || u2b1.MessageIndex != 0 || u2b1.BlockIndex != 1 {
		t.Fatalf("coalesced user positions wrong after skipped tool/artifact: u1=(%d,%d) u2=(%d,%d)", u1b1.MessageIndex, u1b1.BlockIndex, u2b1.MessageIndex, u2b1.BlockIndex)
	}
	if m1b1.MessageIndex != 1 || m1b1.BlockIndex != 0 || m1b1.Role != "model" {
		t.Fatalf("model reply position/role wrong: %+v", m1b1)
	}
	if u1b1.ContentDigest == u1b2.ContentDigest {
		t.Fatalf("edited history:u1 digest did not change")
	}
	if u2b1.ContentDigest == ([32]byte{}) || u2b1.ContentDigest != u2b2.ContentDigest {
		t.Fatalf("unchanged coalesced neighbor history:u2 digest changed or zero")
	}
	if m1b1.ContentDigest == ([32]byte{}) || m1b1.ContentDigest != m1b2.ContentDigest {
		t.Fatalf("unchanged following model history:m1 digest changed or zero")
	}
}
