package anthropic

import (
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

func msgEmittedOnWire(sourceIdx int, msgOrigins []anthropicBlockOrigin) bool {
	for _, o := range msgOrigins {
		if o.SourceIndex == sourceIdx {
			return true
		}
	}
	return false
}
