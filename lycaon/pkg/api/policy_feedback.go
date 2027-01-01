package api

import "encoding/json"

// Policy feedback rows carry rendered guidance for the model and, per entry, a
// structured part the host reads for retention. The writer is the session's
// guidance delivery; HostSignalPolicyFeedback and the ContentSource* constants
// in content_sources.go are the one definition both sides use.
const (
	// HostSignalPolicyFeedback identifies a queued policy advisory row.
	HostSignalPolicyFeedback = "policy_feedback"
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
		msg.Origin == MessageOriginHost && msg.Authority.Effective() == ContentAuthoritySystem
}

// PolicyFeedbackRetainNextTurn keeps a post-turn policy advisory in prompt
// history until the session delivers its next final assistant reply.
const PolicyFeedbackRetainNextTurn = "next_turn"

type policyFeedbackMeta struct {
	Code   string `json:"code"`
	Retain string `json:"retain"`
}

// PolicyFeedbackTells reports whether msg is a policy feedback row with an
// entry for code.
func PolicyFeedbackTells(msg Message, code string) bool {
	return code != "" && isPolicyFeedbackMessage(msg) && policyFeedbackHas(msg, func(meta policyFeedbackMeta) bool { return meta.Code == code })
}

func policyFeedbackHas(msg Message, match func(policyFeedbackMeta) bool) bool {
	for _, part := range msg.ContentParts {
		if part.Source != ContentSourcePolicyFeedback {
			continue
		}
		var meta policyFeedbackMeta
		if json.Unmarshal([]byte(part.Content), &meta) == nil && match(meta) {
			return true
		}
	}
	return false
}

func retainsPolicyFeedbackForNextTurn(msg Message) bool {
	return policyFeedbackHas(msg, func(meta policyFeedbackMeta) bool { return meta.Retain == PolicyFeedbackRetainNextTurn })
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
