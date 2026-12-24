package ollama

import (
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providerwire"
	"github.com/lycaon/lycaon/pkg/api"
)

// attachWireProvenanceFromOrigins builds WireBlocks directly from the exact
// messages emitted by projectMessagesWithOrigins (including prepared tool-result
// image turns, N:1 preamble merges, and tool-system folds with fragment digests).
func attachWireProvenanceFromOrigins(req *modelcall.CompletionRequest, preparedMsgs []api.Message, entries []providerwire.SequentialWireMessage) {
	if req == nil || req.Provenance == nil {
		return
	}
	prov := req.Provenance.Clone()
	prov.WireBlocks = providerwire.BuildSequentialWireBlocks(prov, preparedMsgs, len(req.Tools), entries)
	req.Provenance = prov
}
