package promptloop

import (
	"context"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/completioncue"
	"github.com/lycaon/lycaon/internal/coordinator/guard"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/coordinator/surfacecatalog"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolsurface"
	"github.com/lycaon/lycaon/internal/workerprogress"
	"github.com/lycaon/lycaon/pkg/api"
)

type loopExitKind int

const (
	loopExitNone loopExitKind = iota
	loopExitCompleted
	loopExitToolBoundary
	loopExitGracefulCancel
	loopExitAssertRunnable
	loopExitLLMTimeout
	loopExitSecretWithheld
	loopExitOutputTruncated
	loopExitBlockedLoop
	// loopExitReportMissing ends a worker round after its bound of
	// consecutive responses without a tool call.
	loopExitReportMissing
)

type promptLoopTurnState struct {
	citationRepair bool
	turnID         string
	attemptID      string
	history        []api.Message
	// draftSlotID identifies the draft updated by the current model turn.
	draftSlotID       string
	draftSlotAppended bool
	draftSlotOrd      int64
	draftSlotSeq      int64
	// proseFinish is a forced or last-iteration closeout.
	proseFinish                 bool
	damagedEvidenceReported     bool
	agentEnabledNoticeDelivered bool
	coordinatorFrame            inject.CoordinatorTurnFrame
	machine                     inject.Machine
	turnImplState               surface.ImplementSessionState
	turnImplStateLoaded         bool
	limits                      settings.SessionLimits

	turnStreamState
	turnBatchState
	turnCloseoutState
	turnProvenanceState
}

type turnStreamState struct {
	output               modelOutputState
	observePrompt        func(inject.CoordinatorTurnFrame) error
	lastAssistantID      string
	lastAssistantContent string
	// carriedThrough is the last history row a request has carried.
	carriedThrough  string
	turnsRanThisRun int
	// offeredToolNames distinguishes unstamped requests from an empty tool set.
	offeredToolNames      []string
	offeredToolSchemas    map[string]map[string]any
	offeredToolBindings   map[string]string
	coordinatorFrameReady bool
	// reader projects the last request; it is invalid when its host facts
	// could not be established.
	reader prompts.Reader

	// lastProviderID and lastModel track the active route within the turn so
	// mid-turn route/model failovers are reported to the standing ledger.
	lastProviderID string
	lastModel      string

	decisionCue *completioncue.DecisionBinding
}

type turnBatchState struct {
	// carrierRepairs holds when the batch's own text corrects the kept report.
	carrierRepairs bool
	turnTools      []string
	// parked means a wait holds the turn, which goes on later.
	parked               bool
	tasksDispatchedCount int
	// Read-only streaks count consecutive batches that observed without acting.
	readOnlyBatches        int
	readOnlyStreakTools    []string
	surveyStreakNudged     int
	statusCursorNextOffset *int
	statusCursorPaths      []string
	statusCursorGroupDepth int
	turnSurfaceID          string
	turnToolPlan           toolsurface.Plan
	turnWorkerRoster       tools.TurnWorkerRoster
	turnPrograms           *toolreach.ProgramTable
	deliveryCoverage       map[string]string
	// deliveredRequest holds the messages of the last answered request until
	// their deliveries commit.
	deliveredRequest []api.Message
}

type turnCloseoutState struct {
	turnEndedGuidanceReject bool
	// Blocked streaks track repeated and total rejection codes, and the last
	// refused call so a closeout can name it.
	consecutiveBlockedBatches int
	blockedBatchesThisStreak  int
	blockedStreakCodes        map[string]struct{}
	blockedTool               string
	blockedCode               string
	repeatedInvalidRecovery   repeatedInvalidRecoveryTracker
	// toollessResponses counts a worker's consecutive responses without a tool call.
	toollessResponses int
	// closeoutCauseText is the clause the final-turn nudge opened with.
	closeoutCauseText    string
	proseFinishDelivered bool
	closeoutRetry        closeoutRetryState
	eligibility          *promptresult.EligibilityDisposition
}

type turnProvenanceState struct {
	spendSoftStopGranted bool
	// workerProgress tracks durable rounds and the active batch.
	workerProgress *workerprogress.Tracker
	workerJobID    string
	// consumptionTold is the last consumption threshold this run knows the
	// coordinator was told of.
	consumptionTold int64
	// secretStorageOverlays retain raw fields until their approval decision.
	secretStorageOverlays map[string]secretStorageOverlay
	// secretWithheldRetries bounds repeated credential approval requests.
	secretWithheldRetries int
}

func (st *promptLoopTurnState) progress() *workerprogress.Tracker {
	if st == nil {
		return nil
	}
	return st.workerProgress
}

func (st *promptLoopTurnState) workerRunID() string {
	if st == nil {
		return ""
	}
	return st.workerJobID
}

// noteBlockedBatch records a no-op batch and checks both streak limits.
func (st *promptLoopTurnState) noteBlockedBatch(code, tool string) bool {
	if st == nil {
		return false
	}
	st.blockedBatchesThisStreak++
	st.blockedCode, st.blockedTool = code, tool
	if st.blockedStreakCodes == nil {
		st.blockedStreakCodes = map[string]struct{}{}
	}
	if _, seen := st.blockedStreakCodes[code]; seen {
		st.consecutiveBlockedBatches++
	} else {
		st.blockedStreakCodes[code] = struct{}{}
	}
	return st.blockedLoopExhausted()
}

func (st *promptLoopTurnState) clearBlockedStreak() {
	if st == nil {
		return
	}
	st.consecutiveBlockedBatches = 0
	st.blockedBatchesThisStreak = 0
	st.blockedStreakCodes = nil
	st.blockedCode, st.blockedTool = "", ""
}

func (st *promptLoopTurnState) closeoutCauseTextOrEmpty() string {
	if st == nil {
		return ""
	}
	return st.closeoutCauseText
}

// closeoutCause pairs the closeout reason with the refused call a blocked
// streak ended on.
func (st *promptLoopTurnState) closeoutCause(reason TurnCloseoutReason, cancelReason string) TurnCloseoutCause {
	cause := TurnCloseoutCause{Reason: reason, CancelReason: cancelReason}
	if st != nil && reason == TurnCloseoutBlockedLoop {
		cause.BlockedTool, cause.BlockedCode, cause.BlockedCount = st.blockedTool, st.blockedCode, st.blockedBatchesThisStreak
	}
	return cause
}

func (st *promptLoopTurnState) blockedLoopExhausted() bool {
	if st == nil {
		return false
	}
	return st.consecutiveBlockedBatches >= BlockedLoopRejectCap ||
		st.blockedBatchesThisStreak >= BlockedLoopAbsoluteCap
}

func (st *promptLoopTurnState) proseTurn(sess *api.Session, iterIndex, maxIter int) bool {
	return guard.ProseTurn(sess, iterIndex, maxIter, st != nil && st.proseFinish)
}

// batchRejectCode returns the first structured rejection in the batch and the
// tool it refused.
func batchRejectCode(history []api.Message, assistantMessageID string) (code, tool string) {
	assistantMessageID = strings.TrimSpace(assistantMessageID)
	if assistantMessageID == "" {
		return "", ""
	}
	for _, msg := range history {
		if msg.Role != api.MessageRoleTool || msg.ToolResult == nil {
			continue
		}
		if strings.TrimSpace(msg.ToolResult.AssistantMessageID) != assistantMessageID {
			continue
		}
		if len(msg.ToolResult.Codes) > 0 {
			return strings.TrimSpace(msg.ToolResult.Codes[0]), strings.TrimSpace(msg.ToolResult.Tool)
		}
	}
	return "", ""
}

type promptLoopAssistantTurnResult struct {
	continueLoop bool
	breakLoop    bool
	exit         loopExitKind
}

func (l *PromptLoop) processPromptLoopAssistantTurn(
	ctx context.Context,
	sess *api.Session,
	sessionID string,
	in PromptRunInput,
	step, maxIter int,
	surfaceID, userPrompt string,
	st *promptLoopTurnState,
	assistantMsg api.Message,
	completion *modelcall.Completion,
) (promptLoopAssistantTurnResult, error) {
	var out promptLoopAssistantTurnResult
	st.lastAssistantID = assistantMsg.ID
	st.lastAssistantContent = assistantMsg.Content
	st.history = append(st.history, assistantMsg)

	if completion != nil && len(completion.ToolCalls) > 0 && st.proseTurn(sess, step, maxIter) {
		offered := workerProseOfferedTools(sess)
		kept := retainOfferedToolCalls(st.history, assistantMsg.ID, completion.ToolCalls, offered)
		if len(kept) != len(completion.ToolCalls) {
			assistantMsg.ToolCalls = kept
			st.history[len(st.history)-1] = assistantMsg
			completion.ToolCalls = kept
			if l.Projection.Deps.UpdateMessage != nil {
				_ = l.Projection.Deps.UpdateMessage(ctx, sessionID, assistantMsg.ID, assistantMsg)
			}
		}
	}

	if completion != nil && len(completion.ToolCalls) > 0 {
		return l.processPromptLoopToolTurn(ctx, sess, sessionID, in, surfaceID, userPrompt, st, assistantMsg, completion, !sess.IsWorkerChild() && step+1 >= maxIter)
	}

	l.Projection.touchProgress(ctx, st)
	if sess.IsWorkerChild() {
		st.toollessResponses++
		if st.toollessResponses >= l.Nudges.toollessResponseBound() {
			st.turnEndedGuidanceReject = true
			out.breakLoop = true
			out.exit = loopExitReportMissing
			return out, nil
		}
	}
	read, err := l.Closeout.readCloseoutDraft(ctx, sess, surfaceID, st, st.history, assistantMsg)
	if err != nil {
		return out, err
	}
	invokeAllowed := !st.proseTurn(sess, step, maxIter)
	if !sess.IsWorkerChild() && l.Closeout.Deps.CheckReportEligibility != nil {
		st.eligibility = l.Closeout.Deps.CheckReportEligibility(ctx, sess, st.history, surfaceID, st.turnTools)
	}
	var blocked bool
	var refusal *guidance.Refusal
	st.history, refusal, blocked, err = l.Tools.tryRejectNoToolTurn(
		ctx, sess, st.history, st.lastAssistantContent, read.Draft, surfaceID, st.turnTools, sessionID, st.lastAssistantID, st, invokeAllowed, st.output.rejection,
	)
	if err != nil {
		return out, err
	}
	lastTurn := !sess.IsWorkerChild() && step+1 >= maxIter
	if blocked {
		// With no further turn the refusal cannot be answered; the answer still can be.
		if lastTurn {
			// Text the output gate blocked is never the answer.
			if st.output.rejection != nil && refusal == st.output.rejection {
				return l.Closeout.endWithClosing(ctx, sess, sessionID, surfaceID, st)
			}
			return l.Closeout.applyAssembledFinalTurn(ctx, sess, sessionID, surfaceID, st, read.Draft, assistantMsg.Content, refusal)
		}
		if refusal != nil && !sess.IsWorkerChild() && st.noteBlockedBatch(refusal.Code().String(), "") {
			out.breakLoop = true
			out.exit = loopExitBlockedLoop
			return out, nil
		}
		out.continueLoop = true
		return out, nil
	}
	if read.Draft.HasAnswer() && !st.eligibility.IsSideReply() {
		st.closeoutRetry.noFurtherTurn = lastTurn
		return l.Closeout.applyAcceptedCloseoutReport(ctx, sess, sessionID, surfaceID, st, assistantMsg, read)
	}

	if st != nil && !toolreach.FromContext(ctx).Known() {
		ctx = toolreach.WithRequest(ctx, st.requestReach())
	}
	barrierMode := promptresult.CompletionBarrierOrdinary
	if st != nil && st.eligibility.IsSideReply() {
		barrierMode = promptresult.CompletionBarrierSideReply
	}
	committed, err := l.Projection.commitGuardedAssistantTurnWithCheck(ctx, sess, sessionID, st.history, surfaceID, assistantMsg, barrierMode, nil, nil)
	if err != nil {
		return out, err
	}
	st.history[len(st.history)-1] = committed
	st.closeCoordinatorDraftSlot(committed.ID)
	if st.proseTurn(sess, step, maxIter) {
		st.proseFinishDelivered = true
	}
	out.breakLoop = true
	out.exit = loopExitCompleted
	return out, nil
}

func (l *PromptLoop) processPromptLoopToolTurn(
	ctx context.Context,
	sess *api.Session,
	sessionID string,
	in PromptRunInput,
	surfaceID, userPrompt string,
	st *promptLoopTurnState,
	assistantMsg api.Message,
	completion *modelcall.Completion,
	lastTurn bool,
) (promptLoopAssistantTurnResult, error) {
	var out promptLoopAssistantTurnResult
	if st != nil {
		st.toollessResponses = 0
	}
	repairs := l.Closeout.repairsRetained(ctx, sess, surfaceID, assistantMsg.Content)
	if st != nil {
		st.carrierRepairs = repairs
	}
	l.Closeout.retireBeforeEffects(ctx, sessionID, st, completion.ToolCalls)
	if st != nil && st.turnID != "" && st.attemptID != "" && l.Projection.Deps.CheckpointTurn != nil {
		checkpoint := fmt.Sprintf(`{"model_output_id":%q,"assistant_message_id":%q}`, st.output.id, assistantMsg.ID)
		if err := l.Projection.Deps.CheckpointTurn(ctx, st.turnID, st.attemptID, store.TurnPhaseTools, checkpoint); err != nil {
			return out, err
		}
	}
	batchResult, err := l.Batch.executeToolCallsInTurn(
		ctx, sess, sessionID, completion.ToolCalls, in.ToolCtx, st.history, userPrompt, st.lastAssistantID, surfaceID, st,
	)
	st.history = batchResult.history
	if err != nil {
		return out, err
	}
	l.observeBatchCompletionCue(sess, sessionID, st, st.history, batchResult)
	l.Closeout.retireAfterCommands(ctx, sessionID, st, completion.ToolCalls, st.history, assistantMsg.ID)
	out, err = l.endOrContinueAfterBatch(ctx, sess, sessionID, st, assistantMsg, completion, batchResult)
	if repairs {
		return l.settleRepairBesideTools(ctx, sess, sessionID, surfaceID, st, assistantMsg, lastTurn, out, err)
	}
	return out, err
}

// endOrContinueAfterBatch is what a settled batch alone decides about the run.
func (l *PromptLoop) endOrContinueAfterBatch(
	ctx context.Context,
	sess *api.Session,
	sessionID string,
	st *promptLoopTurnState,
	assistantMsg api.Message,
	completion *modelcall.Completion,
	batchResult toolBatchOutcome,
) (promptLoopAssistantTurnResult, error) {
	var out promptLoopAssistantTurnResult
	batchTurnTools := batchResult.turnTools
	taskEnqueuedThisTurn := batchResult.taskEnqueuedThisTurn
	breakToolLoop := batchResult.breakToolLoop
	batchProgress := batchResult.progress
	if batchProgress.Advanced {
		st.clearBlockedStreak()
		st.repeatedInvalidRecovery.reset()
		st.noteBatchLifecycle(judgeBatch(l.Context.Deps.Tools, st.history, assistantMsg.ID))
	} else if batchProgress.Blocked {
		if repeatErr := st.repeatedInvalidRecovery.observeBatch(st.history, assistantMsg.ID, st.turnID, completion.ToolArgsDiagnostics); repeatErr != nil {
			st.closeCoordinatorDraftSlot(assistantMsg.ID)
			return out, repeatErr
		}
		code, tool := batchRejectCode(st.history, assistantMsg.ID)
		if !schemaRejectExemptFromBlockedLoop(code) && st.noteBlockedBatch(code, tool) {
			out.breakLoop = true
			out.exit = loopExitBlockedLoop
			return out, nil
		}
	}
	// Close the slot; the next model turn opens a fresh one.
	st.closeCoordinatorDraftSlot(assistantMsg.ID)
	if sess != nil && sess.IsWorkerChild() && messageview.BatchHasUnsettledOwner(st.history, assistantMsg.ID) {
		return out, ErrOwnerUnsettled
	}
	st.turnTools = append(st.turnTools, batchTurnTools...)
	st.parked = batchResult.parked
	st.tasksDispatchedCount += taskEnqueuedThisTurn
	if breakToolLoop {
		out.breakLoop = true
		out.exit = loopExitToolBoundary
		return out, nil
	}
	var err error
	st.history, err = l.Tools.reloadHistoryAfterToolCompaction(ctx, sessionID, sess, st.history, st)
	if err != nil {
		return out, err
	}
	out.continueLoop = true
	return out, nil
}

func (l *turnCloseout) applyAcceptedCloseoutReport(
	ctx context.Context,
	sess *api.Session,
	sessionID, surfaceID string,
	st *promptLoopTurnState,
	assistantMsg api.Message,
	read guidance.CloseoutRead,
) (promptLoopAssistantTurnResult, error) {
	var out promptLoopAssistantTurnResult
	commitOut, cerr := l.handleAcceptedCloseoutReport(
		ctx, sess, sessionID, surfaceID, st, st.history, assistantMsg, read,
	)
	if cerr != nil {
		return out, cerr
	}
	st.history = commitOut.history
	if commitOut.retry {
		st.turnEndedGuidanceReject = false
		out.continueLoop = true
		return out, nil
	}
	if commitOut.endWithoutAssemble {
		st.turnEndedGuidanceReject = true
		out.continueLoop = false
		out.breakLoop = true
		out.exit = loopExitCompleted
		return out, nil
	}
	if commitOut.exhausted {
		// Exhaustion preserves the pinned report and latest proposed citations.
		emitOut, eerr := l.emitAssembledCloseout(
			ctx, sess, sessionID, surfaceID, commitOut.drafted, st.closeoutRetry.codes, st, st.history,
		)
		if eerr != nil {
			return out, eerr
		}
		if emitOut.committed {
			st.history = emitOut.history
			st.lastAssistantContent = emitOut.assistantMsg.Content
			st.proseFinishDelivered = true
			out.breakLoop = true
			out.exit = loopExitCompleted
			return out, nil
		}
		return l.endWithClosing(ctx, sess, sessionID, surfaceID, st)
	}
	if !commitOut.committed {
		st.turnEndedGuidanceReject = true
		st.closeCoordinatorDraftSlot(st.draftSlotID)
		out.breakLoop = true
		out.exit = loopExitCompleted
		return out, nil
	}
	st.lastAssistantContent = commitOut.assistantMsg.Content
	for i := range st.history {
		if st.history[i].ID == commitOut.assistantMsg.ID {
			st.history[i] = commitOut.assistantMsg
			break
		}
	}
	st.proseFinishDelivered = true
	out.breakLoop = true
	out.exit = loopExitCompleted
	return out, nil
}

func workersIdleForSynthesis(l *promptContext, ctx context.Context, sess *api.Session) bool {
	if l == nil || l.Deps.ImplementSessionState == nil {
		return true
	}
	state := l.Deps.ImplementSessionState(ctx, sess)
	return state.WorkersUnread == nil && state.WorkersInFlight == 0
}

func (l *turnCloseout) maybeNotifyGroundedSynthesisAccepted(
	ctx context.Context,
	sess *api.Session,
	sessionID, surfaceID string,

	workersIdle bool,
) {
	if l == nil || l.Deps.OnGroundedSynthesisAccepted == nil || !workersIdle {
		return
	}
	if surfacecatalog.ExecutionMode(surfaceID) != surfacecatalog.ExecutionModeWrapup {
		return
	}
	if l.Context.Deps.ImplementSessionState != nil {
		state := l.Context.Deps.ImplementSessionState(ctx, sess)
		if len(state.PendingOverlayIDs) > 0 {
			return
		}
	}
	l.Deps.OnGroundedSynthesisAccepted(ctx, sess, sessionID)
}

func (l *PromptLoop) finalizePromptLoopRun(
	ctx context.Context, sess *api.Session, sessionID, profileID, userPrompt string,
	maxIter int, closeoutNudgeSent bool, loopExit loopExitKind, in PromptRunInput, st *promptLoopTurnState,
) (*PromptRunResult, error) {
	if sess.IsWorkerChild() {
		l.Nudges.publishWorkerProgress(ctx, sess, st.workerJobID, st.progress().Current(), true)
	}
	blockedLiveCommandParked := false
	if loopExit == loopExitBlockedLoop && !sess.IsWorkerChild() && l.Control.Deps.ParkBlockedLiveCommands != nil {
		blockedLiveCommandParked = l.Control.Deps.ParkBlockedLiveCommands(ctx, sessionID)
		if blockedLiveCommandParked {
			// The process terminal envelope supplies the current state.
			st.lastAssistantID = ""
			st.lastAssistantContent = ""
			st.turnEndedGuidanceReject = true
		}
	}
	// A refused credential ends without another provider request.
	if !sess.IsWorkerChild() && !blockedLiveCommandParked && !st.proseFinishDelivered && strings.TrimSpace(st.lastAssistantID) != "" &&
		loopExit != loopExitCompleted && loopExit != loopExitToolBoundary &&
		loopExit != loopExitGracefulCancel && loopExit != loopExitSecretWithheld &&
		loopExit != loopExitOutputTruncated {
		reason := TurnCloseoutIterationCap
		switch loopExit {
		case loopExitAssertRunnable:
			reason = TurnCloseoutStopped
		case loopExitLLMTimeout:
			reason = TurnCloseoutLLMTimeout
		case loopExitBlockedLoop:
			reason = TurnCloseoutBlockedLoop
		case loopExitNone, loopExitCompleted, loopExitToolBoundary, loopExitGracefulCancel, loopExitSecretWithheld, loopExitOutputTruncated, loopExitReportMissing:
		}
		closedHistory, aid, content, cerr := l.Closeout.runEarlyTurnCloseout(ctx, sess, sessionID, profileID, userPrompt, st.history, maxIter, reason, "", closeoutNudgeSent, in, st)
		if cerr != nil {
			return nil, cerr
		}
		st.history = closedHistory
		if aid != "" {
			st.lastAssistantID = aid
			st.lastAssistantContent = content
		}
	}

	if err := l.Nudges.maybeWithdrawCoordinatorDraft(ctx, sess, sessionID, st); err != nil {
		return nil, err
	}
	if err := l.Inbox.takePolicyFeedback(ctx, sessionID, st); err != nil {
		return nil, err
	}
	if st.lastAssistantID == "" && !st.turnEndedGuidanceReject && loopExit != loopExitSecretWithheld && loopExit != loopExitOutputTruncated && l.Closeout.canCloseWithoutAnswer(sess) {
		if _, err := l.Closeout.endWithClosing(ctx, sess, sessionID, st.turnSurfaceID, st); err != nil {
			return nil, err
		}
	}
	outcome := promptresult.OutcomeCompleted
	if st.output.truncatedOutcome != nil {
		outcome = promptresult.OutcomeOutputTruncated
	}
	if st.lastAssistantID == "" {
		if !st.turnEndedGuidanceReject && loopExit != loopExitSecretWithheld && loopExit != loopExitOutputTruncated {
			return nil, fmt.Errorf("prompt produced no assistant message")
		}
		return &PromptRunResult{
			TurnTools:            st.turnTools,
			Parked:               st.parked,
			Reach:                st.requestReach(),
			TasksDispatchedCount: st.tasksDispatchedCount,
			Outcome:              outcome,
			OutputTruncated:      st.output.truncatedOutcome,
			Eligibility:          st.eligibility,
		}, nil
	}
	return &PromptRunResult{
		LastAssistantID:      st.lastAssistantID,
		LastOutputID:         st.output.id,
		LastAssistantContent: st.lastAssistantContent,
		TurnTools:            st.turnTools,
		Parked:               st.parked,
		Reach:                st.requestReach(),
		TasksDispatchedCount: st.tasksDispatchedCount,
		Outcome:              outcome,
		OutputTruncated:      st.output.truncatedOutcome,
		Eligibility:          st.eligibility,
	}, nil
}
