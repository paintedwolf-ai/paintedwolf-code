package bedrock

import (
	"slices"

	brtypes "github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/llm/providerwire"
	"github.com/lycaon/lycaon/internal/tokenest"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

// withStablePrefixCheckpoints adds the stable-prefix plan's history heads to
// the projected checkpoints, in message order. Checkpoints are resolved on
// the unmarked Converse projection, before any cachePoint block is inserted.
func withStablePrefixCheckpoints(req modelcall.CompletionRequest, policy providerprofile.PromptCachePolicy, proj providerwire.PromptCacheProjection, system []brtypes.SystemContentBlock, messages []brtypes.Message, sysOrigins []int, msgOrigins []bedrockBlockOrigin) []providerwire.PromptCacheBreakpoint {
	checkpoints := proj.Breakpoints
	afterBlock, systemCheckpoint := resolveBedrockCheckpoints(len(system) > 0, sysOrigins, msgOrigins, checkpoints)
	occupied, end := len(afterBlock), -1
	if systemCheckpoint != nil {
		occupied++
	}
	for _, o := range msgOrigins {
		if _, marked := afterBlock[bedrockBlockKey{msgIdx: o.MsgIndex, blockIdx: o.BlockIndex}]; marked {
			end = o.SourceIndex
		}
	}
	plan := providerwire.PlanStablePrefix(req, policy, proj, occupied, end)
	if !plan.Active() || len(plan.Heads) == 0 {
		return checkpoints
	}
	counter, err := tokenest.NewCounter(modelinfo.DefaultModelContextWindows().TextEncoding(req.Model))
	if err != nil {
		return checkpoints
	}
	toolTokens, ok := bedrockToolTokens(counter, req.Tools)
	if !ok {
		return checkpoints
	}
	marks, _ := plan.Choose(bedrockHeadTokens(counter, toolTokens, system, messages, msgOrigins, plan.Heads, afterBlock), toolTokens)
	if len(marks) == 0 {
		return checkpoints
	}
	out := slices.Clone(checkpoints)
	for _, head := range marks {
		out = append(out, providerwire.PromptCacheBreakpoint{Index: head, Tier: api.PromptCacheTierHistory, Lifetime: policy.Lifetime.History.Duration()})
	}
	slices.SortStableFunc(out, func(a, b providerwire.PromptCacheBreakpoint) int { return a.Index - b.Index })
	return out
}

func bedrockToolTokens(counter tokenest.Counter, metas []tools.ToolMeta) (int, bool) {
	total := 0
	for _, t := range metas {
		wire, err := literaljson.Marshal(struct {
			Name        string `json:"name"`
			Description string `json:"description"`
			InputSchema any    `json:"inputSchema"`
		}{t.Name, t.Description, t.ArgsSchema})
		if err != nil {
			return 0, false
		}
		n, err := counter.Count(string(wire))
		if err != nil {
			return 0, false
		}
		total += n
	}
	return total, true
}

// bedrockHeadTokens measures the prefix through each head whose final block
// is a text block that no checkpoint follows yet.
func bedrockHeadTokens(counter tokenest.Counter, tokens int, system []brtypes.SystemContentBlock, messages []brtypes.Message, origins []bedrockBlockOrigin, heads []int, afterBlock map[bedrockBlockKey]providerwire.PromptCacheBreakpoint) map[int]int {
	last := -1
	wanted := make(map[int]bool)
	for _, head := range heads {
		last = max(last, head)
		wanted[head] = true
	}
	for _, block := range system {
		text, ok := block.(*brtypes.SystemContentBlockMemberText)
		if !ok {
			continue
		}
		n, err := counter.Count(text.Value)
		if err != nil {
			return nil
		}
		tokens += n
	}
	prefix := make(map[int]int)
	for _, o := range origins {
		if o.SourceIndex > last {
			break
		}
		// A partial source cannot establish a checkpoint.
		delete(prefix, o.SourceIndex)
		text, ok := messages[o.MsgIndex].Content[o.BlockIndex].(*brtypes.ContentBlockMemberText)
		if !ok {
			break
		}
		n, err := counter.Count(text.Value)
		if err != nil {
			break
		}
		tokens += n
		if _, marked := afterBlock[bedrockBlockKey{msgIdx: o.MsgIndex, blockIdx: o.BlockIndex}]; wanted[o.SourceIndex] && !marked {
			prefix[o.SourceIndex] = tokens
		}
	}
	return prefix
}
