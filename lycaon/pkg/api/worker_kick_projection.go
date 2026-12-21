package api

import (
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/pkg/requestframe"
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

// dedupKickDataCoveredByCompletionRecords drops a projected worker-finished
// kick's duplicate data row from history when an earlier terminal completion
// record for the same worker already delivers that result. Earlier completion
// records stay immutable across turns and retries, distinct nonterminal
// outcomes remain intact, and live kick instructions still project to the tail.
func dedupKickDataCoveredByCompletionRecords(messages []Message) []Message {
	if len(messages) == 0 {
		return messages
	}
	var terminalJobs map[string]struct{}
	var out []Message
	for i, msg := range messages {
		if jobID := TerminalCompletionRecordJobID(msg); jobID != "" {
			if terminalJobs == nil {
				terminalJobs = make(map[string]struct{})
			}
			terminalJobs[jobID] = struct{}{}
			if out != nil {
				out = append(out, msg)
			}
			continue
		}
		if jobID := workerNoticeKickJobID(msg); jobID != "" {
			if _, covered := terminalJobs[jobID]; covered {
				if out == nil {
					out = make([]Message, 0, len(messages)-1)
					out = append(out, messages[:i]...)
				}
				continue
			}
		}
		if out != nil {
			out = append(out, msg)
		}
	}
	if out == nil {
		return messages
	}
	return out
}

// TerminalCompletionRecordJobID returns the worker job ID when msg is an
// append-only terminal worker completion record (excluding held and
// needs_decision nonterminal outcomes).
func TerminalCompletionRecordJobID(msg Message) string {
	if !IsWorkerCompletionRecordMessage(msg) || msg.WorkerSummary == nil {
		return ""
	}
	switch msg.WorkerSummary.Status {
	case WorkerSummaryStatusHeld, WorkerSummaryStatusNeedsDecision:
		return ""
	case WorkerSummaryStatusComplete, WorkerSummaryStatusPartial, WorkerSummaryStatusFailed, WorkerSummaryStatusCanceled, WorkerSummaryStatusOpen:
	}
	if id := strings.TrimSpace(msg.WorkerID); id != "" {
		return id
	}
	return strings.TrimSpace(msg.WorkerSummary.WorkerID)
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
	return strings.TrimSpace(msg.WorkerID)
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
			noticeJobID := workerNoticeKickJobID(msg)
			noticeMsgID := ""
			if noticeJobID != "" {
				noticeMsgID = strings.TrimSpace(msg.ID)
			}
			out = append(out, Message{
				ID:              liveHostSignalTailID(msg.ID, i),
				RequestAssembly: requestframe.State{NoticeMessageID: noticeMsgID},
				Role:            MessageRoleUser,
				Origin:          MessageOriginHost,
				Authority:       ContentAuthoritySystem,
				TrustTier:       ContentTrustTierTrusted,
				Kind:            MessageKindHostKick,
				HostSignalID:    msg.HostSignalID,
				Visibility:      MessageVisibilityInternal,
				WorkerID:        noticeJobID,
				Content:         strings.Join(bodies, "\n\n"),
				ContentParts:    instParts,
			})
		case MessageKindWorkflowBoundary,
			MessageKindProgressComplete,
			MessageKindProgressUpdate,
			MessageKindWorkflowFeedback,
			MessageKindWorkflowExplain,
			MessageKindDraft,
			MessageKindIndexWarming,
			MessageKindSuperseded,
			MessageKindBlueprint,
			MessageKindAgentNote,
			MessageKindCompletionReport,
			MessageKindIterationCapCloseout,
			MessageKindCoordinatorGuidance,
			MessageKindHostNudge,
			MessageKindStandingWatchPrompt,
			MessageKindHostSecretRedactionNotice,
			MessageKindUserContinuation,
			MessageKindWorkerAssignment,
			MessageKindWorkerDecisionAnswer,
			MessageKindCloseoutBlocked:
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
	case MessageKindWorkflowBoundary,
		MessageKindProgressComplete,
		MessageKindProgressUpdate,
		MessageKindWorkflowFeedback,
		MessageKindWorkflowExplain,
		MessageKindDraft,
		MessageKindIndexWarming,
		MessageKindSuperseded,
		MessageKindBlueprint,
		MessageKindAgentNote,
		MessageKindCompletionReport,
		MessageKindIterationCapCloseout,
		MessageKindCoordinatorGuidance,
		MessageKindHostNudge,
		MessageKindStandingWatchPrompt,
		MessageKindHostSecretRedactionNotice,
		MessageKindUserContinuation,
		MessageKindWorkerAssignment,
		MessageKindWorkerDecisionAnswer,
		MessageKindCloseoutBlocked:
		return false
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

	case MessageKindWorkflowBoundary,
		MessageKindProgressComplete,
		MessageKindProgressUpdate,
		MessageKindWorkflowFeedback,
		MessageKindWorkflowExplain,
		MessageKindDraft,
		MessageKindIndexWarming,
		MessageKindSuperseded,
		MessageKindBlueprint,
		MessageKindAgentNote,
		MessageKindCompletionReport,
		MessageKindIterationCapCloseout,
		MessageKindCoordinatorGuidance,
		MessageKindHostNudge,
		MessageKindStandingWatchPrompt,
		MessageKindHostSecretRedactionNotice,
		MessageKindUserContinuation,
		MessageKindWorkerAssignment,
		MessageKindWorkerDecisionAnswer,
		MessageKindCloseoutBlocked:
		return msg, true
	default:
		return msg, true
	}
}
