package anthropic

import (
	"crypto/sha256"
	"encoding/hex"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
)

// attachWireProvenanceFromOrigins records WireBlocks directly from the exact
// system[] and messages[].content[] blocks emitted by projectMessagesWithOrigins.
func attachWireProvenanceFromOrigins(req *modelcall.CompletionRequest, sysOrigins []int, msgOrigins []anthropicBlockOrigin) {
	if req == nil || req.Provenance == nil {
		return
	}
	prov := req.Provenance.Clone()
	var blocks []modelcall.WireBlockProvenance

	toolIdx := 0
	for _, src := range prov.Sources {
		if src.Tier == modelcall.PromptSourceTierTools {
			blocks = append(blocks, modelcall.WireBlockProvenance{
				Section:      modelcall.ModelInputTools,
				MessageIndex: -1,
				BlockIndex:   toolIdx,
				Sources:      []modelcall.PromptSourceSpan{{SourceID: src.SourceID, Tier: src.Tier, MessageIndex: -1}},
			})
			toolIdx++
		}
	}

	for sysIdx, srcIdx := range sysOrigins {
		blocks = append(blocks, modelcall.WireBlockProvenance{
			Section:      modelcall.ModelInputSystem,
			MessageIndex: -1,
			BlockIndex:   sysIdx,
			Sources:      prov.SpansForMessageIndices(srcIdx),
		})
	}

	partCounts := make(map[int]int, len(msgOrigins))
	for _, o := range msgOrigins {
		partCounts[o.SourceIndex]++
	}
	partSeen := make(map[int]int, len(msgOrigins))
	for _, o := range msgOrigins {
		spans := prov.SpansForMessageIndices(o.SourceIndex)
		partIdx := partSeen[o.SourceIndex]
		partSeen[o.SourceIndex]++
		partCount := partCounts[o.SourceIndex]
		for i := range spans {
			spans[i].PartIndex = partIdx
			spans[i].PartCount = partCount
		}
		blocks = append(blocks, modelcall.WireBlockProvenance{
			Section:      modelcall.ModelInputMessage,
			Role:         o.Role,
			MessageIndex: o.MsgIndex,
			BlockIndex:   o.BlockIndex,
			Sources:      spans,
		})
	}

	prov.WireBlocks = blocks
	req.Provenance = prov
}

func nonsecretCredentialDigest(apiKey string) string {
	sum := sha256.Sum256([]byte(apiKey))
	return hex.EncodeToString(sum[:8])
}

// lastMarkedMessageSourceIndex inspects the serialized message content blocks
// against msgOrigins and returns the source index whose wire block actually
// carries a non-nil CacheControl marker (handling thinking-only fallback and
// omitted markers accurately).
func lastMarkedMessageSourceIndex(messages []anthropicMessage, msgOrigins []anthropicBlockOrigin) (int, bool) {
	for i := len(msgOrigins) - 1; i >= 0; i-- {
		o := msgOrigins[i]
		if o.MsgIndex < 0 || o.MsgIndex >= len(messages) {
			continue
		}
		blocks := messages[o.MsgIndex].Content
		if o.BlockIndex < 0 || o.BlockIndex >= len(blocks) {
			continue
		}
		if blocks[o.BlockIndex].CacheControl != nil {
			return o.SourceIndex, true
		}
	}
	return -1, false
}
