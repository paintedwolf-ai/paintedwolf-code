package anthropic

import (
	"strings"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providerwire"
	"github.com/lycaon/lycaon/pkg/api"
)

// attachWireProvenance records how req.Messages and req.Tools project onto
// Anthropic's system blocks and coalesced role-alternating message content
// blocks (including 1:N splits, N:1 merges, and provider-inserted blocks).
func attachWireProvenance(req *modelcall.CompletionRequest) {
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

	preambleEnd := providerwire.SystemPreambleEnd(req.Messages)
	sysBlockIdx := 0
	msgIdx := -1
	blockIdx := 0
	lastRole := ""

	addMsgBlock := func(role string, origIdx int, partIdx, partCount int) {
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
				blocks = append(blocks, modelcall.WireBlockProvenance{
					Section:      modelcall.ModelInputSystem,
					MessageIndex: -1,
					BlockIndex:   sysBlockIdx,
					Sources:      prov.SpansForMessageIndices(i),
				})
				sysBlockIdx++
			} else {
				addMsgBlock("user", i, 0, 1)
			}
		case api.MessageRoleAssistant:
			parts := 0
			if m.Content != "" {
				parts++
			}
			parts += len(m.ToolCalls)
			if parts == 0 {
				continue
			}
			p := 0
			if m.Content != "" {
				addMsgBlock("assistant", i, p, parts)
				p++
			}
			for range m.ToolCalls {
				addMsgBlock("assistant", i, p, parts)
				p++
			}
		case api.MessageRoleTool:
			addMsgBlock("user", i, 0, 1)
		default:
			parts := 0
			if m.Content != "" {
				parts++
			}
			parts += len(m.ArtifactIDs)
			if parts == 0 {
				continue
			}
			p := 0
			if m.Content != "" {
				addMsgBlock("user", i, p, parts)
				p++
			}
			for range m.ArtifactIDs {
				addMsgBlock("user", i, p, parts)
				p++
			}
		}
	}

	prov.WireBlocks = blocks
	req.Provenance = prov
}
