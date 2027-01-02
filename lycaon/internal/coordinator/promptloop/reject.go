package promptloop

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/coordinator/guard"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/curationctx"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/hostmarker"
	"github.com/lycaon/lycaon/internal/jsonvalue"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/recordaccess"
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
		workersIdle = state.WorkersUnread == nil && state.WorkersInFlight == 0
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
		Feedback: &api.ToolFeedback{Code: reject.Code().String(), Details: refusalDetails(reject)},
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
	if _, err := l.Projection.Deps.AppendDraftVersion(ctx, sessionID, assistantMessageID, rejectedBody, reject.Code().String()); err != nil {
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
		var profile string
		id := toolCtx.Identity
		if id.SessionID != "" && id.SessionID == sess.ID && id.ProjectID == sess.ProjectID && id.ParentSessionID == sess.ParentSessionID {
			profile = id.Agent
		}
		ctx = curationctx.WithSession(ctx, curationctx.Session{
			SessionID:       sess.ID,
			ProjectID:       sess.ProjectID,
			OwnerPersonID:   sess.OwnerPersonID,
			Posture:         string(sess.Posture),
			Mode:            string(sess.Mode),
			Surface:         toolCtx.Turn.TurnSurfaceID,
			Agent:           profile,
			ParentSessionID: sess.ParentSessionID,
		})
	}
	return ctx, reach
}

// Intrinsic refusals retain occurrence identity and the offered recovery surface.
func (l *toolInvocations) rejectToolOccurrence(ctx context.Context, sess *api.Session, tc api.ToolCall, toolCtx tools.ToolContext, code policycode.Code, data map[string]any) *guidance.Refusal {
	ctx, reach := withToolOccurrenceContext(ctx, sess, toolCtx)
	data = maps.Clone(data)
	if data == nil {
		data = map[string]any{}
	}
	data["tool"], data["profile"], data["turn_surface"] = tc.Name, toolCtx.Identity.Agent, toolCtx.Turn.TurnSurfaceID
	if code == policycode.CoordinatorOrchestrateWriteDenied {
		data["workers_in_flight"] = toolCtx.Turn.WorkersInFlight
		data["results_pending"] = toolCtx.Turn.ResultsPending
		data["direct_work_returns"] = toolCtx.Turn.DirectWorkReturns
		if _, exists := data["can_task"]; !exists {
			data["can_task"] = reach.WritesRecord("workers.insert")
		}
	}
	if code == policycode.ToolNotOffered {
		route := oar.RouteTool(reach, tc.Name)
		data["tool_loadable"] = route.Status == toolreach.Loadable
		data["tool_retired_to_content"] = toolRetiredToPublishedText(sess, tc.Name, toolCtx.Turn.TurnSurfaceID)
		if len(route.Forms) > 0 || route.Formless && reach.Status("command") != toolreach.Absent {
			data["tool_retired_to_command"], data["tool_command_forms"] = true, route.Forms
		}
		if relations := recordrelations.RelationsForTool(tc.Name); route.Retired && len(relations) > 0 {
			delete(data, "tool_command_forms")
			data["tool_retired_to_command"], data["tool_retired_to_records"] = false, true
			describeRecordSuccessor(ctx, reach, relations, tc, toolCtx, data)
		}
		describeCommandSuccessor(ctx, reach, tc, data)
		data["offered_tools"] = append([]string(nil), toolCtx.Turn.TurnOfferedToolNames...)
		data["tool_discovery_available"] = data["tool_record_command"] == nil && data["tool_record_schema"] == nil &&
			data["records_coordinator_writes"] == nil &&
			tools.ToolOffered(ctx, "request_tools") && len(toolCtx.Turn.TurnToolPlan.DeferredNames()) > 0
	}
	tr := &toolrejection.ToolReject{Code: code, FailureClass: api.FailureClassPolicyRejection, Data: data}
	if code == policycode.ToolNotOffered && data["tool_loadable"] == false && data["tool_discovery_available"] == true && data["tool_retired_to_content"] == false {
		tr = toolrejection.CompleteFailureMetadata(tr, tc.Name, "")
		l.addToolDiscovery(ctx, sess.ID, toolCtx, tr.Data)
	}
	if code.String() == policycode.ToolOwnerFailed.String() {
		tr.FailureClass = api.FailureClassOwnerError
		tr.Data["reason"] = "tool_definition_unavailable"
	}
	err := l.Deps.BlockPlane.RejectObservation(ctx, tc.Name, toolCtx.Identity.Agent, tc.Args, tr)
	if err == nil {
		err = toolrejection.RenderReject(ctx, tr, l.Closeout.Deps.RejectFmt)
	}
	if refusal, ok := guidance.RefusalFromError(err); ok {
		return refusal
	}
	return l.toolReject(ctx, code, tr.Data).WithCause(tr)
}

// recordStatementMaxBytes bounds a call that a refusal writes out again.
const recordStatementMaxBytes = 8 << 10

// describeRecordSuccessor gives the command that does a retired call's work as
// rows, or the one that describes the tables when the call's own arguments make
// no statement this request can run.
func describeRecordSuccessor(ctx context.Context, reach toolreach.Request, relations []recordrelations.Name, tc api.ToolCall, toolCtx tools.ToolContext, data map[string]any) {
	relation, ok := recordrelations.Lookup(string(relations[0]))
	if !ok {
		return
	}
	reads := len(relation.ReleasedReads[tc.Name]) > 0
	data["tool_record_reads"] = reads
	if !reads && recordaccess.Topology(toolCtx).OnlyCoordinatorWrites(relation) {
		data["records_coordinator_writes"], data["records_directs_workers"] = true, relation.Name.DirectsWorkers()
		return
	}
	// The folder's own rights decide, so each relation is asked about its folder.
	place := func(path string) (database, rel string, ok bool) {
		rootID := toolCtx.Source.ActiveRootID
		if path != "" {
			root, inside, found := toolCtx.SourceLocation(path)
			if !found {
				return "", "", false
			}
			rootID, rel = root.ID, inside
		}
		database = reach.RootDatabase(relation.Name, rootID)
		return database, rel, database != ""
	}
	address := func(name recordrelations.Name, folder string) string {
		if folder != "" {
			return folder
		}
		return reach.RecordsDatabase(name)
	}
	if call, ok := recordrelations.StatementForCall(tc.Name, tc.Args, place); ok && len(call.SQL) <= recordStatementMaxBytes {
		if database := address(call.Relation, call.Database); database != "" && reach.ProgramInvocation(ctx, "sqlite3", database, call.SQL) {
			data["tool_record_command"], data["tool_record_unplaced"] = recordrelations.SQLiteCommand(database, call.SQL), call.Unplaced
			data["tool_record_reads"], data["tool_record_opens"] = call.Reads, call.Opens
			return
		}
	}
	database := ""
	if relation.Database == recordrelations.RootDatabase {
		database, _, _ = place("")
	} else {
		database = reach.RecordsDatabase(relation.Name)
	}
	if database != "" {
		data["tool_record_schema"] = "sqlite3 " + database + " '.schema " + string(relation.Name) + "'"
	}
}

// describeCommandSuccessor gives the command that does a retired call's work
// when that work is no row, or the programs that do it when the call's own
// arguments make no command this request can run.
func describeCommandSuccessor(ctx context.Context, reach toolreach.Request, tc api.ToolCall, data map[string]any) {
	forms, retired := recordrelations.CommandForms(tc.Name)
	if !retired {
		return
	}
	forms = slices.DeleteFunc(forms, func(form string) bool { return !reach.Program(form) })
	data["tool_retired_to_command"], data["tool_command_forms"] = len(forms) > 0, forms
	database := reach.RecordsDatabase(recordrelations.Tasks)
	call, ok := recordrelations.CommandForCall(tc.Name, tc.Args, database)
	unread := func(relation recordrelations.Name) bool { return reach.RecordsDatabase(relation) == "" }
	if ok && len(call.Command) <= recordStatementMaxBytes && !slices.ContainsFunc(call.Reads, unread) && reach.ProgramInvocation(ctx, call.Words...) {
		data["tool_record_command"], data["tool_record_unplaced"] = call.Command, call.Unplaced
	}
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
		if curated.Code == policycode.ToolOwnerFailed {
			curated.FailureClass = api.FailureClassOwnerError
		} else {
			curated.FailureClass = api.FailureClassHostRejection
		}
	}
	err := l.Deps.BlockPlane.RejectObservation(ctx, tc.Name, toolCtx.Identity.Agent, tc.Args, &curated)
	if err == nil {
		err = toolrejection.RenderReject(ctx, &curated, l.Closeout.Deps.RejectFmt)
	}
	if refusal, ok := guidance.RefusalFromError(err); ok {
		if toolrejection.AsToolReject(refusal) == nil {
			refusal = refusal.WithCause(&curated)
		}
		return refusal
	}
	return l.toolReject(ctx, curated.Code, curated.Data).WithCause(&curated)
}

// toolRetiredToPublishedText reports a call to a tool whose job is now text, where
// that text can actually reach the user. Elsewhere the ordinary refusal is the truth.
func toolRetiredToPublishedText(sess *api.Session, tool, surfaceID string) bool {
	return toolcontract.RetiredToPublishedText(tool) && sess != nil && !sess.IsWorkerChild() && surface.PublishesMidTurnText(surfaceID)
}

// toolReject renders a refusal with a structured code.
func (l *toolInvocations) toolReject(ctx context.Context, code policycode.Code, data map[string]any) *guidance.Refusal {
	if l.Closeout.Deps.RejectFmt != nil {
		if formatted, err := l.Closeout.Deps.RejectFmt.Format(ctx, code.String(), data); err == nil && strings.TrimSpace(formatted) != "" {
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
	toolResult := guidance.ComposeToolResult(content, facts)
	if toolResult == nil {
		toolResult = &api.ToolResult{Content: content, Outcome: facts.Resolution()}
	}
	toolResult.Tool = toolName
	toolResult.ToolCallID = strings.TrimSpace(toolCallID)
	toolResult.AssistantMessageID = strings.TrimSpace(assistantMessageID)
	toolResult.ToolArgs = jsonvalue.CloneMap(toolArgs)
	return api.Message{
		ID:         uuid.NewString(),
		Role:       api.MessageRoleTool,
		Content:    content,
		ToolResult: toolResult,
		CreatedAt:  time.Now().UTC(),
	}
}

// startedWorker reports whether the call started a worker, whatever became of
// its output.
func (t toolInvocation) startedWorker() bool {
	return slices.ContainsFunc(t.captures.operations, func(operation string) bool {
		return toolcontract.IsClass(operation, toolcontract.ClassTaskDispatch)
	})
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
