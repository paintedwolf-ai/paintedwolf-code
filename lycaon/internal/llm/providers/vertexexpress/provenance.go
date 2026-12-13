package vertexexpress

import (
	"strings"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providerwire"
	"github.com/lycaon/lycaon/pkg/api"
)

// attachWireProvenance maps req.Messages and req.Tools onto Vertex Express
// systemInstruction.parts (one part per nonblank leading system message, per
// vertex_express_wire.go) and contents parts.
func attachWireProvenance(req *modelcall.CompletionRequest) {
	if req == nil || req.Provenance == nil {
		return
	}
	prov := req.Provenance.Clone()
	var sysBlocks []modelcall.WireBlockProvenance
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

	preambleEnd := providerwire.SystemPreambleEnd(req.Messages)
	sysBlockIdx := 0
	msgIdx := -1
	for i, m := range req.Messages {
		if m.Role == api.MessageRoleSystem && i < preambleEnd {
			if strings.TrimSpace(m.Content) != "" {
				sysBlocks = append(sysBlocks, modelcall.WireBlockProvenance{
					Section:      modelcall.ModelInputSystem,
					MessageIndex: -1,
					BlockIndex:   sysBlockIdx,
					Sources:      prov.SpansForMessageIndices(i),
				})
				sysBlockIdx++
			}
			continue
		}
		msgIdx++
		blocks = append(blocks, modelcall.WireBlockProvenance{
			Section:      modelcall.ModelInputMessage,
			MessageIndex: msgIdx,
			BlockIndex:   0,
			Sources:      prov.SpansForMessageIndices(i),
		})
	}

	if len(sysBlocks) > 0 {
		blocks = append(sysBlocks, blocks...)
	}

	prov.WireBlocks = blocks
	req.Provenance = prov
}
