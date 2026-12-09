package api

import "strings"

// UnconfirmedStepNotice is the transcript notice for an unverified attempt outcome.
const UnconfirmedStepNotice = "I couldn’t confirm the result of that step."

// Host signal grammar for recovery guidance. HostSignalID is persisted, so
// these prefixes are a stored format: DraftRecoverySignal and RepairSignal are
// its only formatters and ParseHostSignal its only parser.
const (
	draftRecoverySignalPrefix = "draft-recovery:"
	repairSignalPrefix        = "guidance:"
	hostSignalSeparator       = ":"
)

// HostSignal is the parsed form of a recovery guidance HostSignalID.
type HostSignal struct {
	// DraftTarget is the draft whose replacement consumes the guidance.
	DraftTarget string
	// Signal is the guidance occurrence identity inside a draft-recovery binding.
	Signal string
	// Repair holds the refused attempt's code and subject; nil when the signal
	// is not repair guidance.
	Repair *ToolFeedback
}

// DraftRecoverySignal binds host guidance to the draft whose replacement consumes it.
// The suffix retains the guidance occurrence identity for deduplication. A draft
// ID containing the separator cannot be bound and leaves the signal unbound.
func DraftRecoverySignal(draftID, signalID string) string {
	if draftID == "" || strings.Contains(draftID, hostSignalSeparator) {
		return signalID
	}
	return draftRecoverySignalPrefix + draftID + hostSignalSeparator + signalID
}

// RepairSignal identifies guidance that repairs a refused attempt. A subject
// scopes the repair to one target.
func RepairSignal(feedback ToolFeedback) string {
	code := strings.TrimSpace(feedback.Code)
	if code == "" {
		return ""
	}
	if feedback.Subject == nil {
		return repairSignalPrefix + code
	}
	kind := strings.TrimSpace(feedback.Subject.Kind)
	id := strings.TrimSpace(feedback.Subject.ID)
	if kind == "" || id == "" {
		return repairSignalPrefix + code
	}
	return repairSignalPrefix + code + hostSignalSeparator + kind + hostSignalSeparator + id
}

// ParseHostSignal reads a HostSignalID written by DraftRecoverySignal or
// RepairSignal. Any other signal parses to itself with no draft or repair.
// Codes and subject kinds are host identifiers without the separator, so only
// a subject ID may contain it.
func ParseHostSignal(signalID string) HostSignal {
	out := HostSignal{Signal: signalID}
	if rest, ok := strings.CutPrefix(signalID, draftRecoverySignalPrefix); ok {
		if target, inner, ok := strings.Cut(rest, hostSignalSeparator); ok && target != "" {
			out.DraftTarget, out.Signal = target, inner
		}
	}
	rest, ok := strings.CutPrefix(out.Signal, repairSignalPrefix)
	if !ok {
		return out
	}
	code, subject, scoped := strings.Cut(rest, hostSignalSeparator)
	if code == "" {
		return out
	}
	out.Repair = &ToolFeedback{Code: code}
	if !scoped {
		return out
	}
	if kind, id, ok := strings.Cut(subject, hostSignalSeparator); ok && kind != "" && id != "" {
		out.Repair.Subject = &FeedbackSubject{Kind: kind, ID: id}
	}
	return out
}

// IsActiveRepair reports repair guidance that still addresses the model.
func IsActiveRepair(message Message) bool {
	if !isHostGuidance(message) || message.DraftStatus == DraftStatusWithdrawn {
		return false
	}
	return ParseHostSignal(message.HostSignalID).Repair != nil
}

func isHostGuidance(message Message) bool {
	return message.Role == MessageRoleUser && message.Origin == MessageOriginHost &&
		message.Authority == ContentAuthoritySystem && message.Visibility == MessageVisibilityInternal &&
		message.Kind == MessageKindCoordinatorGuidance
}

// DraftRecoveryTarget returns the draft message ID targeted by a draft-recovery
// host guidance row, or empty when message is not a draft-recovery signal.
func DraftRecoveryTarget(message Message) string {
	if !isHostGuidance(message) {
		return ""
	}
	return ParseHostSignal(message.HostSignalID).DraftTarget
}

// orderDraftRecovery restores causal order without moving immutable transcript rows.
// A stable draft rail can precede guidance that its replacement already consumed.
func orderDraftRecovery(messages []Message) []Message {
	drafts := make(map[string]int)
	for i, message := range messages {
		if message.ID != "" && message.Role == MessageRoleAssistant {
			drafts[message.ID] = i
		}
	}
	before := make(map[int][]Message)
	moved := make(map[int]bool)
	for i, message := range messages {
		if target, ok := drafts[DraftRecoveryTarget(message)]; ok && target < i {
			before[target] = append(before[target], message)
			moved[i] = true
		}
	}
	if len(moved) == 0 {
		return messages
	}
	ordered := make([]Message, 0, len(messages))
	for i, message := range messages {
		ordered = append(ordered, before[i]...)
		if !moved[i] {
			ordered = append(ordered, message)
		}
	}
	return ordered
}
