package promptloop

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/completioncue"
	"github.com/lycaon/lycaon/internal/coordinator/guard"
	"github.com/lycaon/lycaon/internal/hostmarker"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

const planCompletionCueMessageID = "host-plan-completion-cue"

func currentUserIntentID(history []api.Message) string {
	intent, ok := api.LastUserIntentMessage(history)
	if !ok {
		return ""
	}
	return strings.TrimSpace(intent.ID)
}

func canActAndUpdateProgress(callable []tools.ToolMeta) bool {
	hasUpdateProgress := false
	hasActionTool := false
	for _, meta := range callable {
		name := strings.TrimSpace(meta.Name)
		if name == "" {
			continue
		}
		if name == toolcontract.ToolUpdateProgress {
			hasUpdateProgress = true
		} else {
			hasActionTool = true
		}
	}
	return hasUpdateProgress && hasActionTool
}

func (l *modelTurn) appendCompletionCue(
	ctx context.Context,
	sess *api.Session,
	sessionID, profileID string,
	history, messages []api.Message,
	callable []tools.ToolMeta,
	toolUse modelcall.ToolUse,
	st *promptLoopTurnState,
) []api.Message {
	if l == nil || l.Context == nil || l.Context.Deps.CompletionCues == nil {
		return messages
	}
	if sess == nil || sess.IsWorkerChild() || !guard.IsCoordinatorProfile(profileID) {
		return messages
	}
	intentID := currentUserIntentID(history)
	var binding completioncue.DecisionBinding
	if st != nil && st.decisionCue != nil && st.decisionCue.IntentID == intentID {
		binding = *st.decisionCue
	} else {
		ordinary := (st == nil || !st.proseFinish) &&
			toolUse == modelcall.ToolUseAllowed &&
			canActAndUpdateProgress(callable) &&
			!hasTrailingStructuredRemedy(history, st)
		workflowRunID := ""
		if st != nil {
			workflowRunID = strings.TrimSpace(st.coordinatorFrame.RunContext.RunID)
		}
		var pendingCount func(context.Context) (int, bool)
		if l.Context.Deps.PendingProgressCount != nil {
			pendingCount = func(ctx context.Context) (int, bool) {
				return l.Context.Deps.PendingProgressCount(ctx, sess)
			}
		}
		var confirmCheck func(context.Context, completioncue.CheckFact) bool
		if l.Context.Deps.ConfirmCheckCurrent != nil {
			confirmCheck = func(ctx context.Context, check completioncue.CheckFact) bool {
				return l.Context.Deps.ConfirmCheckCurrent(ctx, sess, check)
			}
		}
		binding = l.Context.Deps.CompletionCues.SelectForDecision(ctx, completioncue.SelectInput{
			SessionID:           sessionID,
			WorkflowRunID:       workflowRunID,
			IntentID:            intentID,
			OrdinaryDecision:    ordinary,
			PendingCount:        pendingCount,
			ConfirmCheckCurrent: confirmCheck,
		})
		if st != nil {
			copied := binding
			st.decisionCue = &copied
		}
	}
	if binding.Code == "" {
		return messages
	}
	var rules *oar.RuleSet
	if l.Context.Deps.CompletionCueRules != nil {
		rules = l.Context.Deps.CompletionCueRules(ctx, sessionID)
	}
	content, _ := rules.RenderHint(binding.Code)
	if content == "" {
		return messages
	}
	cue := api.Message{
		ID:           planCompletionCueMessageID,
		Role:         api.MessageRoleSystem,
		Content:      content,
		Origin:       api.MessageOriginHost,
		Authority:    api.ContentAuthoritySystem,
		TrustTier:    api.ContentTrustTierTrusted,
		HostSignalID: binding.Code,
	}
	return insertCompletionCue(messages, cue)
}

// hasTrailingStructuredRemedy reports whether a structured host remedy or
// citation-repair state already directs the next model decision.
func hasTrailingStructuredRemedy(history []api.Message, st *promptLoopTurnState) bool {
	if st != nil && st.citationRepair {
		return true
	}
	for i := len(history) - 1; i >= 0; i-- {
		msg := history[i]
		if (msg.Role == api.MessageRoleAssistant && !api.IsAgentNoteMessage(msg)) || api.IsUserIntentMessage(msg) {
			break
		}
		if msg.Origin == api.MessageOriginHost {
			switch msg.Kind {
			case api.MessageKindHostKick,
				api.MessageKindHostNudge,
				api.MessageKindCoordinatorGuidance,
				api.MessageKindCloseoutBlocked:
				return true
			case api.MessageKindWorkflowBoundary,
				api.MessageKindProgressComplete,
				api.MessageKindProgressUpdate,
				api.MessageKindWorkflowFeedback,
				api.MessageKindWorkflowExplain,
				api.MessageKindDraft,
				api.MessageKindIndexWarming,
				api.MessageKindSuperseded,
				api.MessageKindBlueprint,
				api.MessageKindAgentNote,
				api.MessageKindCompletionReport,
				api.MessageKindIterationCapCloseout,
				api.MessageKindStandingWatchPrompt,
				api.MessageKindHostLoopWake,
				api.MessageKindHostSecretRedactionNotice,
				api.MessageKindUserContinuation,
				api.MessageKindWorkerAssignment,
				api.MessageKindWorkerDecisionAnswer:
			}
		}
		if msg.Role == api.MessageRoleTool && msg.ToolResult != nil &&
			msg.ToolResult.Outcome == api.ToolResultOutcomeRejected {
			return true
		}
	}
	return false
}

// insertCompletionCue places the trusted hint with current progress guidance
// in the dynamic section, before the final live action context and board.
func insertCompletionCue(messages []api.Message, cue api.Message) []api.Message {
	idx := -1
	for i, msg := range messages {
		if msg.ID == hostmarker.TurnStateBlockID {
			idx = i + 1
			break
		}
	}
	if idx < 0 {
		for i, msg := range messages {
			if msg.PromptCacheBreakpoint == api.PromptCacheTierHistory {
				idx = i + 1
				break
			}
		}
	}
	if idx < 0 {
		for i, msg := range messages {
			if msg.ID == hostmarker.BoardBlockID {
				idx = i
				break
			}
		}
	}
	if idx < 0 || idx >= len(messages) {
		return append(messages, cue)
	}
	out := make([]api.Message, 0, len(messages)+1)
	out = append(out, messages[:idx]...)
	out = append(out, cue)
	return append(out, messages[idx:]...)
}

// suppressCompletionCueForRemedy removes an already-inserted cue when trailing
// policy feedback directs the decision, preserving BoundSeq so CommitDecision
// expires the event without marking an undelivered cue delivered.
func suppressCompletionCueForRemedy(messages []api.Message, st *promptLoopTurnState) []api.Message {
	if st != nil && st.decisionCue != nil {
		st.decisionCue.Code = ""
	}
	out := make([]api.Message, 0, len(messages))
	for _, msg := range messages {
		if msg.ID == planCompletionCueMessageID {
			continue
		}
		out = append(out, msg)
	}
	return out
}

func (l *modelTurn) commitCompletionCue(ctx context.Context, st *promptLoopTurnState) error {
	if l == nil || l.Context == nil || l.Context.Deps.CompletionCues == nil || st == nil || st.decisionCue == nil {
		return nil
	}
	binding := *st.decisionCue
	st.decisionCue = nil
	return l.Context.Deps.CompletionCues.CommitDecision(ctx, binding)
}

func (l *PromptLoop) observeBatchCompletionCue(
	sess *api.Session,
	sessionID string,
	st *promptLoopTurnState,
	history []api.Message,
	batchResult toolBatchOutcome,
) {
	if l == nil || l.Context == nil || l.Context.Deps.CompletionCues == nil {
		return
	}
	if sess == nil || sess.IsWorkerChild() {
		return
	}
	intentID := currentUserIntentID(history)
	workflowRunID := ""
	if st != nil {
		workflowRunID = strings.TrimSpace(st.coordinatorFrame.RunContext.RunID)
	}
	if batchResult.planItemCompleted {
		l.Context.Deps.CompletionCues.RecordPlanItemCompleted(sessionID, workflowRunID, intentID)
	}
}
