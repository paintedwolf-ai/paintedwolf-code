package promptloop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/actionoutcome"
	"github.com/lycaon/lycaon/internal/cost"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providerretry"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/sourceref"
	"github.com/lycaon/lycaon/internal/tokenest"
	"github.com/lycaon/lycaon/internal/trainingcapture"
	"github.com/lycaon/lycaon/pkg/api"
)

// modelTurn prepares and streams one model request: the offered tools, the request, and its usage.

func (l *modelTurn) runAssistantStreamTurn(
	ctx context.Context,
	sessionID string,
	sess *api.Session,
	history []api.Message,
	st *promptLoopTurnState,
	profileID string,

	iterIndex, maxIter int,
	hostTurn bool,
) (api.Message, *modelcall.Completion, error) {
	if st != nil && st.attemptID != "" && l.Projection.Deps.AdmitModelResponse != nil {
		if err := l.Projection.Deps.AdmitModelResponse(ctx, sessionID, st.attemptID); err != nil {
			return api.Message{}, nil, err
		}
	}
	modelIteration := nextModelIteration(st)
	messageID := uuid.NewString()
	if st != nil && coordinatorDraftSlotEligible(sess, profileID) {
		messageID = st.ensureCoordinatorDraftSlot()
	}
	outputID := uuid.NewString()
	ctx, capture := trainingcapture.Begin(ctx, sessionID, messageID, outputID)
	defer capture.Flush(ctx)
	assistantMsg := newProvisionalAssistantMessage(api.Message{
		ID:        messageID,
		CreatedAt: time.Now().UTC(),
	})
	if streamsOnDraftRail(sess) {
		assistantMsg.DraftStatus = api.DraftStatusLive
	}
	if l.Projection.Deps.AppendMessages == nil {
		return api.Message{}, nil, fmt.Errorf("append messages not configured")
	}
	var clearActive sync.Once
	clearStream := func() {
		clearActive.Do(func() {
			if l.Projection.Deps.Streams != nil {
				l.Projection.Deps.Streams.Finish(ctx, sessionID)
			}
		})
	}
	defer clearStream()
	var placeholder struct {
		mu       sync.Mutex
		appended bool
	}
	withdrawFailedDraft := func(cause error) error {
		placeholder.mu.Lock()
		appended := placeholder.appended
		placeholder.mu.Unlock()
		if !appended || !coordinatorDraftSlotEligible(sess, profileID) {
			return cause
		}
		clearStream()
		withdrawErr := l.Nudges.withdrawCoordinatorDraft(
			context.WithoutCancel(ctx), sessionID, st, "",
		)
		return errors.Join(cause, withdrawErr)
	}
	persistPlaceholder := func(writeCtx context.Context) error {
		placeholder.mu.Lock()
		defer placeholder.mu.Unlock()
		if placeholder.appended {
			return nil
		}
		if st != nil && st.draftSlotAppended && st.usesCoordinatorDraftSlot(assistantMsg.ID) {
			assistantMsg.Ord = st.draftSlotOrd
			assistantMsg.Seq = st.draftSlotSeq
			placeholder.appended = true
			return nil
		}
		stamped, err := l.Projection.appendMessage(writeCtx, sessionID, assistantMsg)
		if err != nil {
			if errors.Is(err, store.ErrDuplicateMessageID) && st != nil && st.usesCoordinatorDraftSlot(assistantMsg.ID) {
				assistantMsg.Ord = st.draftSlotOrd
				assistantMsg.Seq = st.draftSlotSeq
				placeholder.appended = true
				st.draftSlotAppended = true
				return nil
			}
			return err
		}
		assistantMsg = stamped
		placeholder.appended = true
		if st != nil && st.usesCoordinatorDraftSlot(assistantMsg.ID) {
			st.draftSlotAppended = true
			st.draftSlotOrd = assistantMsg.Ord
			st.draftSlotSeq = assistantMsg.Seq
		}
		return nil
	}
	completion, tokens, err := l.completeStream(ctx, sess, sessionID, history, profileID, iterIndex, maxIter, hostTurn, st, func(partial *modelcall.Completion) {
		if partial == nil {
			return
		}
		// Deltas stay private until model.output resolves.
		if partial.ComposingTokens > 0 && l.Projection.Deps.Streams != nil {
			l.Projection.Deps.Streams.CacheComposing(sessionID, assistantMsg.ID, partial.ComposingTokens)
		} else if l.Projection.Deps.Streams != nil {
			generating := tokenest.EstimateDefault(partial.Content) + tokenest.EstimateDefault(partial.Reasoning)
			l.Projection.Deps.Streams.CacheLive(sessionID, assistantMsg.ID, "", nil, generating)
		}
		_ = persistPlaceholder(ctx)
	})
	if err != nil {
		if state := incompleteReplyState(err); state != "" && completion != nil && completion.Content != "" {
			writeCtx := context.WithoutCancel(ctx)
			if placeholderErr := persistPlaceholder(writeCtx); placeholderErr != nil {
				return api.Message{}, completion, errors.Join(err, placeholderErr)
			}
			clearStream()
			return api.Message{}, completion, errors.Join(err, l.withdrawIncompleteReply(writeCtx, sessionID, st, assistantMsg, completion, state))
		}
		return api.Message{}, completion, withdrawFailedDraft(err)
	}
	if err := persistPlaceholder(ctx); err != nil {
		return api.Message{}, nil, err
	}
	clearStream()
	promptAssistant, err := l.Projection.settleAssistantStreamTurn(
		ctx, sessionID, st, assistantMsg, completion, tokens, outputID, modelIteration, sess != nil && !sess.IsWorkerChild(),
	)
	if err != nil {
		return api.Message{}, completion, withdrawFailedDraft(err)
	}
	if st != nil && st.observePrompt != nil {
		st.observePrompt(st.coordinatorFrame)
		st.observePrompt = nil
	}
	return promptAssistant, completion, nil
}

func (l *turnProjection) settleAssistantStreamTurn(
	ctx context.Context,
	sessionID string,
	st *promptLoopTurnState,
	assistantMsg api.Message,
	completion *modelcall.Completion,
	tokens []string,
	outputID string,
	iteration int,
	coordinatorSpeaks bool,
) (api.Message, error) {
	assistantMsg.Content = completion.Content
	assistantMsg.SourceContext = sourceref.Mentioned(completion.SourceContext, completion.Content)
	assistantMsg.ModelReasoning = completion.ModelReasoning()
	assistantMsg.ToolCalls = sanitizeToolCallsForExecution(completion.ToolCalls)
	if len(assistantMsg.ToolCalls) == 0 {
		assistantMsg.ToolCalls = []api.ToolCall{}
	}
	completion.ToolCalls = assistantMsg.ToolCalls
	storedAssistant, transientAssistant := l.storageSafeMessage(ctx, assistantMsg)
	wireAssistant := storedAssistant
	canonicalOutputID := ""
	if st != nil && st.attemptID != "" && l.Deps.SettleModelOutput != nil {
		callsJSON, marshalErr := json.Marshal(wireAssistant.ToolCalls)
		if marshalErr != nil {
			return api.Message{}, marshalErr
		}
		reasoningJSON, marshalErr := json.Marshal(wireAssistant.ModelReasoning)
		if marshalErr != nil {
			return api.Message{}, marshalErr
		}
		if l.Deps.CheckpointTurn != nil {
			marker, err := json.Marshal(struct {
				AttemptID string `json:"provider_completed_attempt_id"`
				OutputID  string `json:"provider_completed_output_id"`
			}{st.attemptID, outputID})
			if err != nil {
				return api.Message{}, err
			}
			if err := l.Deps.CheckpointTurn(ctx, st.turnID, st.attemptID, store.TurnPhaseModel, string(marker)); err != nil {
				return api.Message{}, fmt.Errorf("record provider completion: %w", err)
			}
		}
		committed, settleErr := l.Deps.SettleModelOutput(ctx, store.ModelOutput{
			ID: outputID, TurnAttemptID: st.attemptID, SessionID: sessionID,
			Iteration: iteration, MessageID: assistantMsg.ID,
			ProviderID: completion.ProviderID, Model: completion.Model, Scripted: completion.Scripted,
			Content: wireAssistant.Content, ToolCallsJSON: string(callsJSON),
			ReasoningJSON: string(reasoningJSON), FinishReason: completion.FinishReason, CreatedAt: assistantMsg.CreatedAt,
		})
		if settleErr != nil {
			return api.Message{}, settleErr
		}
		st.output.id = committed.ID
		canonicalOutputID = committed.ID
		trainingcapture.Settled(ctx, committed.ID, wireAssistant)
	}
	if l.Deps.UpdateMessage != nil {
		if err := l.Deps.UpdateMessage(ctx, sessionID, assistantMsg.ID, wireAssistant); err != nil {
			if canonicalOutputID == "" {
				return api.Message{}, err
			}
			slog.WarnContext(ctx, "settled model output projection deferred",
				"session_id", sessionID, "message_id", assistantMsg.ID,
				"model_output_id", canonicalOutputID, "error", err)
		} else if canonicalOutputID != "" && l.Deps.MarkModelOutputProjected != nil {
			if err := l.Deps.MarkModelOutputProjected(ctx, canonicalOutputID); err != nil {
				slog.WarnContext(ctx, "model output projection acknowledgement deferred",
					"session_id", sessionID, "model_output_id", canonicalOutputID, "error", err)
			}
		}
	}
	if l.Deps.Streams != nil {
		cacheTokens := tokens
		if transientAssistant != nil || len(wireAssistant.ToolCalls) > 0 {
			cacheTokens = nil
		}
		content := messageview.TranscriptMessage(wireAssistant).Content
		// A coordinator's text is unchecked until accepted, and presentation then
		// rewrites it: replay reads the row instead of these bytes.
		if coordinatorSpeaks {
			content, cacheTokens = "", nil
		}
		l.Deps.Streams.CacheReplay(assistantMsg.ID, content, cacheTokens)
	}
	promptAssistant := transientMessageFromStored(storedAssistant, transientAssistant)
	if transientAssistant != nil && st != nil {
		st.rememberSecretStorageOverlay(storedAssistant, promptAssistant)
	}
	return promptAssistant, nil
}

func (l *turnProjection) seedModelIteration(ctx context.Context, attemptID string, st *promptLoopTurnState) error {
	if st == nil || strings.TrimSpace(attemptID) == "" || l == nil || l.Deps.SettledModelOutputIteration == nil {
		return nil
	}
	settledIteration, err := l.Deps.SettledModelOutputIteration(ctx, attemptID)
	if err != nil {
		return err
	}
	st.output.iteration = settledIteration
	return nil
}

// nextModelIteration allocates the next 1-based model-output iteration for the attempt.
func nextModelIteration(st *promptLoopTurnState) int {
	if st == nil {
		return 1
	}
	st.output.iteration++
	return st.output.iteration
}

func currentModelIteration(st *promptLoopTurnState, iterIndex int) int {
	if st != nil && st.output.iteration > 0 {
		return st.output.iteration
	}
	return iterIndex + 1
}

func withTurnCallIdentity(ctx context.Context, sessionID string, isCoordinatorTurn bool, st *promptLoopTurnState) (context.Context, string, observability.CallRole, string, string) {
	llmCallID := uuid.NewString()
	callRole := observability.CallRoleCoordinator
	if !isCoordinatorTurn {
		callRole = observability.CallRoleWorker
	}
	turnID, attemptID := "", ""
	if st != nil {
		turnID, attemptID = st.turnID, st.attemptID
	}
	ctx = observability.WithCallIdentity(ctx, observability.CallIdentity{
		SessionID: sessionID,
		TurnID:    turnID,
		AttemptID: attemptID,
		CallID:    llmCallID,
		Role:      callRole,
		Purpose:   "model_turn",
	})
	return ctx, llmCallID, callRole, turnID, attemptID
}

func (l *modelTurn) completeStream(
	ctx context.Context,
	sess *api.Session,
	sessionID string,
	history []api.Message,
	profileID string,

	iterIndex, maxIter int,
	hostTurn bool,
	st *promptLoopTurnState,
	onProgress func(*modelcall.Completion),
) (_ *modelcall.Completion, _ []string, err error) {
	return l.completeStreamWithOverflowRetry(
		ctx, sess, sessionID, history, profileID, iterIndex, maxIter, hostTurn, st, onProgress, false,
	)
}

func (l *modelTurn) withPrepStallObserver(ctx context.Context, prepLease *activityLease, sessionID, turnID, attemptID, llmCallID string) context.Context {
	logBaseCtx := context.WithoutCancel(ctx)
	prepBaseCtx := observability.WithPrepStateObserver(ctx, func(st observability.PrepProgressState) {
		prepLease.reportLocalPhase(st.MonitorID, st.StateSeq, mapPrepPhaseToLocalPhase(st.Phase), st.Stalled)
	})
	prepBaseCtx = observability.WithPrepStallObserver(prepBaseCtx, func(snap observability.PrepStallSnapshot) {
		prepLease.reportLocalPhase(snap.MonitorID, snap.StateSeq, mapPrepPhaseToLocalPhase(snap.Phase), true)
		slog.WarnContext(logBaseCtx, "local preparation stalled",
			"session_id", sessionID, "turn_id", turnID, "attempt_id", attemptID, "call_id", llmCallID,
			"phase", snap.Phase, "owner_job_seq", snap.OwnerJobSeq, "owner_call_id", snap.OwnerCallID,
			"owner_role", snap.OwnerRole, "no_progress_ms", snap.NoProgressFor.Milliseconds(), "cancelable", snap.Cancel != nil)
	})
	if l.Deps.OnPrepStall != nil {
		prepBaseCtx = observability.WithPrepStallObserver(prepBaseCtx, l.Deps.OnPrepStall)
	}
	return prepBaseCtx
}

func contextCauseOrErr(ctx context.Context) error {
	if cause := context.Cause(ctx); cause != nil {
		return cause
	}
	return ctx.Err()
}

func (l *modelTurn) recordTurnToolReach(ctx context.Context, sessionID, profileID string, st *promptLoopTurnState, turn coordinatorTurnRequest) {
	if st == nil {
		return
	}
	st.turnToolPlan = turn.ToolPlan
	resolve := l.Tools.Deps.ProgramReach
	if resolve == nil {
		return
	}
	reachCtx := ctx
	if strings.TrimSpace(sessionID) != "" {
		reachCtx = sandbox.WithSessionID(ctx, sessionID)
	}
	st.turnPrograms = resolve(reachCtx, profileID, turn.SurfaceID)
}

func (l *modelTurn) prepareTurnWithMonitor(
	ctx, prepBaseCtx context.Context,
	prepLease *activityLease,
	sess *api.Session,
	sessionID, turnID, attemptID, llmCallID string,
	callRole observability.CallRole,
	history []api.Message,
	profileID string,
	iterIndex, maxIter int,
	hostTurn bool,
	st *promptLoopTurnState,
) (coordinatorTurnRequest, error) {
	preparationStarted := time.Now()
	prepCtx, prepMon := observability.BeginPrepProgressMonitorWithClock(prepBaseCtx, "turn_preparation", l.Deps.PrepClock)
	prepLease.advanceMonitor(prepMon.ID(), api.ActivityLocalPhaseTurnPreparation)
	prepCtx, prepSpan := observability.BeginBlockingPhase(prepCtx, "turn_preparation", nil)
	prepSpan.MarkInfoTerminal()
	turn, err := l.buildTurnRequest(prepCtx, sess, sessionID, history, profileID, iterIndex, maxIter, hostTurn, st)
	prepMon.Stop()
	if prepCtx.Err() != nil {
		err = contextCauseOrErr(prepCtx)
	}
	prepSpan.End(err)
	_, prepStalled := observability.AsLocalPreparationStalled(err)
	slog.InfoContext(ctx, "model request preparation", "call_id", llmCallID, "session_id", sessionID, "turn_id", turnID, "attempt_id", attemptID, "role", string(callRole), "duration_ms", time.Since(preparationStarted).Milliseconds(), "failed", err != nil, "local_preparation_stalled", prepStalled)
	return turn, err
}

func (l *modelTurn) completeStreamWithOverflowRetry(
	ctx context.Context,
	sess *api.Session,
	sessionID string,
	history []api.Message,
	profileID string,

	iterIndex, maxIter int,
	hostTurn bool,
	st *promptLoopTurnState,
	onProgress func(*modelcall.Completion),
	overflowRecovered bool,
) (_ *modelcall.Completion, _ []string, err error) {
	// Secret overlays live for one outbound decision.
	if st.hasSecretStorageOverlays() {
		defer st.clearSecretStorageOverlays()
	}
	client := l.sessionRoutingClient(sess)
	isCoordinatorTurn := strings.TrimSpace(sess.ParentSessionID) == ""
	ctx, llmCallID, callRole, turnID, attemptID := withTurnCallIdentity(ctx, sessionID, isCoordinatorTurn, st)
	prepLease := &activityLease{}
	if isCoordinatorTurn {
		prepLease = l.Projection.beginActivity(ctx, sess, sessionID, api.ActivityKindPreparingContext, "", "")
	}
	finishPreparing := prepLease.finish
	defer finishPreparing()
	prepBaseCtx := l.withPrepStallObserver(ctx, prepLease, sessionID, turnID, attemptID, llmCallID)
	turn, err := l.prepareTurnWithMonitor(ctx, prepBaseCtx, prepLease, sess, sessionID, turnID, attemptID, llmCallID, callRole, history, profileID, iterIndex, maxIter, hostTurn, st)
	if err != nil {
		if !overflowRecovered {
			if tooSmall, ok := failure.AsProviderContextTooSmall(err); ok && tooSmall != nil {
				finishPreparing()
				history = l.recoverFromContextOverflow(ctx, sess, sessionID, history, st, "", tooSmall.ProviderID, tooSmall.Model, 0, tooSmall)
				return l.completeStreamWithOverflowRetry(
					ctx, sess, sessionID, history, profileID, iterIndex, maxIter, hostTurn, st, onProgress, true,
				)
			}
		}
		return nil, nil, err
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, nil, context.Cause(ctx)
	}
	l.recordTurnToolReach(ctx, sessionID, profileID, st, turn)
	req, surfaceID, transcriptEstimate := turn.Req, turn.SurfaceID, turn.TranscriptEstimate
	// One id joins usage and completion records.
	req.Debug.CallID = llmCallID
	callProvider, callModel := l.resolveUsageMeta(sess, &modelcall.Completion{}) //nolint:contextcheck // pure registry lookup
	defer beginTurnCallLedger(ctx, l.Deps.Cost, sess, llmCallID, callProvider, callModel)()
	proseFinish := st.proseTurn(sess, iterIndex, maxIter)
	progressIterIndex := currentModelIteration(st, iterIndex) - 1
	loopProgress := func() *api.CoordinatorLoopProgress {
		return coordinatorLLMLoopProgress(profileID, surfaceID, l.Context.coordinatorSurfaceActivityLabel(surfaceID), hostTurn, progressIterIndex, maxIter, proseFinish)
	}
	// Measure the coordinator's outbound gate separately from local assembly
	// and stop the local no-progress monitor as soon as transport dispatch begins.
	gateCtx, gateMon := observability.BeginPrepProgressMonitorWithClock(prepBaseCtx, "outbound_gate", l.Deps.PrepClock)
	prepLease.advanceMonitor(gateMon.ID(), api.ActivityLocalPhaseOutboundGate)
	defer gateMon.Stop()
	var dispatched atomic.Bool
	finishGateAndPreparing := func() {
		dispatched.Store(true)
		gateMon.Stop()
		finishPreparing()
	}
	ctx = attachStreamObservers(gateCtx, l, sess, sessionID, llmCallID, callProvider, callModel, isCoordinatorTurn, finishGateAndPreparing, loopProgress)
	callFailed := l.streamCallFailedFunc(ctx, sess, sessionID, llmCallID, callProvider, callModel, isCoordinatorTurn, loopProgress)
	suppressCallFailed := false
	// Publish one terminal event even after cancellation.
	defer func() {
		if err != nil && !suppressCallFailed {
			callFailed()
		}
	}()

	req.EmptyResponseRecovery = l.emptyResponseRecovery(sess, req, st)
	req = trainingcapture.Prepare(ctx, req, l.trainingCapturePolicy(ctx, sess, turnReader(st)))
	req, sourceRequest := modelcall.CaptureSourceRequest(req)
	if st != nil {
		st.output.recoveryAdmitted = false
	}
	if gateCtx.Err() != nil {
		suppressCallFailed = true
		return nil, nil, context.Cause(gateCtx)
	}
	collected, collectErr := l.collectPromptStream(ctx, sess, client, req, onProgress, llmCallID, callProvider, callModel)
	gateMon.Stop()
	if !dispatched.Load() && gateCtx.Err() != nil {
		suppressCallFailed = true
		return nil, nil, contextCauseOrErr(gateCtx)
	}
	callProvider, callModel = collected.providerID, collected.model
	trainingcapture.Observe(ctx, collected.completion, collectErr != nil, callProvider, callModel)
	if collectErr != nil {
		if !overflowRecovered {
			if tooSmall, ok := failure.AsProviderContextTooSmall(collectErr); ok && tooSmall != nil {
				suppressCallFailed = true
				history = l.recoverFromContextOverflow(ctx, sess, sessionID, history, st, surfaceID, callProvider, callModel, transcriptEstimate, tooSmall)
				return l.completeStreamWithOverflowRetry(
					ctx, sess, sessionID, history, profileID, iterIndex, maxIter, hostTurn, st, onProgress, true,
				)
			}
		}
		recovered, rerr := handleStreamCollectError(ctx, l, req, collected, collectErr, func() (*modelcall.Completion, error) {
			return l.recoverRejectedResponse(ctx, sess, st, req, sourceRequest, collected.completion, collectErr, maxIter-iterIndex-1)
		}, callFailed)
		return recovered, nil, rerr
	}
	completion, tokens := collected.completion, collected.tokens
	providerID, model := collected.providerID, collected.model
	// What the provider delivered, before the tool-call contract rewrites it.
	delivered := completion
	if truncErr := truncatedCompletionFault(ctx, l, sess, llmCallID, req, providerID, model, completion); truncErr != nil {
		return completion, nil, truncErr
	}

	response, err := llm.ClassifyToolResponse(l.providerProfile(providerID), req, st.deferredToolNames(), completion, providerID, model)
	if err != nil {
		l.recordAbandonedTurnUsage(ctx, sess, llmCallID, providerID, model, req, delivered)
		return nil, nil, err
	}
	completion = response.Completion
	completion.SourceContext = sourceRequest.ForCompletion(completion)
	if st != nil {
		st.output.sourceContext = completion.SourceContext
	}

	if err := l.recordUsage(ctx, sess, llmCallID, providerID, model, req, completion); err != nil {
		slog.WarnContext(ctx, "record llm call usage", "call_id", llmCallID, "error", err)
	}
	if stop, gateErr := l.checkModelOutput(ctx, sess, st, req, response, llmCallID, sessionID); stop {
		return nil, nil, gateErr
	}
	if input := completion.ContextInputTokens(); l.Deps.RecordCompactionTokenObservation != nil && input > 0 {
		l.Deps.RecordCompactionTokenObservation(sessionID, callProvider, callModel, input, transcriptEstimate)
	}
	if proseFinish {
		kept := retainOfferedToolCalls(nil, "", completion.ToolCalls, workerProseOfferedTools(sess))
		if len(kept) == 0 && len(completion.ToolCalls) > 0 && strings.TrimSpace(completion.Content) == "" && allBookkeepingToolCalls(completion.ToolCalls) {
			if retryComp, retryTokens, ok := l.retryProseFinishAfterBookkeeping(ctx, sess, client, req, onProgress, llmCallID, providerID, model); ok {
				retryComp.SourceContext = sourceRequest.ForCompletion(retryComp)
				if st != nil {
					st.output.sourceContext = retryComp.SourceContext
				}
				completion = retryComp
				tokens = retryTokens
			}
		}
		// Calls the final turn will not run are the model's miss, not a silent provider.
		if len(kept) == 0 && len(completion.ToolCalls) > 0 && strings.TrimSpace(completion.Content) == "" {
			return nil, nil, &ProseTurnToolCallError{ProviderID: providerID, Model: model, Tools: proseTurnToolNames(completion.ToolCalls), CloseoutReason: st.closeoutCauseTextOrEmpty()}
		}
		completion.ToolCalls = kept
	}
	// Empty completions fail before the terminal event.
	if !modelcall.CompletionHasPayload(completion) {
		return completion, nil, emptyOrTruncatedCompletionError(ctx, l, req, providerID, model, completion)
	}
	if isCoordinatorTurn {
		l.publishLLMCallOK(ctx, sess, sessionID, llmCallID, providerID, model, completion.Usage,
			coordinatorLLMLoopProgress(profileID, surfaceID, l.Context.coordinatorSurfaceActivityLabel(surfaceID), hostTurn, progressIterIndex, maxIter, proseFinish))
	}
	completion.ProviderID = providerID
	completion.Model = model
	return completion, tokens, nil
}

func (l *modelTurn) checkModelOutput(ctx context.Context, sess *api.Session, st *promptLoopTurnState, req modelcall.CompletionRequest, response *llm.ToolResponse, llmCallID, sessionID string) (bool, error) {
	outputGateStarted := time.Now()
	reject, blocked := l.Closeout.evaluateContentAnchor(contentOutputReach(ctx, st, req), sess, oar.AnchorContentOutput, oar.ContentObservation{Segments: oarModelOutputSegments(response.Completion.Content), TextAction: response.TextAction}, "", nil)
	slog.InfoContext(ctx, "model output gate", "call_id", llmCallID, "session_id", sessionID, "duration_ms", time.Since(outputGateStarted).Milliseconds(), "blocked", blocked, "selected_text_protocol", req.ToolProtocol, "text_action_tools", response.TextAction.Tools)
	if st != nil {
		st.output.rejection = nil
		if !blocked {
			st.output.recovery.Accepted()
		}
	}
	if blocked {
		if st == nil || len(response.TextAction.Tools) == 0 || reject == nil || reject.Code() != "TOOL_ACTION_IN_TEXT" {
			return true, reject
		}
		st.output.rejection = reject
		st.output.recoveryAdmitted = true
	}
	return false, nil
}

func (l *modelTurn) streamCallFailedFunc(
	ctx context.Context, sess *api.Session, sessionID, llmCallID, callProvider, callModel string,
	isCoordinatorTurn bool, loopProgress func() *api.CoordinatorLoopProgress,
) func() {
	return func() {
		if isCoordinatorTurn {
			l.publishLLMCallError(ctx, sess, sessionID, llmCallID, callProvider, callModel, loopProgress())
		}
	}
}

func beginTurnCallLedger(ctx context.Context, costDep any, sess *api.Session, llmCallID, callProvider, callModel string) func() {
	ledger, ok := costDep.(cost.CallLedger)
	if !ok {
		return func() {}
	}
	if beginErr := ledger.BeginCall(ctx, cost.UsageEvent{
		ID: llmCallID, SessionID: sess.ID, ParentSessionID: strings.TrimSpace(sess.ParentSessionID),
		ProjectID: sess.ProjectID, ProviderID: callProvider, Model: callModel,
		Caller: promptLoopUsageCaller(sess), StartedAt: time.Now().UTC(),
	}); beginErr != nil {
		slog.WarnContext(ctx, "open llm call receipt", "call_id", llmCallID, "error", beginErr)
		return func() {}
	}
	return func() {
		if unknownErr := ledger.MarkCallUnknown(context.WithoutCancel(ctx), llmCallID); unknownErr != nil {
			slog.WarnContext(context.WithoutCancel(ctx), "mark interrupted llm call unknown", "call_id", llmCallID, "error", unknownErr)
		}
	}
}

func attachStreamObservers(
	ctx context.Context,
	l *modelTurn,
	sess *api.Session,
	sessionID, llmCallID, callProvider, callModel string,
	isCoordinatorTurn bool,
	finishPreparing func(),
	loopProgress func() *api.CoordinatorLoopProgress,
) context.Context {
	ctx = llm.WithDispatchObserver(ctx, func() {
		if isCoordinatorTurn {
			actionoutcome.Dispatch(ctx)
		}
		finishPreparing()
		if l.Projection.Deps.Events == nil || !isCoordinatorTurn {
			return
		}
		l.Projection.Deps.Events.PublishLLM(ctx, sessionProjectKey(sess), sessionID, api.LLMCallEvent{
			CallID:          llmCallID,
			Provider:        callProvider,
			Model:           callModel,
			Status:          api.LLMCallStatusActive,
			CoordinatorLoop: loopProgress(),
		})
	})
	return providerretry.WithRetryObserver(ctx, func(a providerretry.RetryAttempt) {
		if l.Projection.Deps.Events == nil || !isCoordinatorTurn {
			return
		}
		l.Projection.Deps.Events.PublishLLM(ctx, sessionProjectKey(sess), sessionID, api.LLMCallEvent{
			CallID:          llmCallID,
			Provider:        callProvider,
			Model:           callModel,
			Status:          api.LLMCallStatusActive,
			Attempt:         a.Attempt,
			MaxAttempts:     a.MaxAttempts,
			RetryWaitMs:     a.Wait.Milliseconds(),
			RetryReason:     api.LLMRetryReason(a.Reason),
			SilenceMs:       a.Silence.Milliseconds(),
			CoordinatorLoop: loopProgress(),
		})
	})
}

type promptStreamCollection struct {
	completion *modelcall.Completion
	tokens     []string
	providerID string
	model      string
}

func (l *modelTurn) collectPromptStream(
	ctx context.Context,
	sess *api.Session,
	client modelcall.LLMClient,
	req modelcall.CompletionRequest,
	onProgress func(*modelcall.Completion),
	callID, initialProvider, initialModel string,
) (promptStreamCollection, error) {
	result := promptStreamCollection{providerID: initialProvider, model: initialModel}
	streamCtx := ctx
	var stall time.Duration
	// The turn budget starts at send; pending approval time is excluded.
	var budget *llm.CallBudget
	if l.Context.Deps.Limits != nil {
		lim := l.Context.Deps.Limits(ctx, sess)
		budget = llm.NewCallBudget(lim.LLMTurnTimeout())
		streamCtx = llm.WithCallBudget(ctx, budget)
		stall = lim.LLMStreamStallTimeout()
	}
	streamCtx, cancelStall := context.WithCancelCause(streamCtx)
	defer cancelStall(nil)

	ch, err := client.Stream(streamCtx, req)
	if ctx.Err() != nil {
		err = context.Cause(ctx)
	}
	if err != nil {
		l.voidCostReceipt(context.WithoutCancel(ctx), callID)
		return result, err
	}
	ch = modelcall.GuardStreamStall(streamCtx, ch, stall, func() { cancelStall(modelcall.ErrStreamStall) })
	if onProgress != nil {
		result.completion, result.tokens, err = modelcall.CollectStreamWithProgress(ch, onProgress)
	} else {
		result.completion, result.tokens, err = modelcall.CollectStream(ch)
	}
	result.providerID, result.model = l.resolveUsageMeta(sess, result.completion) //nolint:contextcheck // pure lookup
	if ctx.Err() != nil {
		l.recordAbandonedTurnUsage(ctx, sess, callID, result.providerID, result.model, req, result.completion)
		return result, context.Cause(ctx)
	}
	// Stall and budget cancellation can return an error or end the stream.
	if timeout := turnTimeoutCause(streamCtx, budget); timeout != nil {
		l.recordAbandonedTurnUsage(ctx, sess, callID, result.providerID, result.model, req, result.completion)
		return result, fmt.Errorf("%w: %w", ErrLLMTurnTimeout, timeout)
	}
	if err != nil {
		l.recordAbandonedTurnUsage(ctx, sess, callID, result.providerID, result.model, req, result.completion)
		return result, err
	}
	return result, nil
}

// turnTimeoutCause reports why a turn ran out of time, or nil if it did not.
func turnTimeoutCause(streamCtx context.Context, budget *llm.CallBudget) error {
	if cause := context.Cause(streamCtx); errors.Is(cause, modelcall.ErrStreamStall) {
		return cause
	}
	if budget.Expired() {
		return llm.ErrCallBudgetExceeded
	}
	return nil
}
