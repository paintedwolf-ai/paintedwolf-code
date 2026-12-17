package anthropic

import (
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/llm/providerwire"
	"github.com/lycaon/lycaon/internal/tokenest"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

// markStablePrefixes places the stable-prefix plan's checkpoints on the
// Messages wire: history heads first, then the tool definitions.
func markStablePrefixes(req modelcall.CompletionRequest, policy providerprofile.PromptCachePolicy, proj providerwire.PromptCacheProjection, tools []anthropicTool, system []ContentBlock, messages []anthropicMessage, origins []anthropicBlockOrigin) {
	end, occupied, _ := lastMarkedMessageSourceIndex(messages, origins)
	for _, block := range system {
		if block.CacheControl != nil {
			occupied++
		}
	}
	plan := providerwire.PlanStablePrefix(req, policy, proj, occupied, end)
	if !plan.Active() {
		return
	}
	counter, err := tokenest.NewCounter(modelinfo.DefaultModelContextWindows().TextEncoding(req.Model))
	if err != nil {
		return
	}
	toolTokens := 0
	for _, tool := range tools {
		wire, err := literaljson.Marshal(tool)
		if err != nil {
			return
		}
		n, err := counter.Count(string(wire))
		if err != nil {
			return
		}
		toolTokens += n
	}
	tokens, targets := headBlocks(counter, toolTokens, system, messages, origins, plan.Heads)
	marks, markTools := plan.Choose(tokens, toolTokens)
	for _, index := range marks {
		targets[index].CacheControl = &anthropicCacheControl{Type: "ephemeral", TTL: providerwire.LifetimeToken(policy.Lifetime.History.Duration())}
	}
	if markTools && len(tools) > 0 {
		tools[len(tools)-1].CacheControl = &anthropicCacheControl{Type: "ephemeral", TTL: providerwire.LifetimeToken(policy.Lifetime.Standing.Duration())}
	}
}

// headBlocks measures the prefix through each head whose final block is an
// unmarked text block. Provider usage alone confirms a write.
func headBlocks(counter tokenest.Counter, tokens int, system []ContentBlock, messages []anthropicMessage, origins []anthropicBlockOrigin, heads []int) (map[int]int, map[int]*ContentBlock) {
	last := -1
	wanted := make(map[int]bool)
	for _, head := range heads {
		last = max(last, head)
		wanted[head] = true
	}
	if last < 0 {
		return nil, nil
	}
	for _, block := range system {
		n, err := counter.Count(block.Text)
		if err != nil {
			return nil, nil
		}
		tokens += n
	}
	prefix := make(map[int]int)
	targets := make(map[int]*ContentBlock)
	for _, o := range origins {
		if o.SourceIndex > last {
			break
		}
		block := &messages[o.MsgIndex].Content[o.BlockIndex]
		// A partial source cannot establish a checkpoint.
		delete(prefix, o.SourceIndex)
		delete(targets, o.SourceIndex)
		if block.Type != "text" {
			break
		}
		n, err := counter.Count(block.Text)
		if err != nil {
			break
		}
		tokens += n
		if wanted[o.SourceIndex] && block.CacheControl == nil {
			prefix[o.SourceIndex] = tokens
			targets[o.SourceIndex] = block
		}
	}
	return prefix, targets
}
