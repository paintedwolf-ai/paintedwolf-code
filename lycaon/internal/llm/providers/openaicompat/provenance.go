package openaicompat

import (
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providerwire"
	"github.com/lycaon/lycaon/pkg/api"
)

// attachWireProvenanceFromOrigins records WireBlocks directly from the exact
// messages and content parts emitted by projectMessagesWithOrigins (including
// N:1 preamble merges, tool-system folds with fragment digests, multi-part
// content arrays, and provider-inserted tool-image user turns).
func attachWireProvenanceFromOrigins(req *modelcall.CompletionRequest, rawMsgs []api.Message, wireToolCount int, entries []providerwire.SequentialWireMessage) {
	if req == nil || req.Provenance == nil {
		return
	}
	prov := req.Provenance.Clone()
	prov.WireBlocks = providerwire.BuildSequentialWireBlocks(prov, rawMsgs, wireToolCount, entries)
	req.Provenance = prov
}
