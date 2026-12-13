package vertexexpress

import (
	"crypto/sha256"
	"encoding/json"
	"strings"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providerwire"
	"github.com/lycaon/lycaon/pkg/api"
)

// attachWireProvenance maps req.Messages and req.Tools onto Vertex Express
// systemInstruction and contents parts.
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
	var sysIndices []int
	msgIdx := -1
	for i, m := range req.Messages {
		if m.Role == api.MessageRoleSystem && i < preambleEnd {
			if strings.TrimSpace(m.Content) != "" {
				sysIndices = append(sysIndices, i)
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

	if len(sysIndices) > 0 {
		spans := prov.SpansForMessageIndices(sysIndices...)
		parts := make([]string, 0, len(spans))
		for i := range spans {
			if idx := spans[i].MessageIndex; idx >= 0 && idx < len(req.Messages) {
				trimmed := strings.TrimSpace(req.Messages[idx].Content)
				spans[i].FragmentDigest = sha256.Sum256([]byte(trimmed))
				parts = append(parts, trimmed)
			}
		}
		var expectedMerged [sha256.Size]byte
		if len(spans) > 1 {
			if raw, err := json.Marshal(struct {
				Text string `json:"text"`
			}{Text: strings.Join(parts, "\n\n")}); err == nil {
				expectedMerged = sha256.Sum256(raw)
			}
		}
		sysBlock := modelcall.WireBlockProvenance{
			Section:              modelcall.ModelInputSystem,
			MessageIndex:         -1,
			BlockIndex:           0,
			Sources:              spans,
			ExpectedMergedDigest: expectedMerged,
		}
		blocks = append([]modelcall.WireBlockProvenance{sysBlock}, blocks...)
	}

	prov.WireBlocks = blocks
	req.Provenance = prov
}
