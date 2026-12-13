package vertexexpress

import (
	"github.com/lycaon/lycaon/internal/llm/modelcall"
)

// attachWireProvenanceFromOrigins builds WireBlocks directly from the exact
// systemInstruction.parts and contents[].parts[] emitted by
// projectMessagesWithOrigins—never from a second approximate projection.
func attachWireProvenanceFromOrigins(req *modelcall.CompletionRequest, sysOrigins []int, msgOrigins []vertexPartOrigin) {
	if req == nil || req.Provenance == nil {
		return
	}
	prov := req.Provenance.Clone()
	var blocks []modelcall.WireBlockProvenance

	for sysIdx, srcIdx := range sysOrigins {
		blocks = append(blocks, modelcall.WireBlockProvenance{
			Section:      modelcall.ModelInputSystem,
			MessageIndex: -1,
			BlockIndex:   sysIdx,
			Sources:      prov.SpansForMessageIndices(srcIdx),
		})
	}

	toolIdx := 0
	for _, src := range prov.Sources {
		if src.Tier == modelcall.PromptSourceTierTools {
			blocks = append(blocks, modelcall.WireBlockProvenance{
				Section:      modelcall.ModelInputTools,
				MessageIndex: -1,
				BlockIndex:   toolIdx,
				Sources:      []modelcall.PromptSourceSpan{{SourceID: src.SourceID, Tier: src.Tier, MessageIndex: -1, OrdFrom: src.OrdFrom, OrdThrough: src.OrdThrough}},
			})
			toolIdx++
		}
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
