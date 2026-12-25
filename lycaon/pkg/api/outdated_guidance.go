package api

import (
	"slices"
	"strings"
)

// ReplacesGuidance reports whether newer host guidance makes an older row
// outdated: it repeats the older row's signal, or both ask for a repair.
func ReplacesGuidance(newer, older Message) bool {
	if !isReplaceableGuidance(older) || !isReplaceableGuidance(newer) {
		return false
	}
	_, signal, _ := ParseHostSignal(strings.TrimSpace(newer.HostSignalID))
	_, olderSignal, _ := ParseHostSignal(strings.TrimSpace(older.HostSignalID))
	return (signal != "" && olderSignal == signal) ||
		(IsActiveRepair(newer) && IsActiveRepair(older))
}

func isReplaceableGuidance(msg Message) bool {
	return IsInternalHostUserNudge(msg) && msg.DraftStatus != DraftStatusWithdrawn &&
		!msg.Kind.IsLiveHostSignal() && !isPolicyFeedbackMessage(msg)
}

// dropOutdatedGuidance removes host guidance that a later row has settled. A
// request keeps what an earlier one carried, so only a rebuild of the history,
// where the cut is recorded, may leave these rows out.
func dropOutdatedGuidance(messages []Message) []Message {
	lastReply, lastDecision := -1, -1
	answers := make(map[string]bool)
	for i, msg := range messages {
		reply := msg.Role == MessageRoleAssistant && !IsAgentNoteMessage(msg)
		if reply && len(msg.ToolCalls) == 0 {
			lastReply = i
			answers[msg.ID] = msg.ID != ""
		}
		if reply || IsUserIntentMessage(msg) {
			lastDecision = i
		}
	}
	request := UserIntentBoundary(messages)
	outdated := func(i int, msg Message) bool {
		if isPolicyFeedbackMessage(msg) {
			return isConsumedPolicyFeedback(msg, i, lastReply, lastDecision)
		}
		// The reply to a refused draft takes the draft's place or, when that
		// was withdrawn, one behind the refusal.
		target := DraftRecoveryTarget(msg)
		return answers[target] || (target != "" && i < lastReply) ||
			(IsActiveRepair(msg) && i < request-1) ||
			slices.ContainsFunc(messages[i+1:], func(later Message) bool { return ReplacesGuidance(later, msg) })
	}
	var out []Message
	for i, msg := range messages {
		drop := outdated(i, msg)
		if drop && out == nil {
			out = append(make([]Message, 0, len(messages)), messages[:i]...)
		}
		if !drop && out != nil {
			out = append(out, msg)
		}
	}
	if out == nil {
		return messages
	}
	return out
}
