package history

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/pkg/api"
)

// trimIncompleteCompactionSuffix defers a trailing incomplete tool-call group
// (an assistant with tool calls missing any result in suffix, plus any partial
// tool results already in suffix for that group) to the next compaction page.
// If deferring would empty the entire suffix, it leaves suffix intact so the
// caller can handle the first group explicitly via completeFirstToolGroup.
func trimIncompleteCompactionSuffix(suffix []api.Message) ([]api.Message, bool) {
	if len(suffix) == 0 {
		return suffix, false
	}
	answeredCount := make(map[string]int)
	for _, msg := range suffix {
		if msg.Role == api.MessageRoleTool && msg.ToolResult != nil {
			if id := strings.TrimSpace(msg.ToolResult.ToolCallID); id != "" {
				answeredCount[id]++
			}
		}
	}
	cut := len(suffix)
	for cut > 0 {
		i := cut - 1
		for i >= 0 && (suffix[i].Role == api.MessageRoleTool || suffix[i].Role == api.MessageRoleSystem || !api.IsPromptHistoryMessage(suffix[i])) {
			i--
		}
		if i < 0 || suffix[i].Role != api.MessageRoleAssistant || len(suffix[i].ToolCalls) == 0 {
			break
		}
		complete := true
		for _, tc := range suffix[i].ToolCalls {
			if id := strings.TrimSpace(tc.ID); id != "" && answeredCount[id] <= 0 {
				complete = false
				break
			}
		}
		if complete || i == 0 {
			break
		}
		for j := i; j < cut; j++ {
			if suffix[j].Role == api.MessageRoleTool && suffix[j].ToolResult != nil {
				if id := strings.TrimSpace(suffix[j].ToolResult.ToolCallID); id != "" {
					answeredCount[id]--
				}
			}
		}
		cut = i
	}
	if cut < len(suffix) {
		return suffix[:cut], true
	}
	return suffix, false
}

// orphanToolRepairOrd detects when suffix begins with a tool result whose call
// was stripped from a legacy persisted base view (such as a partial parallel
// tool-call group) and returns the ordinal strictly before the owning assistant.
func orphanToolRepairOrd(base, suffix []api.Message) (int64, bool) {
	if len(base) == 0 || len(suffix) == 0 {
		return 0, false
	}
	baseCalls := make(map[string]bool)
	baseByID := make(map[string]api.Message, len(base))
	var lastAsstOrd int64
	for _, msg := range base {
		if msg.ID != "" {
			baseByID[msg.ID] = msg
		}
		if msg.Role == api.MessageRoleAssistant {
			if msg.Ord > lastAsstOrd {
				lastAsstOrd = msg.Ord
			}
			for _, tc := range msg.ToolCalls {
				if id := strings.TrimSpace(tc.ID); id != "" {
					baseCalls[id] = true
				}
			}
		}
	}
	suffixCalls := make(map[string]bool)
	for _, msg := range suffix {
		if msg.Role == api.MessageRoleAssistant {
			for _, tc := range msg.ToolCalls {
				if id := strings.TrimSpace(tc.ID); id != "" {
					suffixCalls[id] = true
				}
			}
			continue
		}
		if msg.Role != api.MessageRoleTool || msg.ToolResult == nil {
			continue
		}
		id := strings.TrimSpace(msg.ToolResult.ToolCallID)
		if id == "" || baseCalls[id] || suffixCalls[id] {
			continue
		}
		if asst, ok := baseByID[msg.ToolResult.AssistantMessageID]; ok && asst.Ord > 0 {
			return asst.Ord - 1, true
		}
		if lastAsstOrd > 0 {
			return lastAsstOrd - 1, true
		}
		return 0, true
	}
	return 0, false
}

// firstGroupUnansweredCalls returns unanswered tool call IDs if suffix starts
// with an assistant tool-call group that is still incomplete within suffix.
func firstGroupUnansweredCalls(suffix []api.Message) map[string]struct{} {
	first := 0
	for first < len(suffix) && !api.IsPromptHistoryMessage(suffix[first]) {
		first++
	}
	if first >= len(suffix) || suffix[first].Role != api.MessageRoleAssistant || len(suffix[first].ToolCalls) == 0 {
		return nil
	}
	answered := make(map[string]struct{})
	for _, msg := range suffix[first+1:] {
		if msg.Role == api.MessageRoleTool && msg.ToolResult != nil {
			if id := strings.TrimSpace(msg.ToolResult.ToolCallID); id != "" {
				answered[id] = struct{}{}
			}
		}
	}
	var missing map[string]struct{}
	for _, tc := range suffix[first].ToolCalls {
		if id := strings.TrimSpace(tc.ID); id != "" {
			if _, ok := answered[id]; !ok {
				if missing == nil {
					missing = make(map[string]struct{})
				}
				missing[id] = struct{}{}
			}
		}
	}
	return missing
}

func isUnsettledAssistant(msg api.Message) bool {
	return msg.Role == api.MessageRoleAssistant &&
		(msg.Visibility == api.MessageVisibilityInternal || msg.DraftStatus == api.DraftStatusLive)
}

func isSettledClosingPromptRow(msg api.Message) bool {
	if !api.IsPromptHistoryMessage(msg) || isUnsettledAssistant(msg) {
		return false
	}
	return msg.Role == api.MessageRoleUser ||
		(msg.Role == api.MessageRoleAssistant && len(msg.ToolCalls) == 0)
}

func hasSettledPromptAfterFirstGroup(suffix []api.Message) bool {
	first := 0
	for first < len(suffix) && !api.IsPromptHistoryMessage(suffix[first]) {
		first++
	}
	for _, msg := range suffix[first+1:] {
		if api.IsPromptHistoryMessage(msg) && !isUnsettledAssistant(msg) &&
			msg.Role.IsConversational() {
			return true
		}
	}
	return false
}

// completeFirstToolGroup reads forward past a page bound when the first
// tool-call group in suffix spans the whole page, stopping once all of its
// calls are answered, a settled tool-call-free prompt row closes an abandoned
// call, or a subsequent assistant tool-call group completes within the same
// aggregate row/byte budget. Unsettled drafts, EOF, or budget exhaustion defer
// safely without advancing coverage over an incomplete group. The returned
// lastEarlier is the last row read before the final page; an edit at or below
// it can have happened after its row was read.
func completeFirstToolGroup(ctx context.Context, transcriptStore Transcript, sessionID string, suffix []api.Message, missing map[string]struct{}, hasMore bool, bounds tailWindowBounds) (completed []api.Message, lastEarlier api.Message, more, stillInFlight bool, err error) {
	if len(suffix) > 0 {
		lastEarlier = suffix[len(suffix)-1]
	}
	if len(missing) == 0 {
		return suffix, lastEarlier, hasMore, false, nil
	}
	if hasSettledPromptAfterFirstGroup(suffix) {
		return suffix, lastEarlier, hasMore, false, nil
	}
	if !hasMore {
		return nil, lastEarlier, false, true, nil
	}
	maxExtraRows := max(UncompactedLimit, bounds.maxRows)
	maxExtraBytes := bounds.maxBytes
	if maxExtraBytes <= 0 {
		maxExtraBytes = 4 << 20
	}
	var extraRows, extraBytes int
	cursor := suffix[len(suffix)-1].Ord
	for len(missing) > 0 {
		lastEarlier = suffix[len(suffix)-1]
		page, err := transcriptStore.ReadMessageWindow(ctx, sessionID, messageview.MessageWindow{
			After:    true,
			AfterOrd: cursor,
			Limit:    UncompactedLimit,
		})
		if err != nil {
			return nil, lastEarlier, false, false, err
		}
		if len(page) == 0 {
			return nil, lastEarlier, false, true, nil
		}
		for idx, msg := range page {
			extraRows++
			extraBytes += estimateSingleMessageBytes(msg)
			if extraRows > maxExtraRows || extraBytes > maxExtraBytes {
				return nil, lastEarlier, false, true, nil
			}
			if isUnsettledAssistant(msg) {
				return nil, lastEarlier, false, true, nil
			}
			suffix = append(suffix, msg)
			cursor = msg.Ord
			if isSettledClosingPromptRow(msg) {
				more = idx+1 < len(page) || len(page) == UncompactedLimit
				return suffix, lastEarlier, more, false, nil
			}
			if api.IsPromptHistoryMessage(msg) && msg.Role == api.MessageRoleAssistant && len(msg.ToolCalls) > 0 {
				missing = make(map[string]struct{}, len(msg.ToolCalls))
				for _, tc := range msg.ToolCalls {
					if id := strings.TrimSpace(tc.ID); id != "" {
						missing[id] = struct{}{}
					}
				}
			} else if msg.Role == api.MessageRoleTool && msg.ToolResult != nil {
				delete(missing, strings.TrimSpace(msg.ToolResult.ToolCallID))
			}
			if len(missing) == 0 {
				more = idx+1 < len(page) || len(page) == UncompactedLimit
				return suffix, lastEarlier, more, false, nil
			}
		}
		if len(page) < UncompactedLimit {
			return nil, lastEarlier, false, true, nil
		}
	}
	return suffix, lastEarlier, hasMore, false, nil
}
