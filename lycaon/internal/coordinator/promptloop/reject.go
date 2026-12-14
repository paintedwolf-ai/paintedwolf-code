package promptloop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/coordinator/guard"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/curationctx"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/hostmarker"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/recall"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func (l *toolInvocations) tryRejectNoToolTurn(
	ctx context.Context,
	sess *api.Session,
	history []api.Message,

	lastAssistantContent string,
	draft guidance.CloseoutDraft,
	surfaceID string,
	turnTools []string,
	sessionID string,
	assistantMessageID string,
	st *promptLoopTurnState,
	invokeAllowed bool,
	outputRejection *guidance.Refusal,
) (hist []api.Message, reject *guidance.Refusal, blocked bool, err error) {
	if l.Closeout.Deps.BeforeFinishNoToolTurn == nil && outputRejection == nil {
		return history, nil, false, nil
	}
	if st != nil && !toolreach.FromContext(ctx).Known() {
		ctx = toolreach.WithRequest(ctx, st.requestReach())
	}
	workersIdle := true
	if l.Context.Deps.ImplementSessionState != nil {
		state := l.Context.Deps.ImplementSessionState(ctx, sess)
		workersIdle = state.WorkersInFlight == 0
	}
	if invokeAllowed || (st != nil && st.output.recoveryAdmitted) {
		reject = outputRejection
	}

	block := reject != nil
	if !block && l.Closeout.Deps.BeforeFinishNoToolTurn != nil {
		reject, block = l.Closeout.Deps.BeforeFinishNoToolTurn(ctx, sess, history, lastAssistantContent, draft, surfaceID, workersIdle, turnTools, invokeAllowed)
	}
	if !block {
		return history, nil, false, nil
	}
	draftSlotID := ""
	if st != nil && st.usesCoordinatorDraftSlot(assistantMessageID) && !errors.Is(reject, guidance.ErrCloseoutStopped) {
		draftSlotID = st.draftSlotID
	}
	history, err = l.rejectBlockedAssistantTurn(ctx, sessionID, history, assistantMessageID, draftSlotID, reject, st)
	if err != nil {
		return nil, reject, false, err
	}
	if errors.Is(reject, guidance.ErrCloseoutStopped) {
		if st != nil {
			st.history = history
		}
		if errors.Is(reject, guidance.ErrCloseoutNeedsRepairTurn) {
			return history, reject, true, &closeoutRepairNeeded{refusal: reject, messageID: assistantMessageID}
		}
		return history, reject, true, reject
	}
	return history, reject, true, nil
}

// rejectBlockedAssistantTurn removes rejected assistant prose from the transcript
// and appends one guidance nudge for the model to read and retry.
func (l *toolInvocations) rejectBlockedAssistantTurn(
	ctx context.Context,
	sessionID string,
	history []api.Message,
	assistantMessageID string,
	draftSlotID string,
	reject *guidance.Refusal,
	st *promptLoopTurnState,
) ([]api.Message, error) {
	history, err := l.retractRejectedAssistantTurn(ctx, sessionID, history, assistantMessageID, draftSlotID, reject)
	if err != nil {
		return nil, err
	}
	return l.Nudges.appendHostNudge(ctx, sessionID, history, HostNudge{
		DraftID:  draftSlotID,
		Content:  reject.Body,
		Feedback: &api.ToolFeedback{Code: reject.Code(), Details: refusalDetails(reject)},
	}, api.MessageKindCoordinatorGuidance, st)
}

func (l *toolInvocations) retractRejectedAssistantTurn(
	ctx context.Context,
	sessionID string,
	history []api.Message,
	assistantMessageID string,
	draftSlotID string,
	reject *guidance.Refusal,
) ([]api.Message, error) {
	assistantMessageID = strings.TrimSpace(assistantMessageID)
	if assistantMessageID == "" {
		return history, nil
	}
	rejectedBody := ""
	for i := range history {
		if history[i].ID == assistantMessageID {
			rejectedBody = history[i].Content
			break
		}
	}
	// Save the rejected body before retracting its transcript row.
	if l.Projection.Deps.AppendDraftVersion == nil {
		return nil, fmt.Errorf("append draft version not configured")
	}
	if _, err := l.Projection.Deps.AppendDraftVersion(ctx, sessionID, assistantMessageID, rejectedBody, reject.Code()); err != nil {
		return nil, err
	}
	if draftSlotID != "" && assistantMessageID == draftSlotID {
		if l.Projection.Deps.UpdateMessage != nil {
			// Retain the rejected draft until the retry supplies replacement content.
			reset := newProvisionalAssistantMessage(api.Message{
				ID:          draftSlotID,
				Content:     rejectedBody,
				DraftStatus: api.DraftStatusLive,
			})
			if err := l.Nudges.stampDraftVersionCount(ctx, sessionID, &reset); err != nil {
				return nil, err
			}
			if err := l.Projection.Deps.UpdateMessage(ctx, sessionID, draftSlotID, reset); err != nil {
				return nil, err
			}
		}
	} else {
		if l.Projection.Deps.UpdateMessage == nil {
			return nil, fmt.Errorf("update message not configured")
		}
		patch := newProvisionalAssistantMessage(api.Message{
			ID:          assistantMessageID,
			Content:     rejectedBody,
			DraftStatus: api.DraftStatusRejected,
		})
		if err := l.Projection.Deps.UpdateMessage(ctx, sessionID, assistantMessageID, patch); err != nil {
			return nil, err
		}
	}
	for i := len(history) - 1; i >= 0; i-- {
		if history[i].ID != assistantMessageID {
			continue
		}
		return append(append([]api.Message(nil), history[:i]...), history[i+1:]...), nil
	}
	return history, nil
}

func withToolOccurrenceContext(ctx context.Context, sess *api.Session, toolCtx tools.ToolContext) (context.Context, toolreach.Request) {
	reach := tools.TurnReach(toolCtx)
	ctx = toolreach.WithRequest(ctx, reach)
	if sess != nil {
		ctx = curationctx.WithSession(ctx, curationctx.Session{
			SessionID:       sess.ID,
			ProjectID:       sess.ProjectID,
			OwnerPersonID:   sess.OwnerPersonID,
			Posture:         string(sess.Posture),
			Mode:            string(sess.Mode),
			Surface:         toolCtx.Turn.TurnSurfaceID,
			Agent:           toolCtx.Identity.Agent,
			ParentSessionID: toolCtx.Identity.ParentSessionID,
		})
	}
	return ctx, reach
}

// Intrinsic refusals retain occurrence identity and the offered recovery surface.
func (l *toolInvocations) rejectToolOccurrence(ctx context.Context, sess *api.Session, tc api.ToolCall, toolCtx tools.ToolContext, code string, data map[string]any) *guidance.Refusal {
	ctx, reach := withToolOccurrenceContext(ctx, sess, toolCtx)
	data = maps.Clone(data)
	if data == nil {
		data = map[string]any{}
	}
	data["tool"], data["profile"], data["turn_surface"] = tc.Name, toolCtx.Identity.Agent, toolCtx.Turn.TurnSurfaceID
	if code == "COORDINATOR_ORCHESTRATE_WRITE_DENIED" {
		data["workers_in_flight"] = toolCtx.Turn.WorkersInFlight
		data["results_pending"] = toolCtx.Turn.ResultsPending
		data["direct_work_returns"] = toolCtx.Turn.DirectWorkReturns
		if _, exists := data["can_task"]; !exists {
			data["can_task"] = reach.Status("task") == toolreach.Callable
		}
	}
	if code == "TOOL_NOT_OFFERED" {
		route := oar.RouteTool(reach, tc.Name)
		data["tool_loadable"] = route.Status == toolreach.Loadable
		data["tool_retired_to_content"] = toolRetiredToPublishedText(sess, tc.Name, toolCtx.Turn.TurnSurfaceID)
		if route.Retired {
			forms := route.Forms
			if toolCtx.Turn.TurnPrograms != nil {
				var reachableForms []string
				for _, form := range route.Forms {
					if reach.Program(form) {
						reachableForms = append(reachableForms, form)
					}
				}
				forms = reachableForms
			}
			if len(forms) > 0 || (len(route.Forms) == 0 && reach.Status("command") != toolreach.Absent) {
				data["tool_retired_to_command"], data["tool_command_forms"] = true, forms
			}
		}
		if view, ok := retiredRecallViewForTool(tc.Name, reach, toolCtx); ok {
			data["tool_retired_to_recall"] = true
			data["tool_recall_view"] = view
			data["tool_recall_call"] = canonicalRecallRetirementCall(view, tc.Args)
		}
		data["offered_tools"] = append([]string(nil), toolCtx.Turn.TurnOfferedToolNames...)
		data["tool_discovery_available"] = tools.ToolOffered(ctx, "request_tools") && len(toolCtx.Turn.TurnToolPlan.DeferredNames()) > 0
	}
	tr := &toolrejection.ToolReject{Code: code, FailureClass: api.FailureClassPolicyRejection, Data: data}
	if code == "TOOL_NOT_OFFERED" && data["tool_loadable"] == false && data["tool_discovery_available"] == true && data["tool_retired_to_content"] == false && data["tool_retired_to_command"] != true {
		tr = toolrejection.CompleteFailureMetadata(tr, tc.Name, "")
		l.addToolDiscovery(ctx, sess.ID, toolCtx, data)
	}
	if code == toolrejection.ToolOwnerFailedCode {
		tr.FailureClass = api.FailureClassOwnerError
		tr.Data["reason"] = "tool definition unavailable"
	}
	err := l.Deps.BlockPlane.RejectObservation(ctx, tc.Name, toolCtx.Identity.Agent, tc.Args, tr)
	if err == nil {
		err = toolrejection.RenderReject(tr, l.Closeout.Deps.RejectFmt)
	}
	if refusal, ok := guidance.RefusalFromError(err); ok {
		return refusal
	}
	return l.toolReject(code, tr.Data).WithCause(tr)
}

// curateToolRejectOccurrence routes a pre-constructed ToolReject through the OAR
// block plane without overwriting ArgumentValidation, FailureClass, or diagnostics.
func (l *toolInvocations) curateToolRejectOccurrence(
	ctx context.Context,
	sess *api.Session,
	tc api.ToolCall,
	toolCtx tools.ToolContext,
	tr *toolrejection.ToolReject,
) *guidance.Refusal {
	if tr == nil {
		return nil
	}
	ctx, _ = withToolOccurrenceContext(ctx, sess, toolCtx)
	curated := *tr
	curated.Data = maps.Clone(tr.Data)
	if curated.Data == nil {
		curated.Data = map[string]any{}
	}
	for k, v := range map[string]any{
		"tool":         tc.Name,
		"profile":      toolCtx.Identity.Agent,
		"turn_surface": toolCtx.Turn.TurnSurfaceID,
	} {
		if _, exists := curated.Data[k]; !exists {
			curated.Data[k] = v
		}
	}
	if strings.TrimSpace(curated.FailureClass) == "" {
		if curated.Code == toolrejection.ToolOwnerFailedCode {
			curated.FailureClass = api.FailureClassOwnerError
		} else {
			curated.FailureClass = api.FailureClassHostRejection
		}
	}
	err := l.Deps.BlockPlane.RejectObservation(ctx, tc.Name, toolCtx.Identity.Agent, tc.Args, &curated)
	if err == nil {
		err = toolrejection.RenderReject(&curated, l.Closeout.Deps.RejectFmt)
	}
	if refusal, ok := guidance.RefusalFromError(err); ok {
		if toolrejection.AsToolReject(refusal) == nil {
			refusal = refusal.WithCause(&curated)
		}
		return refusal
	}
	return l.toolReject(curated.Code, curated.Data).WithCause(&curated)
}

// toolRetiredToPublishedText reports a call to a tool whose job is now text, where
// that text can actually reach the user. Elsewhere the ordinary refusal is the truth.
func toolRetiredToPublishedText(sess *api.Session, tool, surfaceID string) bool {
	return toolcontract.RetiredToPublishedText(tool) && sess != nil && !sess.IsWorkerChild() && surface.PublishesMidTurnText(surfaceID)
}

// toolReject renders a refusal with a structured code.
func (l *toolInvocations) toolReject(code string, data map[string]any) *guidance.Refusal {
	if l.Closeout.Deps.RejectFmt != nil {
		if formatted, err := l.Closeout.Deps.RejectFmt.Format(code, data); err == nil && strings.TrimSpace(formatted) != "" {
			return guidance.NewRefusal(code, formatted).WithDetails(data, nil)
		}
	}
	return guidance.NewRefusal(code, fmt.Sprintf("%s %s\n%s %s", hostmarker.Rejected, code, hostmarker.CodeLine, code)).WithDetails(data, nil)
}

// toolRejectMessage builds a rejected tool row. Outcome is rejected by construction.
func (l *toolInvocations) toolRejectMessage(toolName, toolCallID, assistantMessageID string, toolArgs map[string]any, reject *guidance.Refusal) api.Message {
	facts := guidance.ToolResultFacts{}
	content := ""
	if reject != nil {
		facts = reject.Facts
		content = reject.Body
	}
	return l.toolResultMessage(toolName, toolCallID, assistantMessageID, toolArgs, content,
		facts.WithOutcome(api.ToolResultOutcomeRejected))
}

// toolResultMessage builds a host-authored tool row with its stated outcome.
func (l *toolInvocations) toolResultMessage(toolName, toolCallID, assistantMessageID string, toolArgs map[string]any, content string, facts guidance.ToolResultFacts) api.Message {
	toolResult := guidance.ComposeToolResult(content, facts, l.Closeout.Deps.HintConfig)
	if toolResult == nil {
		toolResult = &api.ToolResult{Content: content, Outcome: facts.Resolution()}
	}
	toolResult.Tool = toolName
	toolResult.ToolCallID = strings.TrimSpace(toolCallID)
	toolResult.AssistantMessageID = strings.TrimSpace(assistantMessageID)
	toolResult.ToolArgs = toolArgs
	return api.Message{
		ID:         uuid.NewString(),
		Role:       api.MessageRoleTool,
		Content:    content,
		ToolResult: toolResult,
		CreatedAt:  time.Now().UTC(),
	}
}

func isTaskToolName(tool string) bool {
	return strings.TrimSpace(strings.ToLower(tool)) == "task"
}

// taskSpawnCommitted is a successful task() enqueue.
func taskSpawnCommitted(toolName string, result *api.ToolResult, succeeded bool) bool {
	if !succeeded || !isTaskToolName(toolName) {
		return false
	}
	return result != nil && result.Outcome == api.ToolResultOutcomeCompleted && result.Dispatch != nil && strings.TrimSpace(result.Dispatch.WorkerID) != ""
}

func (l *toolInvocations) overlayIntegrateRejectEndsToolLoop(
	ctx context.Context,
	sess *api.Session,
	sessionID string,
	rejectCode string,
) bool {
	if l.Context.Deps.ImplementSessionState == nil {
		return false
	}
	state := l.Context.Deps.ImplementSessionState(ctx, sess)
	if !guard.OverlayIntegrateRejectEndsToolLoop(rejectCode, state) {
		return false
	}
	if l.Control.Deps.ReconcileCoordinatorBatch != nil {
		l.Control.Deps.ReconcileCoordinatorBatch(ctx, sessionID)
	}
	return true
}

func retiredRecallViewForTool(name string, reach toolreach.Request, toolCtx tools.ToolContext) (string, bool) {
	retirement, ok := toolcontract.Retired(name)
	if !ok || !slices.Contains(retirement.Successors, "recall") {
		return "", false
	}
	if reach.Status("recall") == toolreach.Absent {
		return "", false
	}
	var view string
	for _, c := range toolcontract.BuiltinRecallViewContracts() {
		if c.Operation == name {
			view = c.Name
			break
		}
	}
	if view == "" || !slices.Contains(toolCtx.Turn.TurnRecallViews, view) {
		return "", false
	}
	return view, true
}

func canonicalRecallRetirementCall(view string, args map[string]any) string {
	reg := recall.NewStockRecordRegistry()
	req := recall.RecordRequest{View: view}
	if len(args) > 0 {
		req.Params = args
	}
	if err := reg.ValidateRequest(req); err == nil {
		if raw, err := json.Marshal(recall.RecordContinuation{Record: req}); err == nil {
			return string(raw)
		}
	}
	help := recall.RecordContinuation{
		Record: recall.RecordRequest{
			View:   recall.RecordViewHelp,
			Params: map[string]any{"view": view},
		},
	}
	raw, err := json.Marshal(help)
	if err != nil {
		return ""
	}
	return string(raw)
}
