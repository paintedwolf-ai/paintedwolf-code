package promptloop

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/actionoutcome"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolsurface"
	"github.com/lycaon/lycaon/internal/trainingcapture"
	"github.com/lycaon/lycaon/pkg/api"
)

// coordinatorTurnRequest is one assembled provider call.
type coordinatorTurnRequest struct {
	Req modelcall.CompletionRequest
	// SurfaceID is empty outside coordinator profiles.
	SurfaceID string
	// TranscriptEstimate is the pre-call token estimate.
	TranscriptEstimate int
	ToolPlan           toolsurface.Plan
	WorkerRoster       tools.TurnWorkerRoster
}

func (st *promptLoopTurnState) requestFrame() *inject.CoordinatorTurnFrame {
	if st == nil {
		return nil
	}
	if st.coordinatorFrameReady {
		frame := st.coordinatorFrame
		return &frame
	}
	return nil
}

// clearCallObservations drops the worker facts the previous model call
// observed, so each call's frame reports only what its own request saw.
func (st *promptLoopTurnState) clearCallObservations() {
	if st == nil {
		return
	}
	st.coordinatorFrame.ObservedWorkerResults = nil
	st.coordinatorFrame.WorkerNotices = nil
	st.coordinatorFrame.BatchWakeCount = 0
	st.coordinatorFrame.WorkerClaims = nil
}

// observeDeliveredMessages records the worker facts the delivered request carried.
func (st *promptLoopTurnState) observeDeliveredMessages(ctx context.Context, messages []api.Message) {
	if st == nil {
		return
	}
	st.coordinatorFrame.WorkerNotices = workercompletion.CurrentWorkerNotices(messages)
	if st.observePrompt != nil && actionoutcome.CurrentLeaseID(ctx) != "" {
		st.coordinatorFrame.ObservedWorkerResults = workercompletion.CompleteActionableResults(messages)
	}
}

// finishOutboundRequest attaches recovery, training capture and source
// attribution to an assembled request and records the worker batch it carries.
func (l *modelTurn) finishOutboundRequest(
	ctx context.Context,
	sess *api.Session,
	sessionID string,
	st *promptLoopTurnState,
	req modelcall.CompletionRequest,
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

// buildTurnRequest assembles and detaches one provider request.
func (l *modelTurn) projectRequestReaderAndProcedures(
	ctx context.Context,
	sess *api.Session,
	sessionID string,
	projection TurnTools,
	callable []tools.ToolMeta,
	messages []api.Message,
) (prompts.Reader, []string, []api.Message, error) {
	readerCtx, readerSpan := observability.BeginBlockingPhase(ctx, observability.PhaseReaderProjection, observability.PhaseOwner{}, nil)
	reader, readerErr := l.Context.requestReader(readerCtx, sess, projection, callable)
	if readerErr != nil {
		readerSpan.End(readerErr)
		slog.WarnContext(ctx, "request reader unavailable; reader-gated copy omitted", "session_id", sessionID, "error", readerErr)
		return reader, nil, messages, nil
	}
	var procedureTools []string
	var err error
	messages, err = l.Tools.appendToolProcedures(readerCtx, sess, reader, messages)
	if err == nil && l.Context.Deps.ToolProcedureInputs != nil {
		procedureTools, err = l.Context.Deps.ToolProcedureInputs(readerCtx, reader)
	}
	readerSpan.End(err)
	if err != nil {
		return reader, nil, nil, err
	}
	return reader, procedureTools, messages, nil
}

func (l *modelTurn) buildTurnRequest(
	ctx context.Context,
	sess *api.Session,
	sessionID string,
	history []api.Message,
	profileID string,

	iterIndex, maxIter int,
	hostTurn bool,
	st *promptLoopTurnState,
) (coordinatorTurnRequest, error) {
	if l.Context.Deps.BuildMessages == nil {
		return coordinatorTurnRequest{}, fmt.Errorf("build messages not configured")
	}
	frame := st.requestFrame()
	if st != nil && st.attemptID != "" {
		ctx = inject.WithWatchRequest(ctx, inject.WatchRequest{AttemptID: st.attemptID, Iteration: st.output.iteration + 1})
	}
	asmCtx, asmSpan := observability.BeginBlockingPhase(ctx, observability.PhaseMessageAssembly, observability.PhaseOwner{}, nil)
	messages, err := l.Context.Deps.BuildMessages(asmCtx, sess, history, frame)
	asmSpan.End(err)
	if err != nil {
		return coordinatorTurnRequest{}, err
	}
	var frameValue inject.CoordinatorTurnFrame
	if frame != nil {
		frameValue = *frame
		st.coordinatorFrame = frameValue
		st.coordinatorFrame.SessionState = nil
	}
	if st != nil && st.proseTurn(sess, iterIndex, maxIter) {
		st.proseFinish = true
	}
	toolCtx, toolSpan := observability.BeginBlockingPhase(ctx, observability.PhaseToolProjection, observability.PhaseOwner{}, nil)
	projection, err := l.Context.coordinatorToolsForTurn(
		toolCtx, sess, profileID, history, iterIndex, maxIter, frameValue, st,
	)
	toolSpan.End(err)
	if err != nil {
		return coordinatorTurnRequest{}, err
	}
	turnTools, toolPlan, surfaceID := projection.Metas, projection.Plan, projection.SurfaceID
	if st != nil && l.Closeout.Deps.CloseoutStallState != nil {
		retained := l.Closeout.Deps.CloseoutStallState(ctx, sessionID)
		st.citationRepair = retained.Active && retained.CitationRepair
		if st.citationRepair {
			if toolPlan.Immediate("ask_user") {
				projection.selection.Withhold("ask_user", modelcall.ToolCloseout)
			}
			toolPlan = toolPlan.Without("ask_user")
			turnTools = slices.DeleteFunc(slices.Clone(turnTools), func(t tools.ToolMeta) bool { return t.Name == "ask_user" })
		}
	}

	if st != nil && st.spendSoftStopGranted {
		turnTools = filterSpendSoftStopToolMetas(turnTools, projection.selection)
	}
	// A final turn with no completion tool forbids calling tools. The provider
	// drops the definitions where its API allows that, and otherwise keeps them
	// with its no-call control.
	// Closeout repairs on earlier turns keep the surface callable: the repair
	// kick offers resuming work, which retires the pinned report.
	toolUse := modelcall.ToolUseAllowed
	callable := turnTools
	if st != nil && st.proseFinish && len(workerProseOfferedTools(sess)) == 0 {
		toolUse = modelcall.ToolUseForbidden
		callable = []tools.ToolMeta{}
	}
	reader, procedureTools, messages, err := l.projectRequestReaderAndProcedures(ctx, sess, sessionID, projection, callable, messages)
	if err != nil {
		return coordinatorTurnRequest{}, err
	}
	if st != nil {
		st.reader = reader
	}
	messages = l.appendCompletionCue(ctx, sess, sessionID, profileID, history, messages, callable, toolUse, st)
	if reject, blocked := l.Closeout.evaluateContentAnchor(ctx, sess, oar.AnchorContentInput, oar.ContentObservation{Segments: oarContentSegments(messages)}, "", nil); blocked {
		return coordinatorTurnRequest{}, reject
	}
	if l.Inbox.Deps.TakePolicyFeedback != nil {
		feedback, err := l.Inbox.Deps.TakePolicyFeedback(ctx, sessionID)
		if err != nil {
			return coordinatorTurnRequest{}, err
		}
		if len(feedback) > 0 {
			messages = suppressCompletionCueForRemedy(messages, st)
		}
		messages = append(messages, feedback...)
		if st != nil {
			st.history = append(st.history, feedback...)
		}
	}
	// Detach the request from mutable history.
	messages = append([]api.Message(nil), messages...)
	producerKind := modelcall.ProducerCoordinator
	if sess != nil && sess.IsWorkerChild() {
		producerKind = modelcall.ProducerWorker
	}
	req := modelcall.CompletionRequest{
		Messages: messages,
		Debug: modelcall.RequestDebug{
			SessionID:         sessionID,
			ProjectID:         sess.ProjectID,
			ProjectDir:        l.Context.primaryProjectRoot(ctx, sess),
			RootSessionID:     rootModelRequestSessionID(sess, sessionID),
			AgentType:         sess.AgentType,
			ParentSessionID:   sess.ParentSessionID,
			ProfileID:         profileID,
			HostTurn:          hostTurn,
			Surface:           surfaceID,
			Iteration:         currentModelIteration(st, iterIndex),
			MaxIterations:     maxIter,
			WorkflowRevision:  frameValue.WorkflowRevision,
			ProducerKind:      producerKind,
			CommandGuidance:   l.buildCommandGuidanceDebug(ctx, sess, reader, frameValue),
			ReaderFingerprint: reader.Fingerprint(),
		},
	}
	if err := validateTurnToolFunctionRoots(turnTools); err != nil {
		return coordinatorTurnRequest{}, err
	}
	req.Tools = turnTools
	req.ToolUse = toolUse
	req.Provenance = modelcall.BuildPromptProvenance(req.Messages, req.Tools, sessionID, sess.AgentType, fmt.Sprintf("wf:%d", frameValue.WorkflowRevision))
	req.Provenance.ToolSelection = projection.selection
	req.Provenance.Standing = modelcall.StandingState{
		SurfaceID:      surfaceID,
		Activations:    l.Context.standingActivations(sess),
		ProcedureTools: procedureTools,
	}
	var policyBinding tools.AgentPolicyBinding
	if l.Context.Deps.PrepareAgentPolicy != nil {
		policyCtx, policySpan := observability.BeginBlockingPhase(ctx, observability.PhasePolicyBinding, observability.PhaseOwner{}, nil)
		var bindErr error
		policyBinding, bindErr = l.Context.Deps.PrepareAgentPolicy(policyCtx, sess, req.Messages)
		policySpan.End(bindErr)
		if bindErr != nil {
			return coordinatorTurnRequest{}, bindErr
		}
	}
	if l.Deps.FitRequest != nil {
		fitCtx, fitSpan := observability.BeginBlockingPhase(ctx, observability.PhaseHistoryFit, observability.PhaseOwner{}, nil)
		req, err = l.Deps.FitRequest(fitCtx, sess, history, req)
		fitSpan.End(err)
		if err != nil {
			return coordinatorTurnRequest{}, err
		}
	}
	if st != nil {
		st.output.policyCheck = nil
		if policyBinding != nil {
			st.output.policyCheck = policyBinding(req.Messages)
		}
	} else if policyBinding != nil {
		return coordinatorTurnRequest{}, fmt.Errorf("model request policy requires turn state")
	}
	st.stampTurnToolSchemas(callable, projection.DeferredSchemas)
	return coordinatorTurnRequest{
		Req:                req,
		SurfaceID:          surfaceID,
		TranscriptEstimate: compaction.EstimateMessagesTokens(compaction.ContextMessagesFromAPI(req.Messages)),
		ToolPlan:           toolPlan,
		WorkerRoster:       projection.WorkerRoster,
	}, nil
}

func (st *promptLoopTurnState) stampTurnToolSchemas(callable []tools.ToolMeta, deferred map[string]map[string]any) {
	st.stampOfferedToolNames(callable)
	if st == nil {
		return
	}
	for name, schema := range deferred {
		if _, already := st.offeredToolSchemas[name]; !already {
			st.offeredToolSchemas[name] = schema
		}
	}
}

func (l *promptContext) standingActivations(sess *api.Session) []modelcall.StandingActivation {
	if l == nil || l.Deps.StandingActivations == nil || sess == nil {
		return nil
	}
	return l.Deps.StandingActivations(sess.ID)
}

func validateTurnToolFunctionRoots(metas []tools.ToolMeta) error {
	for _, meta := range metas {
		if meta.ArgsSchema == nil {
			continue
		}
		if err := tools.ValidateFunctionParametersRoot(meta.ArgsSchema); err != nil {
			name := strings.TrimSpace(meta.Name)
			if name == "" {
				name = "unnamed"
			}
			return fmt.Errorf("tool %q: %w", name, err)
		}
	}
	return nil
}

// primaryProjectRoot keeps project leases stable across worker checkouts.
func (l *promptContext) primaryProjectRoot(ctx context.Context, sess *api.Session) string {
	if l == nil || sess == nil {
		return ""
	}
	return strings.TrimSpace(l.citationRoots(ctx, sess).ProjectDir)
}

func (l *modelTurn) buildCommandGuidanceDebug(
	ctx context.Context,
	sess *api.Session,
	reader prompts.Reader,
	frame inject.CoordinatorTurnFrame,
) *modelcall.CommandGuidanceDebug {
	if sess == nil || !reader.Valid() {
		return nil
	}
	projectDir := ""
	if l != nil && l.Context != nil {
		projectDir = l.Context.primaryProjectRoot(ctx, sess)
	}
	templates, facts := prompts.BuildCommandGuidanceSnapshot(reader, prompts.CommandGuidanceSnapshotInput{
		AgentType:             sess.AgentType,
		ProjectDir:            projectDir,
		SessionScratchDir:     frame.Machine.Surface.SessionScratchDir,
		Posture:               frame.Machine.Surface.Posture,
		CommandExternalHidden: frame.Machine.Surface.CommandExternalHidden,
	})
	if len(templates) == 0 && len(facts) == 0 {
		return nil
	}
	return &modelcall.CommandGuidanceDebug{
		Templates: templates,
		Facts:     facts,
	}
}
