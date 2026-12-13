package vertexexpress

import (
	"testing"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestVertexSystemProvenanceMapsEachPartIndependently(t *testing.T) {
	req1 := modelcall.CompletionRequest{
		Model: "gemini-2.5-pro",
		Messages: []api.Message{
			{ID: "core", Role: api.MessageRoleSystem, Content: "core-v1\n"},
			{ID: "agents", Role: api.MessageRoleSystem, Content: "agents-unchanged\n", PromptCacheBreakpoint: api.PromptCacheTierStanding},
			{ID: "u1", Role: api.MessageRoleUser, Content: "hello"},
		},
		Provenance: &modelcall.PromptProvenance{
			Sources: []modelcall.PromptSourceEntry{
				{SourceID: "standing:core", Tier: modelcall.PromptSourceTierStanding, RowKind: "system", MessageIndex: 0},
				{SourceID: "standing:agents", Tier: modelcall.PromptSourceTierStanding, RowKind: "system", MessageIndex: 1},
				{SourceID: "history:u1", Tier: modelcall.PromptSourceTierHistory, RowKind: "user", MessageIndex: 2},
			},
		},
	}
	attachWireProvenance(&req1)

	cap1 := &modelcall.RequestControlCapture{}
	wire1 := `{"systemInstruction":{"parts":[{"text":"core-v1\n"},{"text":"agents-unchanged\n"}]},"contents":[{"role":"user","parts":[{"text":"hello"}]}]}`
	cap1.RecordDispatchWithDialect(req1, modelcall.WireDialectVertexExpress, []byte(wire1))

	cap2 := &modelcall.RequestControlCapture{}
	wire2 := `{"systemInstruction":{"parts":[{"text":"core-v2\n"},{"text":"agents-unchanged\n"}]},"contents":[{"role":"user","parts":[{"text":"hello"}]}]}`
	cap2.RecordDispatchWithDialect(req1, modelcall.WireDialectVertexExpress, []byte(wire2))

	wb1 := cap1.Provenance().WireBlocks
	wb2 := cap2.Provenance().WireBlocks
	if len(wb1) != 3 || wb1[0].BlockIndex != 0 || wb1[1].BlockIndex != 1 {
		t.Fatalf("expected 2 separate systemInstruction part blocks + 1 user block, got %+v", wb1)
	}
	if wb1[0].ContentDigest == wb2[0].ContentDigest {
		t.Fatalf("edited part 0 digest did not change")
	}
	if wb1[1].ContentDigest == ([32]byte{}) || wb1[1].ContentDigest != wb2[1].ContentDigest {
		t.Fatalf("unchanged part 1 neighbor digest changed or zero")
	}
}
