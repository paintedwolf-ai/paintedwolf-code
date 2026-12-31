package promptloop

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/actionoutcome"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/prompts"
	sessiontree "github.com/lycaon/lycaon/internal/session/tree"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolreach"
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
	Programs           *toolreach.ProgramTable
	WorkerRoster       tools.TurnWorkerRoster
}

func (st *promptLoopTurnState) requestFrame() *inject.CoordinatorTurnFrame {
	if st == nil {
		return nil
	}
	if st.coordinatorFrameReady {
		frame := st.coordinatorFrame
		frame.CloseoutObservations = nil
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
	st.coordinatorFrame.WorkerSummaries = nil
	st.coordinatorFrame.BatchWakeCount = 0
	st.coordinatorFrame.WorkerClaims = nil
	st.coordinatorFrame.CloseoutObservations = nil
}

// takeDeliveredRequest returns the messages of the last answered request once.
func (st *promptLoopTurnState) takeDeliveredRequest() []api.Message {
	if st == nil {
		return nil
	}
	messages := st.deliveredRequest
	st.deliveredRequest = nil
	return messages
}

// observeDeliveredMessages records the worker facts the delivered request carried.
func (st *promptLoopTurnState) observeDeliveredMessages(ctx context.Context, messages []api.Message) {
	if st == nil {
		return
	}
	st.deliveredRequest = messages
	st.coordinatorFrame.WorkerNotices = workercompletion.CurrentWorkerNotices(messages)
	st.coordinatorFrame.WorkerSummaries = workercompletion.CurrentWorkerSummaries(messages)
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

// projectRequestReader resolves the request's reader, appends its tool
// procedures and records the facts that can explain a later change to them.
func (l *modelTurn) projectRequestReader(
	ctx context.Context,
	sess *api.Session,
	sessionID string,
	projection TurnTools,
	callable []tools.ToolMeta,
	messages []api.Message,
) (prompts.Reader, modelcall.StandingState, []api.Message, error) {
	standing := modelcall.StandingState{
		SurfaceID:   projection.SurfaceID,
		Activations: l.Context.standingActivations(sess),
	}
	readerCtx, readerSpan := observability.BeginBlockingPhase(ctx, observability.PhaseReaderProjection, observability.PhaseOwner{}, nil)
	reader, readerErr := l.Context.requestReader(readerCtx, sess, projection, callable)
	if readerErr != nil {
		readerSpan.End(readerErr)
		slog.WarnContext(ctx, "request reader unavailable; reader-gated copy omitted", "session_id", sessionID, "error", readerErr)
		return reader, standing, messages, nil
	}
	messages, err := l.Tools.appendToolProcedures(readerCtx, sess, reader, messages)
	if inputs := l.Context.Deps.ToolProcedureInputs; inputs != nil {
		// Asked about once the request was sent, when its own context may be over.
		judgeCtx := context.WithoutCancel(ctx)
		standing.ProcedureTools = func(tools []string) []string {
			participating, err := inputs(judgeCtx, reader, tools)
			if err != nil {
				slog.WarnContext(judgeCtx, "tool procedure change left unexplained", "session_id", sessionID, "error", err)
			}
			return participating
		}
	}
	readerSpan.End(err)
	if err != nil {
		return reader, modelcall.StandingState{}, nil, err
	}
	return reader, standing, messages, nil
}

// buildTurnRequest assembles and detaches one provider request.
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
	baseMessages, err := l.Context.Deps.BuildMessages(asmCtx, sess, history, frame)
	asmSpan.End(err)
	if err != nil {
		return coordinatorTurnRequest{}, err
	}
	var frameValue inject.CoordinatorTurnFrame
	if frame != nil {
		frameValue = *frame
		st.coordinatorFrame = frameValue
		st.coordinatorFrame.SessionState = nil
		st.coordinatorFrame.CloseoutObservations = nil
	}
	if st != nil && st.proseTurn(sess, iterIndex, maxIter) {
		st.proseFinish = true
	}
	candidate, prefit, err := l.buildTurnCandidate(ctx, sess, sessionID, history, baseMessages, profileID, iterIndex, maxIter, hostTurn, frameValue, st, l.Context.activeDeferredTools)
	if err != nil {
		return coordinatorTurnRequest{}, err
	}
	if l.Deps.PreviewFitRequest != nil && candidate.toolUse != modelcall.ToolUseForbidden &&
		candidate.toolPlan.Immediate("request_tools") && l.Context.Deps.RequiredLoadedTools != nil {
		required := l.Context.requiredDeferredTools(sess)
		if hasOptionalToolsBeyond(candidate.projection.loadedTools, required) {
			if fitErr := l.Deps.PreviewFitRequest(toolreach.WithRequest(ctx, candidate.reach()), sess, history, prefit); fitErr != nil {
				var tooSmall *failure.ProviderContextTooSmallError
				if errors.As(fitErr, &tooSmall) {
					slog.InfoContext(ctx, "optional preloaded tools exceeded context budget; rebuilding with required tool projection",
						"session_id", sessionID, "prompt_tokens", tooSmall.PromptTokens, "max_context", tooSmall.MaxContext)
					candidate, prefit, err = l.buildTurnCandidate(ctx, sess, sessionID, history, baseMessages, profileID, iterIndex, maxIter, hostTurn, frameValue, st, l.Context.requiredDeferredTools)
					if err != nil {
						return coordinatorTurnRequest{}, err
					}
				} else {
					return coordinatorTurnRequest{}, fitErr
				}
			}
		}
	}
	return l.finalizeTurnCandidate(ctx, sess, sessionID, history, candidate, prefit, st)
}

type turnCandidate struct {
	projection TurnTools
	turnTools  []tools.ToolMeta
	callable   []tools.ToolMeta
	toolPlan   toolsurface.Plan
	programs   *toolreach.ProgramTable
	surfaceID  string
	toolUse    modelcall.ToolUse
	reader     prompts.Reader
	standing   modelcall.StandingState
	messages   []api.Message
}

// reach is what the reader of this request can call.
func (c turnCandidate) reach() toolreach.Request {
	projected := c.projection.Projection(c.callable)
	return toolreach.Freeze(projected.Offered, c.toolPlan).WithProgramTable(c.programs).WithSchemas(projected.ProjectedSchemas)
}

func sortedToolSetKeys(set map[string]bool) []string {
	if len(set) == 0 {
		return nil
	}
	out := make([]string, 0, len(set))
	for name, ok := range set {
		if ok {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

func hasOptionalToolsBeyond(full, required map[string]bool) bool {
	for name, ok := range full {
		if ok && !required[name] {
			return true
		}
	}
	return false
}

func (l *modelTurn) buildTurnCandidate(
	ctx context.Context,
	sess *api.Session,
	sessionID string,
	history, baseMessages []api.Message,
	profileID string,
	iterIndex, maxIter int,
	hostTurn bool,
	frameValue inject.CoordinatorTurnFrame,
	st *promptLoopTurnState,
	loadStanding func(*api.Session) map[string]bool,
) (turnCandidate, modelcall.CompletionRequest, error) {
	toolCtx, toolSpan := observability.BeginBlockingPhase(ctx, observability.PhaseToolProjection, observability.PhaseOwner{}, nil)
	projection, err := l.Context.coordinatorToolsForTurnWithLoaded(
		toolCtx, sess, profileID, history, iterIndex, maxIter, frameValue, st, loadStanding,
	)
	toolSpan.End(err)
	if err != nil {
		return turnCandidate{}, modelcall.CompletionRequest{}, err
	}
	turnTools, toolPlan, surfaceID := projection.Metas, projection.Plan, projection.SurfaceID
	if st != nil && l.Closeout.Deps.CloseoutStallState != nil {
		retained := l.Closeout.Deps.CloseoutStallState(ctx, sessionID)
		st.citationRepair = retained.Active && retained.CitationRepair
		if st.citationRepair {
			if toolPlan.Immediate(toolcontract.ToolAskUser) {
				projection.selection.Withhold(toolcontract.ToolAskUser, modelcall.ToolCloseout)
			}
			toolPlan = toolPlan.Without(toolcontract.ToolAskUser)
			turnTools = slices.DeleteFunc(slices.Clone(turnTools), func(t tools.ToolMeta) bool { return t.Name == toolcontract.ToolAskUser })
		}
	}
	if st != nil && st.spendSoftStopGranted {
		turnTools = filterSpendSoftStopToolMetas(turnTools, projection.selection)
	}
	toolUse := modelcall.ToolUseAllowed
	callable := turnTools
	if st != nil && st.proseFinish && len(workerProseOfferedTools(sess)) == 0 {
		toolUse = modelcall.ToolUseForbidden
		callable = []tools.ToolMeta{}
	}
	messages := append([]api.Message(nil), baseMessages...)
	reader, standing, messages, err := l.projectRequestReader(ctx, sess, sessionID, projection, callable, messages)
	if err != nil {
		return turnCandidate{}, modelcall.CompletionRequest{}, err
	}
	messages = l.appendCompletionCue(ctx, sess, sessionID, profileID, history, messages, callable, toolUse, st)
	if err := validateTurnToolFunctionRoots(turnTools); err != nil {
		return turnCandidate{}, modelcall.CompletionRequest{}, err
	}
	// Detach the request from mutable history.
	messages = append([]api.Message(nil), messages...)
	producerKind := modelcall.ProducerCoordinator
	if sess != nil && sess.IsWorkerChild() {
		producerKind = modelcall.ProducerWorker
	}
	req := modelcall.CompletionRequest{
		Messages:  messages,
		Tools:     turnTools,
		ToolUse:   toolUse,
		TurnClass: surface.TurnClass(surfaceID),
		Debug: modelcall.RequestDebug{
			SessionID:            sessionID,
			ProjectID:            sess.ProjectID,
			ProjectDir:           l.Context.primaryProjectRoot(ctx, sess),
			RootSessionID:        sessiontree.Root(sess),
			AgentType:            sess.AgentType,
			ParentSessionID:      sess.ParentSessionID,
			ProfileID:            profileID,
			HostTurn:             hostTurn,
			Surface:              surfaceID,
			Iteration:            currentModelIteration(st, iterIndex),
			MaxIterations:        maxIter,
			WorkflowRevision:     frameValue.WorkflowRevision,
			ProducerKind:         producerKind,
			CommandGuidance:      l.buildCommandGuidanceDebug(ctx, sess, reader, frameValue),
			ReaderFingerprint:    reader.Fingerprint(),
			LoadedTools:          sortedToolSetKeys(projection.loadedTools),
			CloseoutObservations: frameValue.CloseoutObservations,
		},
	}
	return turnCandidate{
		projection: projection,
		turnTools:  turnTools,
		callable:   callable,
		toolPlan:   toolPlan,
		programs:   l.programReach(ctx, sessionID, profileID, surfaceID),
		surfaceID:  surfaceID,
		toolUse:    toolUse,
		reader:     reader,
		standing:   standing,
		messages:   messages,
	}, req, nil
}

func (l *modelTurn) finalizeTurnCandidate(
	ctx context.Context,
	sess *api.Session,
	sessionID string,
	history []api.Message,
	candidate turnCandidate,
	req modelcall.CompletionRequest,
	st *promptLoopTurnState,
) (coordinatorTurnRequest, error) {
	if reject, blocked := l.Closeout.evaluateContentAnchor(ctx, sess, oar.AnchorContentInput, oar.ContentObservation{Segments: oarContentSegments(candidate.messages)}, "", nil); blocked {
		return coordinatorTurnRequest{}, reject
	}
	var feedback []api.Message
	if l.Inbox.Deps.TakePolicyFeedback != nil {
		var err error
		feedback, err = l.Inbox.Deps.TakePolicyFeedback(ctx, sessionID)
		if err != nil {
			return coordinatorTurnRequest{}, err
		}
		if st != nil && len(feedback) > 0 {
			st.history = append(st.history, feedback...)
		}
	}
	if len(feedback) > 0 {
		msgs := suppressCompletionCueForRemedy(candidate.messages, st)
		req.Messages = append(append([]api.Message(nil), msgs...), feedback...)
	}
	req.Tools = candidate.turnTools
	req.ToolUse = candidate.toolUse
	req.Provenance = modelcall.BuildPromptProvenance(req.Messages, req.Tools, sessionID, sess.AgentType, fmt.Sprintf("wf:%d", req.Debug.WorkflowRevision))
	req.Provenance.ToolSelection = candidate.projection.selection
	req.Provenance.Standing = candidate.standing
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
		var err error
		fitCtx, fitSpan := observability.BeginBlockingPhase(ctx, observability.PhaseHistoryFit, observability.PhaseOwner{}, nil)
		req, err = l.Deps.FitRequest(toolreach.WithRequest(fitCtx, candidate.reach()), sess, history, req)
		fitSpan.End(err)
		if err != nil {
			return coordinatorTurnRequest{}, err
		}
	}
	if st != nil {
		st.reader = candidate.reader
		st.output.policyCheck = nil
		if policyBinding != nil {
			st.output.policyCheck = policyBinding(req.Messages)
		}
	} else if policyBinding != nil {
		return coordinatorTurnRequest{}, fmt.Errorf("model request policy requires turn state")
	}
	st.stampTurnToolSchemas(candidate.callable, candidate.projection.DeferredSchemas)
	return coordinatorTurnRequest{
		Req:                req,
		SurfaceID:          candidate.surfaceID,
		TranscriptEstimate: compaction.EstimateMessagesTokens(compaction.ContextMessagesFromAPI(req.Messages)),
		ToolPlan:           candidate.toolPlan,
		Programs:           candidate.programs,
		WorkerRoster:       candidate.projection.WorkerRoster,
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
	templates, facts, err := prompts.BuildCommandGuidanceSnapshot(reader, prompts.CommandGuidanceSnapshotInput{
		AgentType:             sess.AgentType,
		ProjectDir:            projectDir,
		SessionScratchDir:     frame.Machine.Surface.SessionScratchDir,
		Posture:               frame.Machine.Surface.Posture,
		CommandExternalHidden: frame.Machine.Surface.CommandExternalHidden,
	})
	if len(templates) == 0 && len(facts) == 0 && err == nil {
		return nil
	}
	debug := &modelcall.CommandGuidanceDebug{Templates: templates, Facts: facts}
	if err != nil {
		debug.Error = err.Error()
	}
	return debug
}
