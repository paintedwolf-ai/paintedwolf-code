package compaction

import "github.com/lycaon/lycaon/pkg/api"

func recentCompactionCount(cfg CompactionConfig, messages []ContextMessage, budget int) int {
	recent := max(1, cfg.KeepRecentMessages)
	if cfg.ModelContextWindow > 0 {
		for recent > 1 && EstimateMessagesTokens(retainedCompactionMessages(messages, recent)) > max(1, budget) {
			recent--
		}
	}
	return recent
}

// retainedCompactionMessages keeps pinned instructions and complete tool exchanges
// at the recent-history boundary, in their original order.
func retainedCompactionMessages(messages []ContextMessage, keepRecent int) []ContextMessage {
	start := recentCompactionStart(messages, keepRecent)
	kickBoundary := liveHostKickBoundary(messages)
	var out []ContextMessage
	for i, msg := range messages {
		if i >= start || isRetainedOutsideTail(msg, i, kickBoundary) {
			out = append(out, msg)
		}
	}
	return out
}

// System injects do not consume conversation retention. A parallel tool batch
// stays with its producing assistant row even when it crosses the count boundary.
func recentCompactionStart(messages []ContextMessage, keepRecent int) int {
	if keepRecent <= 0 {
		return 0
	}
	start := len(messages)
	for start > 0 && keepRecent > 0 {
		start--
		if messages[start].Role != string(api.MessageRoleSystem) {
			keepRecent--
		}
	}
	for start > 0 && start < len(messages) && messages[start].Role == string(api.MessageRoleTool) {
		start--
	}
	if start > 0 && start < len(messages) && messages[start].Role == string(api.MessageRoleAssistant) && messages[start].ID != "" {
		target := messages[start].ID
		for start > 0 && messages[start-1].DraftRecoveryTarget == target {
			start--
		}
	}
	return start
}

func retainedMessageIDs(messages []ContextMessage) map[string]struct{} {
	out := make(map[string]struct{}, len(messages))
	for _, msg := range messages {
		if msg.ID != "" {
			out[msg.ID] = struct{}{}
		}
	}
	return out
}

func removedCompactionMessages(all, retained []ContextMessage) []ContextMessage {
	kept := retainedMessageIDs(retained)
	var out []ContextMessage
	for _, msg := range all {
		if _, ok := kept[msg.ID]; !ok {
			out = append(out, msg)
		}
	}
	return out
}
