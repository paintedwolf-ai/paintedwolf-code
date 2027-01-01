package promptloop

import (
	"context"
	"time"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/toolpolicy"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// notRunCause is what kept the rest of a batch from starting.
type notRunCause string

const (
	// notRunBoundary is an earlier call that ended the cycle, or a host pause.
	notRunBoundary       notRunCause = ""
	notRunWorkflowUnread notRunCause = "workflow_unread"
	// notRunStopped is a run that had ended before the batch.
	notRunStopped            notRunCause = "run_stopped"
	notRunInstructionWaiting notRunCause = "instruction_waiting"
)

// settleUnattemptedCalls records the calls of a batch that never started.
func (l *toolBatch) settleUnattemptedCalls(
	ctx context.Context, sess *api.Session, sessionID, assistantID string,
	history []api.Message, calls []api.ToolCall, turnTools []string,
	lastToolTS *time.Time, st *promptLoopTurnState, cause notRunCause,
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
		reject := l.Tools.toolReject(policycode.ToolBatchNotRun, map[string]any{
			"tool": call.Name, "workflow_unread": cause == notRunWorkflowUnread,
			"run_stopped": cause == notRunStopped, "instruction_waiting": cause == notRunInstructionWaiting,
		})
		msg := l.Tools.toolRejectMessage(call.Name, call.ID, assistantID, call.Args, reject)
		var err error
		history, err = l.persistClassifiedToolOutcome(ctx, sessionID, sess, history,
			toolCallOutcome{toolName: call.Name, toolArgs: call.Args, toolMsg: msg}, lastToolTS, st)
		if err != nil {
			return history, turnTools, err
		}
		turnTools = l.settleToolRow(ctx, sess, sessionID, call.Name, nil, msg.ToolResult, turnTools, st)
	}
	return history, turnTools, nil
}

// settleToolRow advances cards after the result is durable.
func (l *toolBatch) settleToolRow(
	ctx context.Context,
	sess *api.Session,
	sessionID, toolName string,
	operations []string,
	result *api.ToolResult,
	turnTools []string,
	st *promptLoopTurnState,
) []string {
	l.announceToolAskAfterCommit(ctx, sessionID, result)
	l.Nudges.publishWorkerProgress(ctx, sess, st.workerRunID(), st.progress().SettleCall(), false)
	return append(append(turnTools, toolName), operations...)
}

// attachRejectReceipt binds the settled invocation to its own tool result.
func attachRejectReceipt(out singleToolOutcome, receipt *api.InvocationReceipt) singleToolOutcome {
	if out.toolMsg.ToolResult != nil {
		out.toolMsg.ToolResult.Invocation = receipt
	}
	return out
}

func (l *toolBatch) invocationSettlement(
	ctx context.Context,
	tc api.ToolCall,
	toolCtx tools.ToolContext,
	run toolInvocation,
) (toolInvocation, invocation.Settlement) {
	status := api.InvocationStatusCompleted
	evidenceKind := string(run.contract.Evidence())
	if run.hostAnswered {
		// Host answers carry no subsystem evidence.
		evidenceKind = "host_answer"
	}
	// Cancellation of the enclosing turn may arrive after the owner
	// finished. Only the owner result can establish interruption.
	program := run.captures.commandProgram
	if program != nil && program.State == api.CommandProgramStateRejected {
		status = api.InvocationStatusRejected
		evidenceKind = "rejection"
		run.invoked, run.invokedUnknown = run.captures.commandStarted, false
		run.failure = rejectionFailure(program.StopCode, "host_rejection", invocationFailureOwner(run.contract, run.captures), run.facts.FeedbackFor(l.Tools.storedCode(ctx, toolCtx.Identity.SessionID, program.StopCode)).Details)
	} else if run.interruption != nil {
		status = api.InvocationStatusInterrupted
		evidenceKind = "interrupted"
		run.failure = run.interruptedFailure()
	} else if !run.succeeded() {
		status = api.InvocationStatusError
		evidenceKind = "error"
		if run.failure == nil {
			run.failure = statedOrOwnerFailure(run.facts, run.contract, run.captures)
		}
	}
	run.sourceRevision, run.sourceRootDigest = invocation.SourceRevisionForRoot(tools.HostWriteRoot(toolCtx))
	if run.captures.workerReport != nil {
		run.sourceRevision, run.sourceRootDigest = sourceledger.VerificationState(ctx, toolCtx.Source.Observations, tools.HostWriteRoot(toolCtx))
	}
	if source := run.captures.sourceRun; source != nil {
		run.sourceRevision, run.sourceRootDigest = source.SourceRevision, source.SourceRootDigest
	}
	return run, invocation.Settlement{
		Status:           status,
		Invoked:          run.invoked,
		InvokedUnknown:   run.invokedUnknown,
		EvidenceKind:     evidenceKind,
		Failure:          run.failure,
		Isolation:        invocationIsolationOf(run),
		SourceRevision:   run.sourceRevision,
		SourceRootDigest: run.sourceRootDigest,
		SourceVerdict:    sourceVerdictOf(run.captures.sourceRun),
	}
}

func (l *toolBatch) settleToolResult(
	ctx context.Context,
	tc api.ToolCall,
	toolCtx tools.ToolContext,
	toolMsg api.Message,
	run toolInvocation,
) (toolInvocation, error) {
	run, settled := l.invocationSettlement(ctx, tc, toolCtx, run)
	if report := run.captures.workerReport; report != nil {
		if err := l.Tools.Deps.SealWorkerReport(ctx, report.WorkerID, run.sourceRevision, run.sourceRootDigest); err != nil {
			return run, err
		}
	}
	ownerRef := invocationOwnerRef(run.captures.ownerRef, toolMsg.ToolResult)
	return l.Tools.settleInvocation(ctx, run, settled.Status, settled.EvidenceKind, toolMsg.ID, ownerRef)
}

func turnResultLimits(st *promptLoopTurnState) settings.SessionLimits {
	if st != nil {
		return st.limits
	}
	return settings.SessionLimits{}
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
		run.failure = rejectionFailure(code.String(), "policy_rejection", invocationFailureOwner(run.contract, run.captures), run.reject.Facts.FeedbackFor(code).Details)
	}
	return l.Tools.settleInvocation(ctx, run, api.InvocationStatusRejected, "rejection", code.String(), run.captures.ownerRef)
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
	advance := l.Tools.overlayIntegrateRejectEndsToolLoop(ctx, sess, sessionID, code.String())
	if !advance {
		_ = l.Nudges.recordDoomLoopAttempt(ctx, sessionID, assistantMessageID, tc.Name, tc.Args, rejectionFailure(code.String(), "policy_rejection", "", reject.Facts.FeedbackFor(code).Details), false)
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
	if run.failure == nil {
		code := run.facts.PrimaryCode()
		run.failure = rejectionFailure(code.String(), "host_rejection", invocationFailureOwner(run.contract, run.captures), run.facts.FeedbackFor(code).Details)
	}
	settled, err := l.Tools.settleInvocation(ctx, run, api.InvocationStatusRejected, "rejection", run.facts.PrimaryCode().String(), run.captures.ownerRef)
	if err != nil {
		return l.settlementHostFault(ctx, sess, sessionID, tc, assistantMessageID, run, err)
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
	advance := l.Tools.overlayIntegrateRejectEndsToolLoop(ctx, sess, sessionID, rejectCode.String())
	// Host-managed failures do not count as caller repetition.
	if !advance && run.failure.CallerFault() {
		failure := run.failure
		if failure == nil {
			failure = rejectionFailure(rejectCode.String(), "host_rejection", "", run.facts.FeedbackFor(rejectCode).Details)
		}
		_ = l.Nudges.recordDoomLoopAttempt(ctx, sessionID, assistantMessageID, tc.Name, tc.Args, failure, false)
		// Recorded first so the escalation reads the current total.
		if escalated := l.Nudges.escalateRepeatedCode(ctx, sessionID, tc.Name, run.asReject()); escalated != nil {
			run.facts.HostNote += "\n\n" + escalated.Body
			run.facts = run.facts.Merge(escalated.Facts)
		}
	}
	if l.Projection.Deps.OnToolReject != nil {
		l.Projection.Deps.OnToolReject(ctx, sessionID, tc.ID, rejectCode.String(), run.content+run.facts.HostNote, run.facts)
	}
	out := l.rejectedOutcome(ctx, sess, sessionID, tc, assistantMessageID, run)
	out.breakToolLoop = advance
	return out
}

// rejectedOutcome builds the row of a refused result. The call may have run, so
// the row and the turn keep what it did.
func (l *toolBatch) rejectedOutcome(
	ctx context.Context,
	sess *api.Session,
	sessionID string,
	tc api.ToolCall,
	assistantMessageID string,
	run toolInvocation,
) singleToolOutcome {
	run.facts = run.facts.WithOutcome(api.ToolResultOutcomeRejected)
	msg := l.Tools.composeToolResultMessage(ctx, sess, sessionID, tc, assistantMessageID, api.MessageOriginTool, &run)
	if msg.ToolResult != nil {
		msg.ToolResult.Invocation = run.receipt
	}
	return singleToolOutcome{
		toolName:          tc.Name,
		toolMsg:           msg,
		presentation:      run.presentation(api.MessageOriginTool, tc.Name),
		completion:        run.captures.completion,
		taskCommitted:     run.startedWorker(),
		operations:        run.captures.operations,
		planItemCompleted: run.captures.planItemCompleted,
		operations:        run.captures.operations,
	}
}

// rejectForCallError projects pre-invocation errors as refusals.
func rejectForCallError(err error) *guidance.Refusal {
	if reject, ok := guidance.RefusalFromError(err); ok {
		return reject
	}
	return guidance.NewRefusal(policycode.Code{}, err.Error())
}
