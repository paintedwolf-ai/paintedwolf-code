package promptloop

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolsurface"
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
	baseMessages, err := l.Context.Deps.BuildMessages(ctx, sess, history, frame)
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
	activated := l.Context.activeDeferredTools(sess)
	candidate, prefit, err := l.buildTurnCandidate(ctx, sess, sessionID, history, baseMessages, profileID, iterIndex, maxIter, hostTurn, frameValue, st, activated)
	if err != nil {
		return coordinatorTurnRequest{}, err
	}
	if l.Deps.PreviewFitRequest != nil && candidate.toolUse != modelcall.ToolUseForbidden &&
		candidate.toolPlan.Immediate("request_tools") && l.Context.Deps.RequiredLoadedTools != nil {
		required := l.Context.requiredDeferredTools(sess)
		if hasOptionalToolsBeyond(activated, required) {
			if fitErr := l.Deps.PreviewFitRequest(ctx, sess, history, prefit); fitErr != nil {
				var tooSmall *failure.ProviderContextTooSmallError
				if errors.As(fitErr, &tooSmall) {
					slog.InfoContext(ctx, "optional preloaded tools exceeded context budget; rebuilding with required tool projection",
						"session_id", sessionID, "prompt_tokens", tooSmall.PromptTokens, "max_context", tooSmall.MaxContext)
					activated = required
					candidate, prefit, err = l.buildTurnCandidate(ctx, sess, sessionID, history, baseMessages, profileID, iterIndex, maxIter, hostTurn, frameValue, st, activated)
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
	surfaceID  string
	toolUse    modelcall.ToolUse
	reader     prompts.Reader
	messages   []api.Message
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
	activated map[string]bool,
) (turnCandidate, modelcall.CompletionRequest, error) {
	projection, err := l.Context.coordinatorToolsForTurnWithLoaded(
		ctx, sess, profileID, history, iterIndex, maxIter, frameValue, st, activated,
	)
	if err != nil {
		return turnCandidate{}, modelcall.CompletionRequest{}, err
	}
	turnTools, toolPlan, surfaceID := projection.Metas, projection.Plan, projection.SurfaceID
	if st != nil && l.Closeout.Deps.CloseoutStallState != nil {
		retained := l.Closeout.Deps.CloseoutStallState(ctx, sessionID)
		st.citationRepair = retained.Active && retained.CitationRepair
		if st.citationRepair {
			toolPlan = toolPlan.Without(toolcontract.ToolAskUser)
			turnTools = slices.DeleteFunc(slices.Clone(turnTools), func(t tools.ToolMeta) bool { return t.Name == toolcontract.ToolAskUser })
		}
	}
	if st != nil && st.spendSoftStopGranted {
		turnTools = filterSpendSoftStopToolMetas(turnTools)
	}
	toolUse := modelcall.ToolUseAllowed
	callable := turnTools
	if st != nil && st.proseFinish && len(workerProseOfferedTools(sess)) == 0 {
		toolUse = modelcall.ToolUseForbidden
		callable = []tools.ToolMeta{}
	}
	messages := append([]api.Message(nil), baseMessages...)
	reader, readerErr := l.Context.requestReader(ctx, sess, projection, callable)
	if readerErr != nil {
		slog.WarnContext(ctx, "request reader unavailable; reader-gated copy omitted", "session_id", sessionID, "error", readerErr)
	} else {
		messages, err = l.Tools.appendToolProcedures(ctx, sess, reader, messages)
		if err != nil {
			return turnCandidate{}, modelcall.CompletionRequest{}, err
		}
	}
	messages = l.appendCompletionCue(ctx, sess, sessionID, profileID, history, messages, callable, toolUse, st)
	if err := validateTurnToolFunctionRoots(turnTools); err != nil {
		return turnCandidate{}, modelcall.CompletionRequest{}, err
	}
	req := modelcall.CompletionRequest{
		Messages:  messages,
		Tools:     turnTools,
		ToolUse:   toolUse,
		TurnClass: surface.TurnClass(surfaceID),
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
			CommandGuidance:   l.buildCommandGuidanceDebug(ctx, sess, reader, frameValue),
			ReaderFingerprint: reader.Fingerprint(),
			LoadedTools:       sortedToolSetKeys(activated),
		},
	}
	return turnCandidate{
		projection: projection,
		turnTools:  turnTools,
		callable:   callable,
		toolPlan:   toolPlan,
		surfaceID:  surfaceID,
		toolUse:    toolUse,
		reader:     reader,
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
		req.Messages = append(append([]api.Message(nil), candidate.messages...), feedback...)
	}
	var policyBinding tools.AgentPolicyBinding
	if l.Context.Deps.PrepareAgentPolicy != nil {
		var bindErr error
		policyBinding, bindErr = l.Context.Deps.PrepareAgentPolicy(ctx, sess, req.Messages)
		if bindErr != nil {
			return coordinatorTurnRequest{}, bindErr
		}
	}
	if l.Deps.FitRequest != nil {
		var err error
		req, err = l.Deps.FitRequest(ctx, sess, history, req)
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
