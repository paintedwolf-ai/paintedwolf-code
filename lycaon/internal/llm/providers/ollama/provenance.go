package ollama

import (
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providerwire"
	"github.com/lycaon/lycaon/pkg/api"
)

// attachWireProvenance maps req.Messages through SystemPreambleWithProvenance
// (preserving N:1 merges and tool-system folds) and records any synthetic
// tool-image user messages as ProviderInserted.
func attachWireProvenance(req *modelcall.CompletionRequest) {
	if req == nil || req.Provenance == nil {
		return
	}
	prov := req.Provenance.Clone()
	merged, origins := providerwire.SystemPreambleWithProvenance(req.Messages)
	var finalOrigins [][]int
	inserted := make(map[int]bool)
	hasToolImages := false
	flushImages := func() {
		if hasToolImages {
			inserted[len(finalOrigins)] = true
			finalOrigins = append(finalOrigins, nil)
			hasToolImages = false
		}
	}
	for i, m := range merged {
		if api.IsAgentNoteMessage(m) {
			continue
		}
		if m.Role != api.MessageRoleTool {
			flushImages()
		}
		finalOrigins = append(finalOrigins, origins[i])
		if m.Role == api.MessageRoleTool && m.ToolResult != nil && m.ToolResult.Visual != nil && m.ToolResult.Visual.Perceive {
			hasToolImages = true
		}
	}
	flushImages()
	prov.WireBlocks = providerwire.BuildSequentialWireBlocks(prov, len(req.Tools), finalOrigins, inserted)
	req.Provenance = prov
}
