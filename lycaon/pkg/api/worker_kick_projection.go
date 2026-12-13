package api

import "strings"

// Content sources for host kick instruction/data separation and historical
// wait-event projection. Provider projection uses these typed sources without
// mutating stored transcripts or parsing prose.
const (
	// ContentSourceKickInstruction marks the one-decision instruction part of a host kick.
	ContentSourceKickInstruction = "kick_instruction"
	// ContentSourceWorkerResultData marks attributed worker result data retained across turns.
	ContentSourceWorkerResultData = "worker_result_data"
	// ContentSourceHistoricalWaitEvent marks a resolved wait replayed as historical data.
	ContentSourceHistoricalWaitEvent = "historical_wait_event"
)

// projectHistoricalHostSignals expires one-decision kick instructions and
// demotes resolved wait wakes to attributed historical data on later requests.
// It operates only on the provider projection slice and never mutates stored rows.
func projectHistoricalHostSignals(messages []Message) []Message {
	if len(messages) == 0 {
		return messages
	}
	waitBoundary := lastHistoricalSignalBoundary(messages)
	kickBoundary := lastHistoricalKickBoundary(messages)
	if waitBoundary <= 0 && kickBoundary <= 0 {
		return messages
	}
	changed := false
	for i, msg := range messages {
		if i < historicalSignalBoundaryFor(msg, waitBoundary, kickBoundary) && needsHistoricalSignalProjection(msg) {
			changed = true
			break
		}
	}
	if !changed {
		return messages
	}
	out := make([]Message, 0, len(messages))
	for i, msg := range messages {
		if i >= historicalSignalBoundaryFor(msg, waitBoundary, kickBoundary) || !needsHistoricalSignalProjection(msg) {
			out = append(out, msg)
			continue
		}
		if projected, keep := projectHistoricalHostSignal(msg); keep {
			out = append(out, projected)
		}
	}
	return out
}

func historicalSignalBoundaryFor(msg Message, waitBoundary, kickBoundary int) int {
	if msg.Kind == MessageKindHostKick {
		return kickBoundary
	}
	return waitBoundary
}

func lastHistoricalSignalBoundary(messages []Message) int {
	for i := len(messages) - 1; i >= 0; i-- {
		isAssistant := messages[i].Role == MessageRoleAssistant && !IsAgentNoteMessage(messages[i])
		if isAssistant || IsUserIntentMessage(messages[i]) {
			return i
		}
	}
	return -1
}

// lastHistoricalKickBoundary distinguishes host kicks delivered immediately
// before the triggering user intent of the current undecided turn from prior
// consumed kicks. When the last meaningful boundary (non-note assistant or
// user intent) is a user intent, any trailing non-decision signals (such as
// host guidance or another fresh kick) do not expire kicks delivered after the
// preceding assistant or earlier user-intent boundary. Those kicks stay live
// for first use and expire once the assistant responds or a later user turn arrives.
func lastHistoricalKickBoundary(messages []Message) int {
	lastIdx := lastHistoricalSignalBoundary(messages)
	if lastIdx < 0 || !IsUserIntentMessage(messages[lastIdx]) {
		return lastIdx
	}
	for i := lastIdx - 1; i >= 0; i-- {
		isAssistant := messages[i].Role == MessageRoleAssistant && !IsAgentNoteMessage(messages[i])
		if isAssistant || IsUserIntentMessage(messages[i]) {
			return i
		}
	}
	return -1
}

func isWorkerFinishedHostSignal(signalID string) bool {
	switch strings.TrimSpace(signalID) {
	case "worker.task.finished", "coordinator-worker-task-finished":
		return true
	default:
		return false
	}
}

func needsHistoricalSignalProjection(msg Message) bool {
	switch msg.Kind {
	case MessageKindHostKick:
		if len(msg.ContentParts) == 0 {
			// Only restored legacy worker-finished kicks are demoted to worker
			// result data; unrelated host kicks keep their distinct authority.
			return isWorkerFinishedHostSignal(msg.HostSignalID) && strings.TrimSpace(msg.Content) != ""
		}
		for _, part := range msg.ContentParts {
			if part.Source == ContentSourceKickInstruction {
				return true
			}
		}
		return false
	case MessageKindHostLoopWake:
		if len(msg.ContentParts) == 1 &&
			msg.ContentParts[0].Source == ContentSourceHistoricalWaitEvent &&
			msg.ContentParts[0].Authority == ContentAuthorityNone {
			return false
		}
		return true
	default:
		return false
	}
}

func projectHistoricalHostSignal(msg Message) (Message, bool) {
	switch msg.Kind {
	case MessageKindHostKick:
		if len(msg.ContentParts) == 0 {
			if !isWorkerFinishedHostSignal(msg.HostSignalID) {
				return msg, true
			}
			content := strings.TrimSpace(msg.Content)
			if content == "" {
				return Message{}, false
			}
			projected := msg
			projected.Origin = MessageOriginHost
			projected.Authority = ContentAuthorityNone
			projected.TrustTier = ContentTrustTierTrusted
			projected.ContentParts = []MessageContentPart{{
				Content:   content,
				Origin:    MessageOriginHost,
				Authority: ContentAuthorityNone,
				TrustTier: ContentTrustTierTrusted,
				Source:    ContentSourceWorkerResultData,
			}}
			return projected, true
		}
		retained := make([]MessageContentPart, 0, len(msg.ContentParts))
		bodies := make([]string, 0, len(msg.ContentParts))
		for _, part := range msg.ContentParts {
			if part.Source == ContentSourceKickInstruction {
				continue
			}
			retained = append(retained, part)
			if trimmed := strings.TrimSpace(part.Content); trimmed != "" {
				bodies = append(bodies, trimmed)
			}
		}
		if len(retained) == 0 {
			return Message{}, false
		}
		projected := msg
		projected.Authority = ContentAuthorityNone
		projected.ContentParts = retained
		projected.Content = strings.Join(bodies, "\n\n")
		return projected, true

	case MessageKindHostLoopWake:
		content := strings.TrimSpace(msg.Content)
		if content == "" && len(msg.ContentParts) == 0 {
			return Message{}, false
		}
		projected := msg
		projected.Origin = MessageOriginHost
		projected.Authority = ContentAuthorityNone
		projected.TrustTier = ContentTrustTierTrusted
		projected.ContentParts = []MessageContentPart{{
			Content:   content,
			Origin:    MessageOriginHost,
			Authority: ContentAuthorityNone,
			TrustTier: ContentTrustTierTrusted,
			Source:    ContentSourceHistoricalWaitEvent,
		}}
		return projected, true

	default:
		return msg, true
	}
}
