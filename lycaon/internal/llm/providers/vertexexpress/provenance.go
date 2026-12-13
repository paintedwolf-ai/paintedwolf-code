package vertexexpress

import (
	"strings"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providerwire"
	"github.com/lycaon/lycaon/pkg/api"
)

// attachWireProvenance maps req.Messages and req.Tools onto Vertex Express
// systemInstruction.parts (one part per nonblank leading system message),
// tools[0].functionDeclarations (one per tool), and coalesced role-alternating
// contents[].parts[] (matching vertex_express_wire.go ProjectMessages).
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
	blockIdx := 0
	lastRole := ""

	addPart := func(role string, origIdx, partIdx, partCount int) {
		if msgIdx < 0 || lastRole != role {
			msgIdx++
			blockIdx = 0
			lastRole = role
		}
		spans := prov.SpansForMessageIndices(origIdx)
		for i := range spans {
			spans[i].PartIndex = partIdx
			spans[i].PartCount = partCount
		}
		blocks = append(blocks, modelcall.WireBlockProvenance{
			Section:      modelcall.ModelInputMessage,
			Role:         role,
			MessageIndex: msgIdx,
			BlockIndex:   blockIdx,
			Sources:      spans,
		})
		blockIdx++
	}

	for i, m := range req.Messages {
		switch m.Role {
		case api.MessageRoleSystem:
			if strings.TrimSpace(m.Content) == "" {
				continue
			}
			if i < preambleEnd {
				sysBlocks = append(sysBlocks, modelcall.WireBlockProvenance{
					Section:      modelcall.ModelInputSystem,
					MessageIndex: -1,
					BlockIndex:   sysBlockIdx,
					Sources:      prov.SpansForMessageIndices(i),
				})
				sysBlockIdx++
			} else {
				addPart("user", i, 0, 1)
			}
		case api.MessageRoleAssistant:
			parts := 0
			if strings.TrimSpace(m.Content) != "" {
				parts++
			}
			parts += len(m.ToolCalls)
			if parts == 0 {
				continue
			}
			p := 0
			if strings.TrimSpace(m.Content) != "" {
				addPart("model", i, p, parts)
				p++
			}
			for range m.ToolCalls {
				addPart("model", i, p, parts)
				p++
			}
		case api.MessageRoleTool:
			parts := 1 + len(m.ArtifactIDs)
			addPart("user", i, 0, parts)
			for p := 1; p < parts; p++ {
				addPart("user", i, p, parts)
			}
		default:
			parts := 0
			if strings.TrimSpace(m.Content) != "" {
				parts++
			}
			parts += len(m.ArtifactIDs)
			if parts == 0 {
				continue
			}
			p := 0
			if strings.TrimSpace(m.Content) != "" {
				addPart("user", i, p, parts)
				p++
			}
			for range m.ArtifactIDs {
				addPart("user", i, p, parts)
				p++
			}
		}
	}

	if len(sysBlocks) > 0 {
		blocks = append(sysBlocks, blocks...)
	}

	prov.WireBlocks = blocks
	req.Provenance = prov
}
