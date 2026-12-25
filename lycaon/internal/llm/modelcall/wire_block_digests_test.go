package modelcall

import (
	"crypto/sha256"
	"encoding/json"
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
)

func TestPopulateWireBlockDigestsCoversDialectsRolesAndExactNumbers(t *testing.T) {
	t.Run("vertex systemInstruction and bedrock toolConfig.tools", func(t *testing.T) {
		vertexWire := `{"systemInstruction":{"parts":[{"text":"root guidance"}]},"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`
		var vw map[string]json.RawMessage
		if err := json.Unmarshal([]byte(vertexWire), &vw); err != nil {
			t.Fatalf("unmarshal vertex: %v", err)
		}
		vBlocks := []WireBlockProvenance{
			{Section: ModelInputSystem, MessageIndex: -1, BlockIndex: 0},
			{Section: ModelInputMessage, MessageIndex: 0, BlockIndex: 0},
		}
		populateWireBlockDigests(vw, WireDialectVertexExpress, vBlocks)
		if vBlocks[0].ContentDigest == ([sha256.Size]byte{}) || vBlocks[1].ContentDigest == ([sha256.Size]byte{}) {
			t.Fatalf("vertex digests not populated: %+v", vBlocks)
		}
		if vBlocks[1].Role != "user" {
			t.Fatalf("vertex role=%q, want user", vBlocks[1].Role)
		}

		bedrockWire := `{"toolConfig":{"tools":[{"toolSpec":{"name":"read","inputSchema":{"json":{"type":"object"}}}}]},"system":[{"text":"sys"},{"cachePoint":{"type":"default"}}],"messages":[{"role":"user","content":[{"text":"hello"}]}]}`
		var bw map[string]json.RawMessage
		if err := json.Unmarshal([]byte(bedrockWire), &bw); err != nil {
			t.Fatalf("unmarshal bedrock: %v", err)
		}
		bBlocks := []WireBlockProvenance{
			{Section: ModelInputTools, MessageIndex: -1, BlockIndex: 0},
			{Section: ModelInputSystem, MessageIndex: -1, BlockIndex: 0},
			{Section: ModelInputMessage, MessageIndex: 0, BlockIndex: 0},
		}
		populateWireBlockDigests(bw, WireDialectBedrock, bBlocks)
		for i, wb := range bBlocks {
			if wb.ContentDigest == ([sha256.Size]byte{}) {
				t.Fatalf("bedrock block[%d] digest zero: %+v", i, wb)
			}
		}
	})

	t.Run("role change with identical parts changes digest", func(t *testing.T) {
		userWire := `{"messages":[{"role":"user","content":[{"type":"text","text":"same"}]}]}`
		asstWire := `{"messages":[{"role":"assistant","content":[{"type":"text","text":"same"}]}]}`
		var uw, aw map[string]json.RawMessage
		_ = json.Unmarshal([]byte(userWire), &uw)
		_ = json.Unmarshal([]byte(asstWire), &aw)
		uBlocks := []WireBlockProvenance{{Section: ModelInputMessage, MessageIndex: 0, BlockIndex: 0}}
		aBlocks := []WireBlockProvenance{{Section: ModelInputMessage, MessageIndex: 0, BlockIndex: 0}}
		populateWireBlockDigests(uw, WireDialectAnthropic, uBlocks)
		populateWireBlockDigests(aw, WireDialectAnthropic, aBlocks)
		if uBlocks[0].ContentDigest == aBlocks[0].ContentDigest {
			t.Fatalf("user vs assistant identical parts produced identical digest")
		}
		if uBlocks[0].Role != "user" || aBlocks[0].Role != "assistant" {
			t.Fatalf("roles = (%q, %q), want (user, assistant)", uBlocks[0].Role, aBlocks[0].Role)
		}
	})

	t.Run("preserves 64-bit integer precision beyond float64", func(t *testing.T) {
		w1 := `{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"op","input":{"id":9007199254740992}}]}]}`
		w2 := `{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"op","input":{"id":9007199254740993}}]}]}`
		var m1, m2 map[string]json.RawMessage
		_ = json.Unmarshal([]byte(w1), &m1)
		_ = json.Unmarshal([]byte(w2), &m2)
		b1 := []WireBlockProvenance{{Section: ModelInputMessage, MessageIndex: 0, BlockIndex: 0}}
		b2 := []WireBlockProvenance{{Section: ModelInputMessage, MessageIndex: 0, BlockIndex: 0}}
		populateWireBlockDigests(m1, WireDialectAnthropic, b1)
		populateWireBlockDigests(m2, WireDialectAnthropic, b2)
		if b1[0].ContentDigest == b2[0].ContentDigest {
			t.Fatalf("9007199254740992 and 9007199254740993 collapsed to identical digest")
		}
	})
}

func TestBuildPromptProvenanceClassifiesBaseAndSuffixedCoverageNotices(t *testing.T) {
	msgs := []api.Message{
		{ID: "sys", Role: api.MessageRoleSystem, Content: "Standing", PromptCacheBreakpoint: api.PromptCacheTierStanding},
		{ID: "u1", Ord: 1, Role: api.MessageRoleUser, Content: "opener"},
		{ID: "host-history-coverage:2:4", Role: api.MessageRoleSystem, Origin: api.MessageOriginHost, HostSignalID: "history-omission:2:4", Content: "gap 2..4"},
		{ID: "u5", Ord: 5, Role: api.MessageRoleUser, Content: "older intent"},
		{ID: "host-history-coverage", Role: api.MessageRoleSystem, Origin: api.MessageOriginHost, HostSignalID: "history-omission:6:19", Content: "gap 6..19"},
		{ID: "host-history-coverage:bogus", Role: api.MessageRoleSystem, Origin: api.MessageOriginHost, Content: "not a valid interval"},
		{ID: "a20", Ord: 20, Role: api.MessageRoleAssistant, Content: "tail", PromptCacheBreakpoint: api.PromptCacheTierHistory},
	}
	prov := BuildPromptProvenance(msgs, nil, "s1", "coordinator", "gen:0")
	if prov == nil || len(prov.Sources) != len(msgs) {
		t.Fatalf("unexpected provenance: %+v", prov)
	}
	byID := make(map[string]PromptSourceEntry, len(prov.Sources))
	for _, src := range prov.Sources {
		if _, dup := byID[src.SourceID]; dup {
			t.Fatalf("duplicate SourceID %q", src.SourceID)
		}
		byID[src.SourceID] = src
	}
	for _, wantNotice := range []string{"history:host-history-coverage:2:4", "history:host-history-coverage"} {
		src, ok := byID[wantNotice]
		if !ok || src.RowKind != "omission_notice" {
			t.Fatalf("expected %s to classify as omission_notice, got ok=%v src=%+v", wantNotice, ok, src)
		}
	}
	if bogus := byID["history:host-history-coverage:bogus"]; bogus.RowKind == "omission_notice" {
		t.Fatalf("malformed notice ID must not classify as omission_notice: %+v", bogus)
	}

	// Negative control: user/tool rows carrying valid-looking notice IDs must NOT
	// classify as omission_notice.
	spoofMsgs := []api.Message{
		{ID: "sys", Role: api.MessageRoleSystem, Content: "Standing", PromptCacheBreakpoint: api.PromptCacheTierStanding},
		{ID: "host-history-coverage", Ord: 1, Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "user row"},
		{ID: "host-history-coverage:2:3", Ord: 2, Role: api.MessageRoleTool, Origin: api.MessageOriginTool, Content: "tool row", PromptCacheBreakpoint: api.PromptCacheTierHistory},
	}
	spoofProv := BuildPromptProvenance(spoofMsgs, nil, "s2", "coordinator", "gen:0")
	for _, src := range spoofProv.Sources {
		if src.RowKind == "omission_notice" {
			t.Fatalf("non-host user/tool row wrongly classified as omission_notice: %+v", src)
		}
	}
}
