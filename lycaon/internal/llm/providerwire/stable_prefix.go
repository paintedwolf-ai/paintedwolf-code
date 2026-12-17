package providerwire

import (
	"slices"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/pkg/api"
)

// StablePrefixPlan spends the explicit-breakpoint slots a request leaves after
// its standing, history and bridge checkpoints on earlier history heads, so a
// summary, compaction checkpoint or opening request keeps its cached prefix
// while the window advances. Adapters measure the heads on their own wire.
type StablePrefixPlan struct {
	// Heads are the candidate rows, most durable first.
	Heads  []int
	free   int
	bridge providerprofile.PromptCacheBridge
}

// PlanStablePrefix plans for a request whose wire already carries occupied
// checkpoints, the last of them on history row end.
func PlanStablePrefix(req modelcall.CompletionRequest, policy providerprofile.PromptCachePolicy, proj PromptCacheProjection, occupied, end int) StablePrefixPlan {
	bridge := policy.Bridge
	if policy.Mode != providerprofile.PromptCacheExplicitBreakpoints || !bridge.Declared() || len(proj.Breakpoints) == 0 || occupied == 0 || occupied >= bridge.MaxSlots {
		return StablePrefixPlan{}
	}
	plan := StablePrefixPlan{free: bridge.MaxSlots - occupied, bridge: bridge}
	if end <= 0 || end >= len(req.Messages) {
		return plan
	}
	for _, head := range historyHeads(req.Messages[:end+1]) {
		// The confirmed boundary is already found through the bridge lookback.
		if head < 0 || slices.Contains(plan.Heads, head) || proj.CoveredBoundaryID != "" && req.Messages[head].ID == proj.CoveredBoundaryID {
			continue
		}
		plan.Heads = append(plan.Heads, head)
	}
	return plan
}

// Choose returns the heads to mark, given the prefix tokens through each
// head that can take a new checkpoint, and whether a slot remains for a
// checkpoint over toolTokens of tool definitions.
func (p StablePrefixPlan) Choose(tokens map[int]int, toolTokens int) (marks []int, markTools bool) {
	free := p.free
	for _, head := range p.Heads {
		if free == 0 {
			break
		}
		if n, ok := tokens[head]; ok && p.bridge.Fits(n) {
			marks = append(marks, head)
			free--
		}
	}
	return marks, free > 0 && p.bridge.Fits(toolTokens)
}

// Active reports whether the request has a slot to spend.
func (p StablePrefixPlan) Active() bool { return p.free > 0 }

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
