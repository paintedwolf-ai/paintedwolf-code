package api

import (
	"fmt"
	"strings"
)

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
	// LiveHostSignalTailIDPrefix marks live one-turn host wake/kick authority
	// projected into the volatile decision tail.
	LiveHostSignalTailIDPrefix = "tail:host_signal:"
)

// dedupNoticeCoveredCompletionRecords suppresses an append-only terminal worker
// completion record from provider history ONLY when a typed worker-finished kick
// notice for the same worker appears in the same inter-turn host segment (with
// no intervening assistant turn). Scoping to the inter-turn segment guarantees
// a later delayed notice can never retroactively mutate previously sent history,
// and restricting to terminal summaries preserves distinct nonterminal outcomes
// (held, needs_decision) for the same job.
func dedupNoticeCoveredCompletionRecords(messages []Message) []Message {
	if len(messages) == 0 {
		return messages
	}
	var out []Message
	segStart := 0
	for segStart < len(messages) {
		segEnd := segStart
		for segEnd < len(messages) && messages[segEnd].Role != MessageRoleAssistant {
			segEnd++
		}
		var covered map[string]struct{}
		for i := segStart; i < segEnd; i++ {
			if jobID := workerNoticeKickJobID(messages[i]); jobID != "" {
				if covered == nil {
					covered = make(map[string]struct{})
				}
				covered[jobID] = struct{}{}
			}
		}
		if len(covered) > 0 {
			for i := segStart; i < segEnd; i++ {
				msg := messages[i]
				if isSuppressedTerminalCompletionRecord(msg, covered) {
					if out == nil {
						out = make([]Message, 0, len(messages)-1)
						out = append(out, messages[:i]...)
					}
					continue
				}
				if out != nil {
					out = append(out, msg)
				}
			}
		} else if out != nil {
			out = append(out, messages[segStart:segEnd]...)
		}
		if segEnd < len(messages) {
			if out != nil {
				out = append(out, messages[segEnd])
			}
			segEnd++
		}
		segStart = segEnd
	}
	if out == nil {
		return messages
	}
	return out
}

func isSuppressedTerminalCompletionRecord(msg Message, covered map[string]struct{}) bool {
	if !IsWorkerCompletionRecordMessage(msg) || msg.WorkerSummary == nil {
		return false
	}
	// Nonterminal outcomes (held, needs_decision) are distinct events and must
	// never be suppressed by a terminal worker-finished kick notice.
	switch msg.WorkerSummary.Status {
	case WorkerSummaryStatusHeld, WorkerSummaryStatusNeedsDecision:
		return false
	}
	jobID := strings.TrimSpace(msg.WorkerID)
	if jobID == "" {
		jobID = strings.TrimSpace(msg.WorkerSummary.WorkerID)
	}
	_, dup := covered[jobID]
	return dup
}

func workerNoticeKickJobID(msg Message) string {
	if msg.Kind != MessageKindHostKick {
		return ""
	}
	hasData := false
	for _, part := range msg.ContentParts {
		if part.Source == ContentSourceWorkerResultData && strings.TrimSpace(part.Content) != "" {
			hasData = true
			break
		}
	}
	if !hasData {
		return ""
	}
	if id := strings.TrimSpace(msg.WorkerID); id != "" {
		return id
	}
	if msg.WorkerNotice != nil {
		return strings.TrimSpace(msg.WorkerNotice.JobID)
	}
	return ""
}

// projectHistoricalHostSignals projects host wakes and kicks into their stable
// attributed history form from first exposure so cached history rows never
// mutate when consumption boundaries advance. Live one-turn authority is
// emitted separately in the decision tail by LiveHostSignalTailMessages.
// It operates only on the provider projection slice and never mutates stored rows.
func projectHistoricalHostSignals(messages []Message) []Message {
	if len(messages) == 0 {
		return messages
	}
	changed := false
	for _, msg := range messages {
		if needsHistoricalSignalProjection(msg) {
			changed = true
			break
		}
	}
	if !changed {
		return messages
	}
	out := make([]Message, 0, len(messages))
	for _, msg := range messages {
		if !needsHistoricalSignalProjection(msg) {
			out = append(out, msg)
			continue
		}
		if projected, keep := projectHistoricalHostSignal(msg); keep {
			out = append(out, projected)
		}
	}
	return out
}

// LiveHostSignalTailMessages extracts live, unconsumed one-turn host wake and
// kick instruction authority for the decision tail. It preserves distinct wake
// and kick consumption boundaries (including a kick immediately before a
// triggering user intent) and never elevates worker data to instructions.
func LiveHostSignalTailMessages(messages []Message) []Message {
	base := DropDerivedMidTurnNotes(FilterPromptHistory(messages))
	if len(base) == 0 {
		return nil
	}
	waitBoundary := lastHistoricalSignalBoundary(base)
	kickBoundary := lastHistoricalKickBoundary(base)
	var out []Message
	for i, msg := range base {
		if i < historicalSignalBoundaryFor(msg, waitBoundary, kickBoundary) {
			continue
		}
		switch msg.Kind {
		case MessageKindHostLoopWake:
			if len(msg.ContentParts) == 1 &&
				msg.ContentParts[0].Source == ContentSourceHistoricalWaitEvent &&
				msg.ContentParts[0].Authority == ContentAuthorityNone {
				continue
			}
			content := strings.TrimSpace(msg.Content)
			if content == "" {
				continue
			}
			out = append(out, Message{
				ID:           liveHostSignalTailID(msg.ID, i),
				Role:         MessageRoleUser,
				Origin:       MessageOriginHost,
				Authority:    ContentAuthoritySystem,
				TrustTier:    ContentTrustTierTrusted,
				Kind:         MessageKindHostLoopWake,
				HostSignalID: msg.HostSignalID,
				Visibility:   MessageVisibilityInternal,
				Content:      content,
			})
		case MessageKindHostKick:
			if len(msg.ContentParts) == 0 {
				continue
			}
			var instParts []MessageContentPart
			var bodies []string
			for _, part := range msg.ContentParts {
				if part.Source != ContentSourceKickInstruction {
					continue
				}
				trimmed := strings.TrimSpace(part.Content)
				if trimmed == "" {
					continue
				}
				instParts = append(instParts, MessageContentPart{
					Content:   trimmed,
					Origin:    MessageOriginHost,
					Authority: ContentAuthoritySystem,
					TrustTier: ContentTrustTierTrusted,
					Source:    ContentSourceKickInstruction,
				})
				bodies = append(bodies, trimmed)
			}
			if len(instParts) == 0 {
				continue
			}
			out = append(out, Message{
				ID:           liveHostSignalTailID(msg.ID, i),
				Role:         MessageRoleUser,
				Origin:       MessageOriginHost,
				Authority:    ContentAuthoritySystem,
				TrustTier:    ContentTrustTierTrusted,
				Kind:         MessageKindHostKick,
				HostSignalID: msg.HostSignalID,
				Visibility:   MessageVisibilityInternal,
				Content:      strings.Join(bodies, "\n\n"),
				ContentParts: instParts,
			})
		}
	}
	return out
}

func liveHostSignalTailID(id string, idx int) string {
	id = strings.TrimSpace(id)
	if id == "" {
		return fmt.Sprintf("%s%d", LiveHostSignalTailIDPrefix, idx)
	}
	return LiveHostSignalTailIDPrefix + id
}

func historicalSignalBoundaryFor(msg Message, waitBoundary, kickBoundary int) int {
	if msg.Kind == MessageKindHostKick {
		return kickBoundary
	}
	return waitBoundary
}

func lastHistoricalSignalBoundary(messages []Message) int {
	return lastHistoricalSignalBoundaryBy(len(messages), func(i int) Message { return messages[i] })
}

func lastHistoricalSignalBoundaryBy(n int, at func(int) Message) int {
	for i := n - 1; i >= 0; i-- {
		msg := at(i)
		isAssistant := msg.Role == MessageRoleAssistant && !IsAgentNoteMessage(msg)
		if isAssistant || IsUserIntentMessage(msg) {
			return i
		}
	}
	return -1
}

// LastHistoricalKickBoundaryBy returns the index at or before which host kicks
// are historical (aged). It distinguishes host kicks delivered immediately
// before the triggering user intent of the current undecided turn from prior
// consumed kicks, while aging kicks preceding an earlier user intent or real
// assistant reply.
func LastHistoricalKickBoundaryBy(n int, at func(int) Message) int {
	lastIdx := lastHistoricalSignalBoundaryBy(n, at)
	if lastIdx < 0 || !IsUserIntentMessage(at(lastIdx)) {
		return lastIdx
	}
	for i := lastIdx - 1; i >= 0; i-- {
		msg := at(i)
		isAssistant := msg.Role == MessageRoleAssistant && !IsAgentNoteMessage(msg)
		if isAssistant || IsUserIntentMessage(msg) {
			return i
		}
	}
	return -1
}

func lastHistoricalKickBoundary(messages []Message) int {
	return LastHistoricalKickBoundaryBy(len(messages), func(i int) Message { return messages[i] })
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
