package openaicompat

import (
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providerwire"
)

// attachWireProvenance projects req.Messages through SystemPreambleWithProvenance
// (preserving N:1 preamble merges and tool-system folds) onto WireBlocks.
func attachWireProvenance(req *modelcall.CompletionRequest) {
	if req == nil || req.Provenance == nil {
		return
	}
	prov := req.Provenance.Clone()
	_, origins := providerwire.SystemPreambleWithProvenance(req.Messages)
	prov.WireBlocks = providerwire.BuildSequentialWireBlocks(prov, len(req.Tools), origins, nil)
	req.Provenance = prov
}
