package anthropic

import (
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/pkg/api"
)

// CheckRefreshEligibility validates whether req can be refreshed on this
// direct Claude Messages provider via a non-streaming max_tokens=0 call
// without downgrading any request controls.
func (p *Provider) CheckRefreshEligibility(req modelcall.CompletionRequest) (bool, string) {
	if p == nil {
		return false, "provider_nil"
	}
	model := p.ResolveModel(req)
	policy := p.profile.PromptCache.ForModel(model)
	if policy.Mode != providerprofile.PromptCacheExplicitBreakpoints {
		return false, "prompt_cache_mode_ineligible"
	}
	if req.ResponseFormat != nil {
		return false, "structured_output_incompatible"
	}
	if len(req.Tools) > 0 && !req.ToolsCallable() {
		return false, "tool_choice_incompatible"
	}
	// Resolve controls identically to the foreground request; never downgrade
	// enabled thinking to obtain refresh eligibility.
	controls := p.resolveRequestControls(req, model)
	if controls.Thinking != nil && controls.Thinking.Type == "enabled" {
		return false, "enabled_thinking_incompatible_with_zero_max_tokens"
	}
	hasHistoryCheckpoint := false
	for _, m := range req.Messages {
		if m.PromptCacheBreakpoint == api.PromptCacheTierHistory {
			hasHistoryCheckpoint = true
			break
		}
	}
	if !hasHistoryCheckpoint {
		return false, "missing_history_checkpoint"
	}
	wire := p.Prepare(req, false)
	if len(wire.Messages) == 0 {
		return false, "empty_wire_messages"
	}
	return true, ""
}
