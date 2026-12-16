package promptloop

import (
	"context"
	"encoding/json"
	"time"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/llm/providerwire"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/toolpolicy"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// settleUnattemptedCalls records calls skipped after a cycle boundary.
func (l *toolBatch) settleUnattemptedCalls(
	ctx context.Context, sess *api.Session, sessionID, assistantID string,
	history []api.Message, calls []api.ToolCall, turnTools []string,
	lastToolTS *time.Time, st *promptLoopTurnState,
) ([]api.Message, []string, error) {
	settled := make(map[string]bool)
	for _, msg := range history {
		if result := msg.ToolResult; result != nil && result.AssistantMessageID == assistantID {
			settled[result.ToolCallID] = true
		}
	}
	for _, call := range calls {
		if settled[call.ID] {
			continue
		}
		reject := l.Tools.toolReject("TOOL_BATCH_NOT_RUN", map[string]any{"tool": call.Name})
		msg := l.Tools.toolRejectMessage(call.Name, call.ID, assistantID, call.Args, reject)
		var err error
		history, err = l.persistClassifiedToolOutcome(ctx, sessionID, sess, history,
			toolCallOutcome{toolName: call.Name, toolArgs: call.Args, toolMsg: msg}, lastToolTS, st)
		if err != nil {
			return history, turnTools, err
		}
		turnTools = l.settleToolRow(ctx, sess, sessionID, call.Name, turnTools, st)
	}
	return history, turnTools, nil
}

// settleToolRow advances cards after the result is durable.
func (l *toolBatch) settleToolRow(
	ctx context.Context,
	sess *api.Session,
	sessionID, toolName string,
	turnTools []string,
	st *promptLoopTurnState,
) []string {
	l.announceToolAskAfterCommit(ctx, sessionID, toolName)
	l.Nudges.publishWorkerProgress(ctx, sess, st.workerRunID(), st.progress().SettleCall(), false)
	return append(turnTools, toolName)
}

// attachRejectReceipt binds the settled invocation to its own tool result.
func attachRejectReceipt(out singleToolOutcome, receipt *api.InvocationReceipt) singleToolOutcome {
	if out.toolMsg.ToolResult != nil {
		out.toolMsg.ToolResult.Invocation = receipt
	}
	return out
}

func (l *toolBatch) settleToolResult(
	ctx context.Context,
	tc api.ToolCall,
	toolCtx tools.ToolContext,
	toolMsg api.Message,
	run toolInvocation,
) (toolInvocation, error) {
	if run.replayed {
		if run.releaseInflight != nil {
			run.releaseInflight(nil, run.receipt, nil)
		}
		return run, nil
	}
	status := api.InvocationStatusCompleted
	evidenceKind := string(run.contract.Evidence())
	if run.hostAnswered {
		// Host answers carry no subsystem evidence.
		evidenceKind = "host_answer"
	}
	if ctx.Err() != nil {
		status = api.InvocationStatusInterrupted
		evidenceKind = "user_stop"
		if run.failure == nil {
			run.failure = statedOrOwnerFailure(run.facts, run.contract, run.captures)
		}
	} else if program := run.captures.commandProgram; program != nil && program.State == "rejected" {
		status = api.InvocationStatusRejected
		evidenceKind = "rejection"
		run.invoked = run.captures.commandStarted
		run.failure = rejectionFailure(program.StopCode, "host_rejection", invocationFailureOwner(run.contract, run.captures), run.facts.FeedbackFor(program.StopCode).Details)
	} else if !run.succeeded() {
		status = api.InvocationStatusError
		evidenceKind = "error"
		if run.failure == nil {
			run.failure = statedOrOwnerFailure(run.facts, run.contract, run.captures)
		}
	}
	ownerRef := invocationOwnerRef(run.captures.ownerRef, toolMsg.ToolResult)
	run.sourceRevision, run.sourceRootDigest = invocation.SourceRevisionForRoot(tools.HostWriteRoot(toolCtx))
	if tc.Name == "complete_leg" {
		run.sourceRevision, run.sourceRootDigest = sourceledger.SettledVerificationState(ctx, toolCtx.Source.Observations, tools.HostWriteRoot(toolCtx))
	}
	if source := run.captures.sourceRun; source != nil {
		run.sourceRevision, run.sourceRootDigest = source.SourceRevision, source.SourceRootDigest
	}
	if status == api.InvocationStatusCompleted && l.Tools.Deps.InvocationOutcomes != nil {
		if viewName := recallOutputViewName(tc); viewName != "" {
			if sqlRec, ok := l.Tools.Deps.Invocations.(*invocation.SQLRecorder); ok && run.receipt != nil {
				assistantID := toolCtx.Invocation.MessageID
				if assistantID == "" && toolMsg.ToolResult != nil {
					assistantID = toolMsg.ToolResult.AssistantMessageID
				}
				sessionID := toolCtx.Invocation.SessionID
				if sessionID == "" {
					sessionID = toolCtx.Identity.SessionID
				}
				projectID := toolCtx.Invocation.ProjectID
				if projectID == "" {
					projectID = toolCtx.Identity.ProjectID
				}
				tuple := invocation.OutcomeTuple{
					ReceiptID:          run.receipt.ID,
					SessionID:          sessionID,
					ProjectID:          projectID,
					AssistantMessageID: assistantID,
					ToolCallID:         run.receipt.ToolCallID,
					ToolName:           run.receipt.Tool,
					ViewName:           viewName,
					ArgsDigest:         run.receipt.ArgsDigest,
					TargetHandle:       recallOutputTargetHandle(tc),
				}
				// A held-handle acknowledgment in the transcript is NOT final delivery.
				if run.captures.process != nil && run.captures.process.Running && run.captures.ownerRef != "" {
					if markErr := l.Tools.Deps.InvocationOutcomes.MarkHeldPending(context.WithoutCancel(ctx), tuple, run.captures.ownerRef); markErr != nil {
						ownerFailureLog.Warn("mark durable held outcome pending on ack failed", "receipt_id", run.receipt.ID, "handle", run.captures.ownerRef, "err", markErr)
					}
					settledRun, settleErr := l.Tools.settleInvocation(ctx, run, status, evidenceKind, toolMsg.ID, ownerRef)
					if run.releaseInflight != nil {
						run.releaseInflight(nil, settledRun.receipt, settleErr)
					}
					return settledRun, settleErr
				}
				screenedContent := run.preTrimContent
				if screenedContent == "" {
					screenedContent = run.content
				}
				recOutcome := buildInvocationOutcomeRecord(tuple, run, ownerRef, screenedContent)
				settledReceipt, err := l.Tools.Deps.InvocationOutcomes.SettleWithOutcome(
					context.WithoutCancel(ctx),
					sqlRec,
					invocation.Settlement{
						Status: status, Invoked: run.invoked, EvidenceKind: evidenceKind,
						EvidenceRef: toolMsg.ID, OwnerRef: ownerRef, Failure: run.failure,
						Isolation:      invocationIsolationOf(run),
						SourceRevision: run.sourceRevision, SourceRootDigest: run.sourceRootDigest,
						SourceVerdict: sourceVerdictOf(run.captures.sourceRun),
					},
					recOutcome,
					[]byte(screenedContent),
				)
				if settledReceipt != nil {
					run.receipt = settledReceipt
				}
				if run.releaseInflight != nil {
					var loaded *invocation.LoadedOutcome
					if err == nil {
						loaded = &invocation.LoadedOutcome{Record: recOutcome, Body: []byte(screenedContent), RetainedBytes: int64(len(screenedContent))}
					}
					run.releaseInflight(loaded, run.receipt, err)
				}
				return run, err
			}
		}
	}
	settledRun, settleErr := l.Tools.settleInvocation(ctx, run, status, evidenceKind, toolMsg.ID, ownerRef)
	if run.releaseInflight != nil {
		run.releaseInflight(nil, settledRun.receipt, settleErr)
	}
	return settledRun, settleErr
}

func buildInvocationOutcomeRecord(tuple invocation.OutcomeTuple, run toolInvocation, ownerRef, content string) invocation.OutcomeRecord {
	outcome := run.facts.Resolution()
	if outcome == "" {
		outcome = api.ToolResultOutcomeCompleted
	}
	factsJSON := ""
	if raw, err := json.Marshal(run.facts); err == nil {
		factsJSON = string(raw)
	}
	attrJSON := ""
	if raw, err := json.Marshal(map[string]any{
		"view":            tuple.ViewName,
		"target_handle":   tuple.TargetHandle,
		"owner_ref":       ownerRef,
		"source_revision": run.sourceRevision,
	}); err == nil {
		attrJSON = string(raw)
	}
	contJSON := extractContinuationJSON(content)
	return invocation.OutcomeRecord{
		Tuple:            tuple,
		Outcome:          outcome,
		FactsJSON:        factsJSON,
		AttributionJSON:  attrJSON,
		ContinuationJSON: contJSON,
	}
}

func extractContinuationJSON(content string) string {
	var parsed struct {
		Record *struct {
			NextRequest  json.RawMessage `json:"next_request,omitempty"`
			NextRequests json.RawMessage `json:"next_requests,omitempty"`
		} `json:"record,omitempty"`
	}
	if err := json.Unmarshal([]byte(content), &parsed); err != nil || parsed.Record == nil {
		return ""
	}
	if len(parsed.Record.NextRequest) > 0 {
		return string(parsed.Record.NextRequest)
	}
	if len(parsed.Record.NextRequests) > 0 {
		return string(parsed.Record.NextRequests)
	}
	return ""
}

func recallOutputTargetHandle(tc api.ToolCall) string {
	if tc.Name != "recall" || tc.Args == nil {
		return ""
	}
	rawRec := tc.Args["record"]
	if wrapped, ok := rawRec.(providerwire.RawSizedJSONObject); ok {
		rawRec = wrapped.Object
	}
	recMap, ok := rawRec.(map[string]any)
	if !ok {
		return ""
	}
	params, ok := recMap["params"].(map[string]any)
	if !ok {
		return ""
	}
	if h, ok := params["handle"].(string); ok && h != "" {
		return h
	}
	if id, ok := params["id"].(string); ok && id != "" {
		return id
	}
	return ""
}

func recallOutputViewName(tc api.ToolCall) string {
	if tc.Name != "recall" || tc.Args == nil {
		return ""
	}
	rawRec := tc.Args["record"]
	if wrapped, ok := rawRec.(providerwire.RawSizedJSONObject); ok {
		rawRec = wrapped.Object
	}
	recMap, ok := rawRec.(map[string]any)
	if !ok {
		return ""
	}
	view, _ := recMap["view"].(string)
	if view == "job.output" || view == "terminal.output" {
		return view
	}
	return ""
}

func (l *toolBatch) toolResultLimits(ctx context.Context, sess *api.Session) (int, int) {
	if l.Context.Deps.Limits == nil {
		return 0, 0
	}
	limits := l.Context.Deps.Limits(ctx, sess)
	return limits.MaxToolResultBytes, limits.MaxToolSpillBytes
}

func (l *toolBatch) preflightToolCall(
	ctx context.Context,
	sess *api.Session,
	sessionID, responseID string,
	tc api.ToolCall,
	taskAllowlist []string,
	reads *tools.AgentReadBases,
) (context.Context, int, *guidance.Refusal) {
	if taskAllowlist != nil {
		ctx = toolpolicy.WithTaskSpawnAllowlist(ctx, taskAllowlist)
	}
	if l.Context.Deps.Policy != nil {
		if err := l.Context.Deps.Policy.EvaluateInvoke(ctx, sess, tc.Name, tc.Args); err != nil {
			return ctx, 0, rejectForCallError(err)
		}
	}
	doomPreCount := 0
	if err := l.Nudges.checkDoomLoop(ctx, sessionID, responseID, tc.Name, tc.Args, reads, &doomPreCount); err != nil {
		return ctx, 0, rejectForCallError(err)
	}
	return ctx, doomPreCount, nil
}

// refuseToolCall builds a structured refusal result.
func (l *toolBatch) refuseToolCall(tc api.ToolCall, assistantMessageID string, reject *guidance.Refusal) singleToolOutcome {
	return singleToolOutcome{
		toolName: tc.Name,
		toolMsg:  l.Tools.toolRejectMessage(tc.Name, tc.ID, assistantMessageID, tc.Args, reject),
	}
}

// settlePreInvokeReject closes an opened ledger row.
func (l *toolBatch) settlePreInvokeReject(ctx context.Context, run toolInvocation) (toolInvocation, error) {
	if run.receipt == nil || run.reject == nil {
		return run, nil
	}
	code := run.reject.Code()
	if run.failure == nil {
		run.failure = rejectionFailure(code, "policy_rejection", invocationFailureOwner(run.contract, run.captures), run.reject.Facts.FeedbackFor(code).Details)
	}
	return l.Tools.settleInvocation(ctx, run, api.InvocationStatusRejected, "rejection", code, run.captures.ownerRef)
}

// refusePreInvokeReject records refusal and repeat escalation.
func (l *toolBatch) refusePreInvokeReject(
	ctx context.Context,
	sess *api.Session,
	sessionID string,
	tc api.ToolCall,
	assistantMessageID string,
	reject *guidance.Refusal,
) singleToolOutcome {
	code := reject.Code()
	advance := l.Tools.overlayIntegrateRejectEndsToolLoop(ctx, sess, sessionID, code)
	if !advance {
		_ = l.Nudges.recordDoomLoopAttempt(ctx, sessionID, assistantMessageID, tc.Name, tc.Args, rejectionFailure(code, "policy_rejection", "", reject.Facts.FeedbackFor(code).Details), false)
		// Recorded first so the escalation reads the current total.
		if escalated := l.Nudges.escalateRepeatedCode(ctx, sessionID, tc.Name, reject); escalated != nil {
			combined := *reject
			combined.Body += "\n\n" + escalated.Body
			combined.Facts = combined.Facts.Merge(escalated.Facts)
			reject = &combined
		}
	}
	out := l.refuseToolCall(tc, assistantMessageID, reject)
	out.breakToolLoop = out.breakToolLoop || advance
	return out
}

func (l *toolBatch) settleRejectedInvocation(
	ctx context.Context,
	sess *api.Session,
	sessionID string,
	tc api.ToolCall,
	assistantMessageID string,
	run toolInvocation,
) singleToolOutcome {
	// Replay authorization denial on an already-settled receipt must NOT attempt
	// a second Settle; return the refusal with the stored receipt unchanged.
	if run.replayed {
		if run.releaseInflight != nil {
			run.releaseInflight(nil, run.receipt, invocation.ErrOutcomeUnauthorized)
		}
		return l.settleRejectedToolCall(ctx, sess, sessionID, tc, assistantMessageID, run)
	}
	if run.failure == nil {
		code := run.facts.PrimaryCode()
		run.failure = rejectionFailure(code, "host_rejection", invocationFailureOwner(run.contract, run.captures), run.facts.FeedbackFor(code).Details)
	}
	settled, err := l.Tools.settleInvocation(ctx, run, api.InvocationStatusRejected, "rejection", run.facts.PrimaryCode(), run.captures.ownerRef)
	if err != nil {
		if run.releaseInflight != nil {
			run.releaseInflight(nil, run.receipt, err)
		}
		return l.settlementHostFault(tc, assistantMessageID, run, err)
	}
	if run.releaseInflight != nil {
		run.releaseInflight(nil, settled.receipt, invocation.ErrOutcomeUnavailable)
	}
	return l.settleRejectedToolCall(ctx, sess, sessionID, tc, assistantMessageID, settled)
}

// settleRejectedToolCall records and projects a refusal.
func (l *toolBatch) settleRejectedToolCall(
	ctx context.Context,
	sess *api.Session,
	sessionID string,
	tc api.ToolCall,
	assistantMessageID string,
	run toolInvocation,
) singleToolOutcome {
	rejectCode := run.facts.PrimaryCode()
	advance := l.Tools.overlayIntegrateRejectEndsToolLoop(ctx, sess, sessionID, rejectCode)
	// Host-managed failures do not count as caller repetition.
	if !advance && run.failure.CallerFault() {
		failure := run.failure
		if failure == nil {
			failure = rejectionFailure(rejectCode, "host_rejection", "", run.facts.FeedbackFor(rejectCode).Details)
		}
		_ = l.Nudges.recordDoomLoopAttempt(ctx, sessionID, assistantMessageID, tc.Name, tc.Args, failure, false)
		// Recorded first so the escalation reads the current total.
		if escalated := l.Nudges.escalateRepeatedCode(ctx, sessionID, tc.Name, run.asReject()); escalated != nil {
			run.content += "\n\n" + escalated.Body
			run.facts = run.facts.Merge(escalated.Facts)
		}
	}
	if l.Projection.Deps.OnToolReject != nil {
		l.Projection.Deps.OnToolReject(ctx, sessionID, tc.ID, rejectCode, run.content, run.facts)
	}
	out := singleToolOutcome{
		toolName:          tc.Name,
		toolMsg:           l.Tools.toolRejectMessage(tc.Name, tc.ID, assistantMessageID, tc.Args, run.asReject()),
		breakToolLoop:     advance,
		planItemCompleted: run.captures.planItemCompleted,
	}
	if run.captures.commandProgram != nil {
		run.facts = run.facts.WithOutcome(api.ToolResultOutcomeRejected)
		out.toolMsg = l.Tools.composeToolResultMessage(ctx, sess, sessionID, tc, assistantMessageID, api.MessageOriginTool, &run)
	}
	if out.toolMsg.ToolResult != nil {
		out.toolMsg.ToolResult.Invocation = run.receipt
	}
	return out
}

// rejectForCallError projects pre-invocation errors as refusals.
func rejectForCallError(err error) *guidance.Refusal {
	if reject, ok := guidance.RefusalFromError(err); ok {
		return reject
	}
	return guidance.NewRefusal("", err.Error())
}
