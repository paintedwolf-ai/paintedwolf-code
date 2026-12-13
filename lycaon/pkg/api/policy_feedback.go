package api

import "encoding/json"

// Policy feedback rows carry rendered guidance for the model and, per entry, a
// structured part the host reads for retention. The writer is the session's
// guidance delivery; these constants are the one definition both sides use.
const (
	// HostSignalPolicyFeedback identifies a queued policy advisory row.
	HostSignalPolicyFeedback = "policy_feedback"
	// ContentSourcePolicyGuidance marks the rendered guidance part.
	ContentSourcePolicyGuidance = "policy_guidance"
	// ContentSourcePolicyFeedback marks the structured entry part. It is host
	// data: model projection omits it.
	ContentSourcePolicyFeedback = "policy_feedback"
)

func isPolicyFeedbackMessage(msg Message) bool {
	if msg.Kind != MessageKindCoordinatorGuidance || msg.HostSignalID != HostSignalPolicyFeedback {
		return false
	}
	if IsInternalHostUserNudge(msg) {
		return true
	}
	msg = NormalizeMessageProvenance(msg)
	return msg.Role == MessageRoleSystem && msg.Visibility == MessageVisibilityInternal &&
		msg.Origin == MessageOriginHost && msg.Authority == ContentAuthoritySystem
}

// PolicyFeedbackRetainNextTurn keeps a post-turn policy advisory in prompt
// history until the session delivers its next final assistant reply.
const PolicyFeedbackRetainNextTurn = "next_turn"

type policyFeedbackMeta struct {
	Retain string `json:"retain"`
}

func retainsPolicyFeedbackForNextTurn(msg Message) bool {
	for _, part := range msg.ContentParts {
		if part.Source != ContentSourcePolicyFeedback {
			continue
		}
		var meta policyFeedbackMeta
		if json.Unmarshal([]byte(part.Content), &meta) == nil &&
			meta.Retain == PolicyFeedbackRetainNextTurn {
			return true
		}
	}
	return false
}

func isConsumedPolicyFeedback(msg Message, idx, lastFinalAssistant, lastBoundary int) bool {
	if !isPolicyFeedbackMessage(msg) {
		return false
	}
	if retainsPolicyFeedbackForNextTurn(msg) {
		return idx < lastFinalAssistant
	}
	return idx < lastBoundary
}

// dropConsumedPolicyFeedback removes non-blocking policy advisories once superseded.
// Advisories marked next_turn stay across the next turn's tool steps until its final reply.
func dropConsumedPolicyFeedback(messages []Message) []Message {
	lastFinalAssistant := -1
	lastBoundary := -1
	for i := len(messages) - 1; i >= 0; i-- {
		isAssistant := messages[i].Role == MessageRoleAssistant && !IsAgentNoteMessage(messages[i])
		if isAssistant && len(messages[i].ToolCalls) == 0 && lastFinalAssistant < 0 {
			lastFinalAssistant = i
		}
		if (isAssistant || IsUserIntentMessage(messages[i])) && lastBoundary < 0 {
			lastBoundary = i
		}
		if lastFinalAssistant >= 0 && lastBoundary >= 0 {
			break
		}
	}
	if lastBoundary <= 0 {
		return messages
	}
	hasConsumed := false
	for i := 0; i < lastBoundary; i++ {
		if isConsumedPolicyFeedback(messages[i], i, lastFinalAssistant, lastBoundary) {
			hasConsumed = true
			break
		}
	}
	if !hasConsumed {
		return messages
	}
	out := make([]Message, 0, len(messages))
	for i, msg := range messages {
		if isConsumedPolicyFeedback(messages[i], i, lastFinalAssistant, lastBoundary) {
			continue
		}
		out = append(out, msg)
	}
	return out
}
