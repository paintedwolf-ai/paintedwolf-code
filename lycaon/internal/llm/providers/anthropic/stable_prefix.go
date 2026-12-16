package anthropic

import (
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/llm/providerwire"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/tokenest"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

// A new summary preserves the checkpoint. Advancing a window can preserve both.
func historyHeads(rows []api.Message) []int {
	summary, checkpoint, opening := -1, -1, -1
	for i, row := range rows {
		switch {
		case messageview.IsCompactionSummary(row.ContentParts):
			summary = i
		case row.CompactionCheckpoint:
			checkpoint = i
		case messageview.IsHistoryCoverageNotice(row):
			return []int{i - 1, summary, checkpoint, opening}
		case opening < 0 && api.IsUserIntentMessage(row):
			opening = i
		}
	}
	return []int{summary, checkpoint, opening}
}

// Only spare slots are available after the standing, history and bridge placements.
func markStablePrefixes(req modelcall.CompletionRequest, policy providerprofile.PromptCachePolicy, proj providerwire.PromptCacheProjection, tools []anthropicTool, system []ContentBlock, messages []anthropicMessage, origins []anthropicBlockOrigin) {
	bridge := policy.Bridge
	if policy.Mode != providerprofile.PromptCacheExplicitBreakpoints || !bridge.Declared() || len(proj.Breakpoints) == 0 {
		return
	}
	end, occupied, _ := lastMarkedMessageSourceIndex(messages, origins)
	for _, block := range system {
		if block.CacheControl != nil {
			occupied++
		}
	}
	free := min(bridge.MaxSlots, providerwire.AnthropicExplicitBreakpointLimit) - occupied
	if free <= 0 || occupied == 0 {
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
	fits := func(n int) bool {
		return n >= bridge.MinPrefixTokens.Tokens && (bridge.MaxPrefixTokens == 0 || n <= bridge.MaxPrefixTokens)
	}
	if end > 0 {
		heads := historyHeads(req.Messages[:end+1])
		targets := eligibleHeadBlocks(counter, toolTokens, system, messages, origins, heads, fits)
		for _, index := range heads {
			block := targets[index]
			if block == nil || block.CacheControl != nil || proj.CoveredBoundaryID != "" && req.Messages[index].ID == proj.CoveredBoundaryID {
				continue
			}
			block.CacheControl = &anthropicCacheControl{Type: "ephemeral", TTL: providerwire.LifetimeToken(policy.Lifetime.History.Duration())}
			free--
			if free == 0 {
				return
			}
		}
	}
	if len(tools) > 0 && fits(toolTokens) {
		tools[len(tools)-1].CacheControl = &anthropicCacheControl{Type: "ephemeral", TTL: providerwire.LifetimeToken(policy.Lifetime.Standing.Duration())}
	}
}

// Provider usage alone confirms a write.
func eligibleHeadBlocks(counter tokenest.Counter, tokens int, system []ContentBlock, messages []anthropicMessage, origins []anthropicBlockOrigin, heads []int, fits func(int) bool) map[int]*ContentBlock {
	last := -1
	wanted := make(map[int]bool)
	for _, head := range heads {
		last = max(last, head)
		wanted[head] = true
	}
	if last < 0 {
		return nil
	}
	for _, block := range system {
		n, err := counter.Count(block.Text)
		if err != nil {
			return nil
		}
		tokens += n
	}
	targets := make(map[int]*ContentBlock)
	for _, o := range origins {
		if o.SourceIndex > last {
			break
		}
		block := &messages[o.MsgIndex].Content[o.BlockIndex]
		if block.Type != "text" {
			// A partial source is not a checkpoint.
			delete(targets, o.SourceIndex)
			break
		}
		n, err := counter.Count(block.Text)
		if err != nil {
			break
		}
		tokens += n
		if wanted[o.SourceIndex] {
			delete(targets, o.SourceIndex)
			if fits(tokens) {
				targets[o.SourceIndex] = block
			}
		}
	}
	return targets
}
