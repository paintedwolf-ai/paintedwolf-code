package assembly

import (
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// BuildPromptProvenance builds the transient source-identity side-table for an
// assembled completion request.
func BuildPromptProvenance(
	messages []api.Message,
	toolMetas []tools.ToolMeta,
	sessionID, agentID, revision string,
) *modelcall.PromptProvenance {
	return modelcall.BuildPromptProvenance(messages, toolMetas, sessionID, agentID, revision)
}
