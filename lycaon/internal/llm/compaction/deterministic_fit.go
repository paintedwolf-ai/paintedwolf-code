package compaction

import (
	"context"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/requestframe"
)

// fitDropBlockMessages groups front drops to stabilize the retained prefix.
const fitDropBlockMessages = 32

// contextTrimNoticeID identifies the transient host trim notice.
const contextTrimNoticeID = "host-context-trim-notice"

// DeterministicFitWithReserve also aims to leave reserve tokens free after a
// required drop, so the cut it chooses can hold across later appends.
func DeterministicFitWithReserve(ctx context.Context, cfg CompactionConfig, messages []ContextMessage, maxTokens, reserve int) []ContextMessage {
	// Repeated fitting retains one notice even when a later pass fits.
	trimmed := hasContextTrimNotice(messages)
	messages = withoutContextTrimNotice(messages)
	head, body := splitCompactionCheckpointHead(messages)
	noticeCost := 0
	if trimmed {
		noticeCost = EstimateMessagesTokens([]ContextMessage{contextTrimNotice(ctx)})
	}
	if maxTokens <= 0 || len(messages) == 0 || EstimateMessagesTokens(messages)+noticeCost <= maxTokens {
		return assembleFit(ctx, head, body, trimmed)
	}

	// Over budget here, so a notice is certain; reserve its cost before sizing.
	budget := maxTokens - EstimateMessagesTokens(head) - EstimateMessagesTokens([]ContextMessage{contextTrimNotice(ctx)})
	reserveBudget := budget
	if reserve > 0 {
		reserveBudget = max(1, budget-reserve)
	}
	defaultFloor := len(body) - recentCompactionStart(body, max(1, cfg.KeepRecentMessages))
	recent := recentCompactionCount(cfg, body, reserveBudget)
	keepFloor := len(body) - recentCompactionStart(body, recent)
	kickBoundary := liveHostKickBoundary(body)
	drop := fitFrontDropCount(body, keepFloor, defaultFloor, budget, reserve, kickBoundary)
	drop = completeFitStart(body, drop)

	pinned := retainedDroppedRows(body, drop, kickBoundary)
	kept := alignCompactionTail(body[drop:])
	return assembleFit(ctx, head, joinRows(pinned, kept), trimmed || drop > 0)
}

func retainedDroppedRows(body []ContextMessage, drop, kickBoundary int) []ContextMessage {
	var out []ContextMessage
	for i := 0; i < drop && i < len(body); i++ {
		if isRetainedOutsideTail(body[i], i, kickBoundary) {
			out = append(out, body[i])
		}
	}
	return out
}

// joinRows concatenates into fresh backing without changing the source slices.
func joinRows(pinned, kept []ContextMessage) []ContextMessage {
	out := make([]ContextMessage, 0, len(pinned)+len(kept))
	out = append(out, pinned...)
	return append(out, kept...)
}

// assembleFit places the trim notice after checkpoints and leading pinned rows.
func assembleFit(ctx context.Context, head, body []ContextMessage, trimmed bool) []ContextMessage {
	out := make([]ContextMessage, 0, len(head)+len(body)+1)
	out = append(out, head...)
	if !trimmed {
		return append(out, body...)
	}
	lead := 0
	for lead < len(body) && body[lead].ContextPinned {
		lead++
	}
	out = append(out, body[:lead]...)
	out = append(out, contextTrimNotice(ctx))
	return append(out, body[lead:]...)
}

// splitCompactionCheckpointHead retains the checkpoint and its summary together,
// with any pinned rows placed before them, such as an opener preceding intra-turn coverage.
func splitCompactionCheckpointHead(messages []ContextMessage) (head, body []ContextMessage) {
	for i := range messages {
		if messages[i].CompactionCheckpoint {
			if i+1 < len(messages) && messages[i+1].Role == string(api.MessageRoleAssistant) {
				return append([]ContextMessage(nil), messages[:i+2]...), messages[i+2:]
			}
			return nil, messages
		}
		if !messages[i].ContextPinned {
			break
		}
	}
	return nil, messages
}

// completeFitStart advances past results whose call the cut would strand,
// including parallel results interleaved with host rows and draft-recovery pairs.
func completeFitStart(body []ContextMessage, drop int) int {
	start := drop
	for {
		priorDrafts := make(map[string]bool)
		priorTargets := make(map[string]bool)
		for i := 0; i < start && i < len(body); i++ {
			if body[i].Role == string(api.MessageRoleAssistant) && body[i].ID != "" {
				priorDrafts[body[i].ID] = true
			}
			if body[i].DraftRecoveryTarget != "" {
				priorTargets[body[i].DraftRecoveryTarget] = true
			}
		}
		calls := make(map[string]bool)
		orphan := -1
		for i := start; i < len(body); i++ {
			for _, call := range body[i].ToolCalls {
				calls[call.ID] = true
			}
			if body[i].Role == string(api.MessageRoleTool) && body[i].ToolCallID != "" && !calls[body[i].ToolCallID] {
				orphan = i
			}
			if body[i].Role == string(api.MessageRoleAssistant) && body[i].ID != "" && priorTargets[body[i].ID] {
				orphan = i
			}
			if body[i].DraftRecoveryTarget != "" && priorDrafts[body[i].DraftRecoveryTarget] {
				orphan = i
			}
		}
		if orphan < 0 {
			return start
		}
		if orphan+1 >= len(body) {
			return drop
		}
		start = orphan + 1
	}
}

// fitAnchorDrop places a required drop on the stable ordinal grid: the nearest
// anchor to its reserve target that still moves past the minimum. Rows without
// ordinals round by position.
func fitAnchorDrop(body []ContextMessage, minimum, target int) int {
	if target >= len(body) || body[target].Ord <= 0 {
		return (target + fitDropBlockMessages - 1) / fitDropBlockMessages * fitDropBlockMessages
	}
	anchor := (body[target].Ord + fitDropBlockMessages/2) / fitDropBlockMessages * fitDropBlockMessages
	for {
		at := len(body)
		for i := range body {
			if body[i].Ord >= anchor && body[i].Ord > 0 {
				at = i
				break
			}
		}
		if at > minimum || at == len(body) {
			return at
		}
		anchor += fitDropBlockMessages
	}
}

// fitFrontDropCount rounds drops to block boundaries within the retention limit.
// Retained rows (pinned or undecided live host kicks) remain in the budget on both sides of the cut.
func fitFrontDropCount(body []ContextMessage, keepFloor, defaultFloor, budget, reserve, kickBoundary int) int {
	if len(body) <= keepFloor {
		return 0
	}
	// remaining[i] is the cost of body[i:]; pinnedPrefix[i] the retained rows in
	// body[:i], which survive either way.
	remaining := make([]int, len(body)+1)
	pinnedPrefix := make([]int, len(body)+1)
	for i := len(body) - 1; i >= 0; i-- {
		remaining[i] = remaining[i+1] + EstimateMessagesTokens(body[i:i+1])
	}
	for i := range body {
		pinnedPrefix[i+1] = pinnedPrefix[i]
		if isRetainedOutsideTail(body[i], i, kickBoundary) {
			pinnedPrefix[i+1] += EstimateMessagesTokens(body[i : i+1])
		}
	}
	maxDrop := len(body) - keepFloor
	blockCap := min(maxDrop, max(0, len(body)-defaultFloor))
	intentIdx := latestUserIntentIndex(body)
	for drop := 0; drop < maxDrop; drop++ {
		if pinnedPrefix[drop]+remaining[drop] > budget {
			continue
		}
		if drop == 0 {
			return 0
		}
		target := drop
		if reserve > 0 {
			targetCap := maxDrop
			if intentIdx >= 0 && drop <= intentIdx {
				targetCap = min(targetCap, intentIdx)
			}
			for target < targetCap && pinnedPrefix[target]+remaining[target] > budget-reserve {
				target++
			}
		}
		if target >= blockCap {
			return target
		}
		// Stay on the grid, but never past the recent window floor or into the
		// active turn when shedding earlier turns satisfies the budget.
		if intentIdx >= 0 && drop <= intentIdx {
			blocked := min(intentIdx, fitAnchorDrop(body, drop, min(target, intentIdx)))
			if reserve > 0 && blocked < target {
				return target
			}
			return min(blockCap, max(drop, blocked))
		}
		blocked := fitAnchorDrop(body, drop, target)
		if reserve > 0 && blocked < target {
			return target
		}
		if blocked > blockCap {
			return blockCap
		}
		return blocked
	}
	return maxDrop
}

func latestUserIntentIndex(body []ContextMessage) int {
	for i := len(body) - 1; i >= 0; i-- {
		if body[i].Role == string(api.MessageRoleUser) && body[i].Origin == api.MessageOriginUser && body[i].Visibility != api.MessageVisibilityInternal {
			return i
		}
	}
	return -1
}

// contextTrimNotice omits counts because later fitting passes may remove more rows.
func contextTrimNotice(ctx context.Context) ContextMessage {
	return ContextMessage{
		ID: contextTrimNoticeID,
		ContextMessageProvenance: ContextMessageProvenance{
			RequestAssembly: requestframe.State{Role: requestframe.ContextTrim},
			Origin:          api.MessageOriginHost,
			Authority:       api.ContentAuthoritySystem,
			TrustTier:       api.ContentTrustTierTrusted,
		},
		Role:          string(api.MessageRoleSystem),
		Content:       guidance.ContextTrimNotice(ctx),
		ContextPinned: true,
	}
}

// hasContextTrimNotice reports whether an earlier pass already stated the cut.
func hasContextTrimNotice(messages []ContextMessage) bool {
	for i := range messages {
		if messages[i].RequestAssembly.Role == requestframe.ContextTrim {
			return true
		}
	}
	return false
}

// withoutContextTrimNotice removes the transient notice before reassembly.
func withoutContextTrimNotice(messages []ContextMessage) []ContextMessage {
	kept := messages[:0:0]
	for i := range messages {
		if messages[i].RequestAssembly.Role == requestframe.ContextTrim {
			continue
		}
		kept = append(kept, messages[i])
	}
	return kept
}
