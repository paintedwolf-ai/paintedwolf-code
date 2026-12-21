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
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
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
	var areas projectroot.SessionAreas
	if l.Deps.SessionAreasFor != nil {
		areas = l.Deps.SessionAreasFor(ctx, sessionID)
	}
	promptAssistant, err := l.Projection.settleAssistantStreamTurn(
		ctx, sessionID, st, assistantMsg, completion, tokens, outputID, modelIteration, sess != nil && !sess.IsWorkerChild(), areas,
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
	areas projectroot.SessionAreas,
) (api.Message, error) {
	assistantMsg.Content = completion.Content
	assistantMsg.SourceContext = sourceref.MentionedWithAreas(completion.SourceContext, completion.Content, areas)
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
			WorkerClaims: st.coordinatorFrame.WorkerClaims, WorkerNotices: st.coordinatorFrame.WorkerNotices, WorkerResults: st.coordinatorFrame.ObservedWorkerResults, ResumeLease: actionoutcome.CurrentLeaseID(ctx),
			ID: outputID, TurnAttemptID: st.attemptID, SessionID: sessionID,
			Iteration: iteration, MessageID: assistantMsg.ID,
			ProviderID: completion.ProviderID, Model: completion.Model, Scripted: completion.Scripted,
			Content: wireAssistant.Content, ToolCallsJSON: string(callsJSON),
			ReasoningJSON: string(reasoningJSON), FinishReason: completion.FinishReason, CreatedAt: assistantMsg.CreatedAt,
		})
		if settleErr != nil {
			return api.Message{}, settleErr
		}
		st.coordinatorFrame.ObservedWorkerResults = committed.WorkerResults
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

func withTurnCallIdentity(ctx context.Context, sessionID string, callRole observability.CallRole, st *promptLoopTurnState) (context.Context, string) {
	llmCallID := uuid.NewString()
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
	})
	return ctx, llmCallID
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

// withPrepStateObserver projects the preparation monitor's phase and stall
// state onto the turn's preparing-context lease.
func withPrepStateObserver(ctx context.Context, prepLease *activityLease) context.Context {
	return observability.WithPrepStateObserver(ctx, func(st observability.PrepProgressState) {
		prepLease.reportLocalPhase(st.MonitorID, st.StateSeq, st.Phase.Local(), st.Stalled)
	})
}

func contextCauseOrErr(ctx context.Context) error {
	if cause := context.Cause(ctx); cause != nil {
		return cause
	}
	return ctx.Err()
}

func (l *modelTurn) prepareTurnWithMonitor(
	prepBaseCtx context.Context,
	prepLease *activityLease,
	sess *api.Session,
	sessionID string,
	history []api.Message,
	profileID string,
	iterIndex, maxIter int,
	hostTurn bool,
	st *promptLoopTurnState,
) (coordinatorTurnRequest, error) {
	prepCtx, prepMon := observability.BeginPrepProgressMonitorWithClock(prepBaseCtx, observability.PhaseTurnPreparation, l.Deps.PrepClock)
	prepLease.advanceMonitor(prepMon.ID(), api.ActivityLocalPhaseTurnPreparation)
	prepCtx, prepSpan := observability.BeginBlockingPhase(prepCtx, observability.PhaseTurnPreparation, observability.PhaseOwner{}, nil)
	prepSpan.MarkInfoTerminal()
	turn, err := l.buildTurnRequest(prepCtx, sess, sessionID, history, profileID, iterIndex, maxIter, hostTurn, st)
	prepMon.Stop()
	if prepCtx.Err() != nil {
		err = contextCauseOrErr(prepCtx)
	}
	prepSpan.End(err)
	return turn, err
}

func (l *modelTurn) prepareStreamRequestForDispatch(
	ctx context.Context,
	sess *api.Session,
	sessionID string,
	req modelcall.CompletionRequest,
	st *promptLoopTurnState,
) (modelcall.CompletionRequest, *modelcall.SourceRequestCapture) {
	req.EmptyResponseRecovery = l.emptyResponseRecovery(sess, req, st)
	req = trainingcapture.Prepare(ctx, req, l.trainingCapturePolicy(ctx, sess, turnReader(st)))
	req, sourceRequest := modelcall.CaptureSourceRequest(req)
	if l.Deps.SessionAreasFor != nil {
		areasFor := projectroot.MemoizeSessionAreas(func(id string) projectroot.SessionAreas {
			return l.Deps.SessionAreasFor(ctx, id)
		})
		sourceRequest.WithSessionAreas(areasFor(sessionID), areasFor)
	}
	if st != nil {
		st.output.recoveryAdmitted = false
		if lease := actionoutcome.CurrentLeaseID(ctx); lease != "" && st.observePrompt != nil && l.Context.Deps.BatchSnapshot != nil {
			st.coordinatorFrame.BatchWakeCount, st.coordinatorFrame.WorkerClaims = l.Context.Deps.BatchSnapshot(sessionID, lease)
		}
	}
	return req, sourceRequest
}

func (l *modelTurn) recordStreamObservations(
	ctx context.Context,
	sessionID, callProvider, callModel string,
	transcriptEstimate int,
	req modelcall.CompletionRequest,
	completion *modelcall.Completion,
	st *promptLoopTurnState,
) {
	if input := completion.ContextInputTokens(); l.Deps.RecordCompactionTokenObservation != nil && input > 0 {
		l.Deps.RecordCompactionTokenObservation(sessionID, callProvider, callModel, input, transcriptEstimate)
	}
	if st != nil {
		st.coordinatorFrame.WorkerNotices = workercompletion.CurrentWorkerNotices(req.Messages)
		if st.observePrompt != nil && actionoutcome.CurrentLeaseID(ctx) != "" {
			st.coordinatorFrame.ObservedWorkerResults = workercompletion.CompleteActionableResults(req.Messages)
		}
	}
}

func resetCoordinatorFrameObservations(st *promptLoopTurnState) {
	if st == nil {
		return
	}
	st.coordinatorFrame.ObservedWorkerResults = nil
	st.coordinatorFrame.WorkerNotices = nil
	st.coordinatorFrame.BatchWakeCount = 0
	st.coordinatorFrame.WorkerClaims = nil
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
	resetCoordinatorFrameObservations(st)
	// Secret overlays live for one outbound decision.
	if st.hasSecretStorageOverlays() {
		defer st.clearSecretStorageOverlays()
	}
	client := l.sessionRoutingClient(sess)
	callRole := observability.SessionCallRole(sess.ParentSessionID)
	isCoordinatorTurn := callRole == observability.CallRoleCoordinator
	ctx, llmCallID := withTurnCallIdentity(ctx, sessionID, callRole, st)
	prepLease := &activityLease{}
	if isCoordinatorTurn {
		prepLease = l.Projection.beginActivity(ctx, sess, sessionID, api.ActivityKindPreparingContext, "", "")
	}
	finishPreparing := prepLease.finish
	defer finishPreparing()
	callProvider, callModel := l.resolveAndTrackTurnRoute(ctx, sess, st)
	prepBaseCtx := withPrepStateObserver(ctx, prepLease)
	turn, err := l.prepareTurnWithMonitor(prepBaseCtx, prepLease, sess, sessionID, history, profileID, iterIndex, maxIter, hostTurn, st)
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
	l.bindTurnRequest(ctx, sessionID, profileID, st, turn)
	req, surfaceID, transcriptEstimate := turn.Req, turn.SurfaceID, turn.TranscriptEstimate
	// One id joins usage and completion records.
	req.Debug.CallID = llmCallID
	closeReceipt, receiptErr := beginTurnCallLedger(ctx, l.Deps.Cost, sess, llmCallID, callProvider, callModel)
	if receiptErr != nil {
		return nil, nil, receiptErr
	}
	defer closeReceipt()
	proseFinish := st.proseTurn(sess, iterIndex, maxIter)
	progressIterIndex := currentModelIteration(st, iterIndex) - 1
	loopProgress := func() *api.CoordinatorLoopProgress {
		return coordinatorLLMLoopProgress(profileID, surfaceID, l.Context.coordinatorSurfaceActivityLabel(surfaceID), hostTurn, progressIterIndex, maxIter, proseFinish)
	}
	// Measure the coordinator's outbound gate separately from local assembly
	// and stop the local no-progress monitor as soon as transport dispatch begins.
	gateCtx, gateMon := observability.BeginPrepProgressMonitorWithClock(prepBaseCtx, observability.PhaseOutboundGate, l.Deps.PrepClock)
	prepLease.advanceMonitor(gateMon.ID(), api.ActivityLocalPhaseOutboundGate)
	defer gateMon.Stop()
	var dispatched atomic.Bool
	finishGateAndPreparing := func() {
		dispatched.Store(true)
		gateMon.Stop()
		finishPreparing()
	}
	callStartedAt := time.Now().UTC()
	ctx = attachStreamObservers(providerretry.WithDeliveryBudget(gateCtx), l, sess, sessionID, llmCallID, callProvider, callModel, callStartedAt, isCoordinatorTurn, finishGateAndPreparing, loopProgress)
	var terminalErr error
	callFailed := l.streamCallFailedFunc(ctx, sess, sessionID, llmCallID, callProvider, callModel, callStartedAt, isCoordinatorTurn, loopProgress, func() error {
		if terminalErr != nil {
			return terminalErr
		}
		return err
	})
	suppressCallFailed := false
	// Publish one terminal event even after cancellation.
	defer func() {
		if err != nil && !suppressCallFailed {
			callFailed()
		}
	}()

	req, sourceRequest := l.prepareStreamRequestForDispatch(ctx, sess, sessionID, req, st)
	if gateCtx.Err() != nil {
		suppressCallFailed = true
		return nil, nil, context.Cause(gateCtx)
	}
	initialProvider, initialModel := callProvider, callModel
	collected, collectErr := l.collectPromptStream(ctx, sess, client, req, onProgress, llmCallID, callProvider, callModel)
	gateMon.Stop()
	if !dispatched.Load() && gateCtx.Err() != nil {
		suppressCallFailed = true
		return nil, nil, contextCauseOrErr(gateCtx)
	}
	callProvider, callModel = collected.providerID, collected.model
	l.observeStreamRouteFailover(ctx, sess, st, initialProvider, initialModel, callProvider, callModel)
	trainingcapture.Observe(ctx, collected.completion, collectErr != nil, callProvider, callModel)
	if collectErr != nil {
		terminalErr = collectErr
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
	l.recordStreamObservations(ctx, sessionID, callProvider, callModel, transcriptEstimate, req, completion, st)
	if proseFinish {
		completion, tokens, err = l.finalizeProseFinishCompletion(
			ctx, sess, st, client, req, sourceRequest, onProgress, llmCallID, providerID, model, completion, tokens,
		)
		if err != nil {
			return nil, nil, err
		}
	}
	// Empty completions fail before the terminal event.
	if !modelcall.CompletionHasPayload(completion) {
		return completion, nil, emptyOrTruncatedCompletionError(ctx, l, req, providerID, model, completion)
	}
	if isCoordinatorTurn {
		writes := providerretry.RequestDeliveryBudget(ctx, nil).Writes()
		l.publishLLMCallOK(ctx, sess, sessionID, llmCallID, providerID, model, callStartedAt, writes, completion.Usage,
			coordinatorLLMLoopProgress(profileID, surfaceID, l.Context.coordinatorSurfaceActivityLabel(surfaceID), hostTurn, progressIterIndex, maxIter, proseFinish))
	}
	completion.ProviderID = providerID
	completion.Model = model
	return completion, tokens, nil
}

func (l *modelTurn) resolveAndTrackTurnRoute(ctx context.Context, sess *api.Session, st *promptLoopTurnState) (string, string) {
	callProvider, callModel := l.resolveUsageMeta(sess, &modelcall.Completion{}) //nolint:contextcheck // pure registry lookup
	if callProvider == "" && callModel == "" && sess != nil {
		callProvider, callModel = strings.TrimSpace(sess.ProviderID), strings.TrimSpace(sess.Model)
	}
	if st != nil && (st.lastProviderID != "" || st.lastModel != "") &&
		(callProvider != "" || callModel != "") &&
		(callProvider != st.lastProviderID || callModel != st.lastModel) {
		if l.Context != nil && l.Context.Deps.OnModelFailover != nil {
			l.Context.Deps.OnModelFailover(ctx, sess, st.lastProviderID, st.lastModel, callProvider, callModel)
		}
		st.lastProviderID, st.lastModel = callProvider, callModel
	}
	return callProvider, callModel
}

func (l *modelTurn) observeStreamRouteFailover(
	ctx context.Context,
	sess *api.Session,
	st *promptLoopTurnState,
	initialProvider, initialModel, actualProvider, actualModel string,
) {
	if (initialProvider != "" || initialModel != "") &&
		(actualProvider != "" || actualModel != "") &&
		(actualProvider != initialProvider || actualModel != initialModel) {
		if l.Context != nil && l.Context.Deps.OnModelFailover != nil {
			l.Context.Deps.OnModelFailover(ctx, sess, initialProvider, initialModel, actualProvider, actualModel)
		}
	}
	if st != nil && (actualProvider != "" || actualModel != "") {
		st.lastProviderID, st.lastModel = actualProvider, actualModel
	}
}

func (l *modelTurn) finalizeProseFinishCompletion(
	ctx context.Context,
	sess *api.Session,
	st *promptLoopTurnState,
	client modelcall.LLMClient,
	req modelcall.CompletionRequest,
	sourceRequest *modelcall.SourceRequestCapture,
	onProgress func(*modelcall.Completion),
	llmCallID, providerID, model string,
	completion *modelcall.Completion,
	tokens []string,
) (*modelcall.Completion, []string, error) {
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
	// Distinguish unoffered tool calls from an empty completion.
	if len(kept) == 0 && len(completion.ToolCalls) > 0 && strings.TrimSpace(completion.Content) == "" {
		return nil, nil, &ProseTurnToolCallError{ProviderID: providerID, Model: model, Tools: proseTurnToolNames(completion.ToolCalls), CloseoutReason: st.closeoutCauseTextOrEmpty()}
	}
	completion.ToolCalls = kept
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
	callStartedAt time.Time, isCoordinatorTurn bool, loopProgress func() *api.CoordinatorLoopProgress,
	causeFn func() error,
) func() {
	return func() {
		if isCoordinatorTurn {
			var causeErr error
			if causeFn != nil {
				causeErr = causeFn()
			}
			budget := providerretry.RequestDeliveryBudget(ctx, nil)
			l.publishLLMCallError(ctx, sess, sessionID, llmCallID, callProvider, callModel, callStartedAt, budget, causeErr, loopProgress())
		}
	}
}

func beginTurnCallLedger(ctx context.Context, costDep any, sess *api.Session, llmCallID, callProvider, callModel string) (func(), error) {
	id, err := cost.OpenReceipt(ctx, costDep, cost.UsageEvent{
		ID: llmCallID, SessionID: sess.ID, ParentSessionID: strings.TrimSpace(sess.ParentSessionID),
		ProjectID: sess.ProjectID, ProviderID: callProvider, Model: callModel,
		Caller: promptLoopUsageCaller(sess), StartedAt: time.Now().UTC(),
	})
	ledger, ok := costDep.(cost.CallLedger)
	if id == "" || !ok {
		return func() {}, err
	}
	return func() {
		if unknownErr := ledger.MarkCallUnknown(context.WithoutCancel(ctx), llmCallID); unknownErr != nil {
			slog.WarnContext(context.WithoutCancel(ctx), "mark interrupted llm call unknown", "call_id", llmCallID, "error", unknownErr)
		}
	}, nil
}

func attachStreamObservers(
	ctx context.Context,
	l *modelTurn,
	sess *api.Session,
	sessionID, llmCallID, callProvider, callModel string,
	callStartedAt time.Time,
	isCoordinatorTurn bool,
	finishPreparing func(),
	loopProgress func() *api.CoordinatorLoopProgress,
) context.Context {
	started := callStartedAt.UTC()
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
			StartedAt:       &started,
			Writes:          providerretry.RequestDeliveryBudget(ctx, nil).Writes(),
			CoordinatorLoop: loopProgress(),
		})
	})
	ctx = providerretry.WithWaitObserver(ctx, func(w providerretry.WaitEvent) {
		if l.Projection.Deps.Events == nil || !isCoordinatorTurn {
			return
		}
		var phase api.LLMCallWaitPhase
		if w.Phase == providerretry.WaitPhaseAwaitingResponse {
			phase = api.LLMCallWaitPhaseAwaitingResponse
		}
		l.Projection.Deps.Events.PublishLLM(ctx, sessionProjectKey(sess), sessionID, api.LLMCallEvent{
			CallID:          llmCallID,
			Provider:        callProvider,
			Model:           callModel,
			Status:          api.LLMCallStatusActive,
			WaitPhase:       phase,
			StartedAt:       &started,
			Writes:          w.Writes,
			CoordinatorLoop: loopProgress(),
		})
	})
	return providerretry.WithRetryObserver(ctx, func(a providerretry.RetryAttempt) {
		if l.Projection.Deps.Events == nil || !isCoordinatorTurn {
			return
		}
		var waitPhase api.LLMCallWaitPhase
		if a.Reason == providerretry.RetryReasonCapacity || a.Reason == providerretry.RetryReasonCooldown {
			waitPhase = api.LLMCallWaitPhaseCapacityBackoff
		}
		var nextRetryAt *time.Time
		if !a.NextRetryAt.IsZero() {
			t := a.NextRetryAt.UTC()
			nextRetryAt = &t
		}
		l.Projection.Deps.Events.PublishLLM(ctx, sessionProjectKey(sess), sessionID, api.LLMCallEvent{
			CallID:           llmCallID,
			Provider:         callProvider,
			Model:            callModel,
			Status:           api.LLMCallStatusActive,
			WaitPhase:        waitPhase,
			StartedAt:        &started,
			NextRetryAt:      nextRetryAt,
			Writes:           a.Delivery.Writes,
			ScheduledAttempt: a.Attempt,
			Attempt:          a.Attempt,
			MaxAttempts:      a.MaxAttempts,
			RetryWaitMs:      a.Wait.Milliseconds(),
			RetryReason:      api.LLMRetryReason(a.Reason),
			SilenceMs:        a.Silence.Milliseconds(),
			CoordinatorLoop:  loopProgress(),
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
	streamCtx = providerretry.WithDeliveryBudget(streamCtx)

	ch, err := client.Stream(streamCtx, req)
	if ctx.Err() != nil {
		err = context.Cause(ctx)
	}
	if err != nil {
		// Never claim zero cost when a written request is currently unanswered
		// (header timeout or cancellation after write). Answered rejections
		// (definite 503/refusal) still void the receipt cleanly.
		silent, isSilent := failure.AsProviderSilent(err)
		unanswered := providerretry.RequestDeliveryBudget(streamCtx, nil).HasUnansweredWrite()
		if (isSilent && silent.Uncertain()) || unanswered {
			l.markCostReceiptUnknown(context.WithoutCancel(ctx), callID)
		} else {
			l.voidCostReceipt(context.WithoutCancel(ctx), callID)
		}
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

func (l *modelTurn) bindTurnRequest(ctx context.Context, sessionID, profileID string, st *promptLoopTurnState, turn coordinatorTurnRequest) {
	if st == nil {
		return
	}
	// Assembly can refine the preliminary surface before dispatch.
	l.Context.pinTurnSurface(st, sessionID, turn.SurfaceID)
	st.turnPrograms = nil
	st.turnToolPlan = turn.ToolPlan
	st.turnWorkerRoster = turn.WorkerRoster
	if resolve := l.Tools.Deps.ProgramReach; resolve != nil {
		reachCtx := ctx
		if strings.TrimSpace(sessionID) != "" {
			reachCtx = sandbox.WithSessionID(ctx, sessionID)
		}
		st.turnPrograms = resolve(reachCtx, profileID, turn.SurfaceID)
	}
}
