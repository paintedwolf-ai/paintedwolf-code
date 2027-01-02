package api

import (
	"reflect"
	"slices"
	"strings"
)

// IsWorkflowBoundaryMessage reports span bookkeeping rows — never chat, never LLM history.
func IsWorkflowBoundaryMessage(msg Message) bool {
	return msg.Kind == MessageKindWorkflowBoundary
}

// IsInternalTranscriptMessage reports host rows hidden from Den chat (kicks, ambient boundaries).
func IsInternalTranscriptMessage(msg Message) bool {
	return msg.Visibility == MessageVisibilityInternal
}

// IsProgressCompleteMessage reports a completed-run progress snapshot — shown in Den chat as a
// read-only progress bar, never sent to the model as history.
func IsProgressCompleteMessage(msg Message) bool {
	return msg.Kind == MessageKindProgressComplete
}

// IsProgressUpdateMessage reports a mid-run progress delta — shown in Den chat as a strip of plan
// changes, never sent to the model as history.
func IsProgressUpdateMessage(msg Message) bool {
	return msg.Kind == MessageKindProgressUpdate
}

// IsWorkflowFeedbackMessage reports a phase's open-ended question — shown in Den chat as a
// persistent question card, never sent to the model as history (it is host-authored UI copy).
func IsWorkflowFeedbackMessage(msg Message) bool {
	return msg.Kind == MessageKindWorkflowFeedback
}

// IsWorkflowExplainMessage reports the host's note for a phase it holds. The
// note is written for the person; the coordinator reads the same facts itself.
func IsWorkflowExplainMessage(msg Message) bool {
	return msg.Kind == MessageKindWorkflowExplain
}

// IsBlueprintMessage reports a blueprint proposal card row — shown in Den chat inline by ord, never
// sent to the model as history (the blueprint body is host-authored UI copy).
func IsBlueprintMessage(msg Message) bool {
	return msg.Kind == MessageKindBlueprint
}

// UserIntentBoundary returns the history index after the most recent visible user
// intent message. Internal host rows and workflow span boundaries are skipped.
// Returns 0 when no visible user intent exists.
func UserIntentBoundary(history []Message) int {
	for i := len(history) - 1; i >= 0; i-- {
		if IsUserIntentMessage(history[i]) {
			return i + 1
		}
	}
	return 0
}

// LastUserIntentMessage returns the most recent visible user intent message.
func LastUserIntentMessage(history []Message) (Message, bool) {
	for _, msg := range slices.Backward(history) {
		if IsUserIntentMessage(msg) {
			return msg, true
		}
	}
	return Message{}, false
}

// UserTurnOrdinal counts visible user intent messages in history.
func UserTurnOrdinal(history []Message) int {
	n := 0
	for _, msg := range history {
		if IsUserIntentMessage(msg) {
			n++
		}
	}
	return n
}

// IsRetractedAttemptMessage reports an assistant attempt retracted before becoming
// canonical: a withdrawn proposal or a rejected coordinator attempt.
func IsRetractedAttemptMessage(msg Message) bool {
	return msg.DraftStatus.IsDiscarded()
}

// IsWorkerCompletionRecordMessage reports an append-only host summary record
// written by workerresults.Cards.Project for UI projection, grounding, and
// single-copy model delivery without mutating the persisted dispatch row.
func IsWorkerCompletionRecordMessage(msg Message) bool {
	return msg.Role == MessageRoleUser &&
		msg.Origin == MessageOriginHost &&
		msg.Visibility == MessageVisibilityInternal &&
		msg.ToolResult == nil &&
		msg.WorkerSummary != nil
}

// IsPromptHistoryMessage reports whether a stored row belongs in LLM completion history.
// Internal host user nudges remain visible to the model; rows whose kind declares
// model_history excluded and retracted attempts do not.
func IsPromptHistoryMessage(msg Message) bool {
	return !msg.Kind.ExcludedFromModelHistory() &&
		!IsRetractedAttemptMessage(msg)
}

// SpanScrollAnchor returns the message id history should scroll to for a workflow span start.
// Prefers the first visible user row (e.g. slash start); catalog runs fall back to the
// transcript-visible start boundary when no user row exists yet.
func SpanScrollAnchor(appended []Message, boundary Message) string {
	for _, msg := range appended {
		if IsWorkflowBoundaryMessage(msg) {
			continue
		}
		if msg.Role == MessageRoleUser && strings.TrimSpace(msg.Content) != "" {
			return msg.ID
		}
	}
	if !IsInternalTranscriptMessage(boundary) && strings.TrimSpace(boundary.ID) != "" {
		return boundary.ID
	}
	return ""
}

// IsInternalHostUserNudge reports a host steering row the model reads but Den hides.
func IsInternalHostUserNudge(msg Message) bool {
	msg = NormalizeMessageProvenance(msg)
	return msg.Role == MessageRoleUser && msg.Visibility == MessageVisibilityInternal &&
		msg.Origin == MessageOriginHost && msg.Authority.Effective() == ContentAuthoritySystem
}

// IsAgentNoteMessage reports a user-visible mid-turn assistant note.
func IsAgentNoteMessage(msg Message) bool {
	return msg.Role == MessageRoleAssistant && msg.Kind == MessageKindAgentNote
}

// EnsureToolCallGroupContiguityForPrompt moves intervening host and agent notes
// after tool results in model-facing history. Persisted order stays unchanged.
func EnsureToolCallGroupContiguityForPrompt(messages []Message) []Message {
	if len(messages) == 0 {
		return messages
	}
	type pendingGroup struct {
		remaining map[string]struct{}
	}
	var (
		out      []Message
		group    *pendingGroup
		deferred []Message
	)
	flushDeferred := func() {
		if len(deferred) == 0 {
			return
		}
		out = append(out, deferred...)
		deferred = nil
	}
	closeGroup := func() {
		if group == nil {
			return
		}
		flushDeferred()
		group = nil
	}
	toolCallIDFromResult := func(msg Message) string {
		if msg.ToolResult != nil {
			return strings.TrimSpace(msg.ToolResult.ToolCallID)
		}
		return ""
	}
	for _, msg := range messages {
		if msg.Role == MessageRoleAssistant && len(msg.ToolCalls) > 0 {
			closeGroup()
			out = append(out, msg)
			remaining := make(map[string]struct{})
			for _, tc := range msg.ToolCalls {
				if id := strings.TrimSpace(tc.ID); id != "" {
					remaining[id] = struct{}{}
				}
			}
			group = &pendingGroup{remaining: remaining}
			if len(group.remaining) == 0 {
				closeGroup()
			}
			continue
		}
		if group != nil {
			if msg.Role == MessageRoleTool {
				tcid := toolCallIDFromResult(msg)
				if tcid != "" {
					if _, ok := group.remaining[tcid]; ok {
						delete(group.remaining, tcid)
						out = append(out, msg)
						if len(group.remaining) == 0 {
							closeGroup()
						}
						continue
					}
				}
				out = append(out, msg)
				continue
			}
			if IsInternalHostUserNudge(msg) || IsAgentNoteMessage(msg) {
				deferred = append(deferred, msg)
				continue
			}
			closeGroup()
			out = append(out, msg)
			continue
		}
		flushDeferred()
		out = append(out, msg)
	}
	flushDeferred()
	return out
}

// CloseToolCallGroupsForPrompt drops unanswered calls and empty assistant rows.
// Tool results remain visible even when their call is absent.
func CloseToolCallGroupsForPrompt(messages []Message) []Message {
	if len(messages) == 0 {
		return messages
	}
	answered := make(map[string]struct{})
	for _, msg := range messages {
		if msg.Role != MessageRoleTool || msg.ToolResult == nil {
			continue
		}
		if id := strings.TrimSpace(msg.ToolResult.ToolCallID); id != "" {
			answered[id] = struct{}{}
		}
	}
	out := make([]Message, 0, len(messages))
	for _, msg := range messages {
		if msg.Role != MessageRoleAssistant || len(msg.ToolCalls) == 0 {
			out = append(out, msg)
			continue
		}
		kept := make([]ToolCall, 0, len(msg.ToolCalls))
		for _, tc := range msg.ToolCalls {
			if _, ok := answered[strings.TrimSpace(tc.ID)]; ok {
				kept = append(kept, tc)
			}
		}
		if len(kept) == len(msg.ToolCalls) {
			out = append(out, msg)
			continue
		}
		if len(kept) == 0 && strings.TrimSpace(msg.Content) == "" {
			continue
		}
		msg.ToolCalls = kept
		out = append(out, msg)
	}
	return out
}

// FilterPromptHistory is the prompt-history projection: transcript chrome and retracted
// attempts are removed, unanswered tool calls are closed, and surviving groups are made
// contiguous — all before diet, fit, or provider assembly. Derived mid-turn notes stay
// present so loop guards read durable publication; provider assembly applies
// FilterProviderPromptHistory before sending messages to the model.
func FilterPromptHistory(messages []Message) []Message {
	if len(messages) == 0 {
		return messages
	}
	out := make([]Message, 0, len(messages))
	for _, msg := range DropMisplacedWorkerCards(messages) {
		if IsPromptHistoryMessage(msg) {
			out = append(out, msg)
		}
	}
	return EnsureToolCallGroupContiguityForPrompt(CloseToolCallGroupsForPrompt(orderDraftRecovery(out)))
}

// DropMisplacedWorkerCards leaves out the cards of ended workers that stand in
// stored chats as further results of the call that started them. Such a card names
// another tool than its call, which has a result of its own.
func DropMisplacedWorkerCards(messages []Message) []Message {
	called := map[string]string{}
	misplaced := func(msg Message) bool {
		for _, call := range msg.ToolCalls {
			called[call.ID] = call.Name
		}
		result := msg.ToolResult
		if result == nil || result.Dispatch == nil {
			return false
		}
		name := called[result.ToolCallID]
		return name != "" && name != result.Tool
	}
	if !slices.ContainsFunc(messages, misplaced) {
		return messages
	}
	return slices.DeleteFunc(slices.Clone(messages), misplaced)
}

// FilterSummaryHistory projects durable history for a summary that replaces it.
func FilterSummaryHistory(messages []Message) []Message {
	return DropDerivedMidTurnNotes(dropOutdatedGuidance(FilterPromptHistory(messages)))
}

// FilterProviderPromptHistory projects durable history for provider assembly.
func FilterProviderPromptHistory(messages []Message) []Message {
	return ProviderHistoryForm(FilterPromptHistory(messages))
}

// ProviderHistoryForm gives rows of prompt history the form a provider reads.
// Rows that already have it stay unchanged.
func ProviderHistoryForm(messages []Message) []Message {
	return dedupKickDataCoveredByCompletionRecords(projectHistoricalHostSignals(DropDerivedMidTurnNotes(messages)))
}

// rehydrateCanonical always come from the canonical row.
var rehydrateCanonical = DeclareFields[Message](FieldSet{
	"Kind":              "a row's kind classifies it",
	"NoteCarrierID":     "the stored note names its carrier",
	"HostSignalID":      "identity of the host signal the row records",
	"WorkflowRunID":     "identity of the workflow run the row belongs to",
	"Visibility":        "visibility is a stored decision",
	"Ord":               "the creation ordinal orders the transcript",
	"Seq":               "the mutation clock orders patches",
	"DraftVersionCount": "the draft lifecycle is stored, not projected",
	"DraftStatus":       "the draft lifecycle is stored, not projected",
})

// rehydrateKeeps are decided by the projection, even when it leaves them empty.
var rehydrateKeeps = DeclareFields[Message](FieldSet{
	"Content":               "the projection's content is the compacted text",
	"ContentParts":          "parts are compacted with the content",
	"ToolCalls":             "the projection decides which calls stay paired with results",
	"ToolResult":            "compaction rewrites the result; callers restore it with the compacted text",
	"EvidenceHandles":       "handles follow the projected content",
	"CompactedChunk":        "compaction state belongs to the projection",
	"CompactionCheckpoint":  "compaction state belongs to the projection",
	"Diet":                  "compaction state belongs to the projection",
	"ContextPinned":         "prompt assembly marks the projection",
	"PromptCacheBreakpoint": "prompt assembly marks the projection",
	"RequestAssembly":       "transient request assembly state",
	"ModelReasoning":        "restored below only for an unchanged assistant turn",
})

// RehydrateTranscriptProjectionFields restores what a lossy projection of a
// row (a compaction or diet IR) left empty from the canonical row. Identity,
// ordering, visibility and lifecycle fields always come from the canonical row.
func RehydrateTranscriptProjectionFields(projected, canonical Message) Message {
	if projected.ID == "" || canonical.ID == "" || projected.ID != canonical.ID {
		return projected
	}
	unchangedTurn := projected.Role == MessageRoleAssistant && canonical.Role == MessageRoleAssistant && projected.CompactedChunk == nil && projected.Content == canonical.Content && reflect.DeepEqual(projected.ToolCalls, canonical.ToolCalls)
	out := reflect.ValueOf(&projected).Elem()
	from := reflect.ValueOf(canonical)
	for i := range out.NumField() {
		name := out.Type().Field(i).Name
		if rehydrateKeeps.Has(name) {
			continue
		}
		if rehydrateCanonical.Has(name) || emptyProjectionField(out.Field(i)) {
			out.Field(i).Set(from.Field(i))
		}
	}
	projected.ModelReasoning = nil
	if unchangedTurn {
		projected.ModelReasoning = canonical.ModelReasoning
	}
	return projected
}

// emptyProjectionField reports a field a projection dropped; an empty list
// carries nothing either.
func emptyProjectionField(v reflect.Value) bool {
	switch v.Kind() {
	case reflect.Slice, reflect.Map:
		return v.Len() == 0
	default:
		return v.IsZero()
	}
}
