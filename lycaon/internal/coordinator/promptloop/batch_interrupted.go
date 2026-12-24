package promptloop

import (
	"context"
	"time"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/toolcontract"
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
		reject := l.Tools.toolReject(policycode.ToolBatchNotRun, map[string]any{"tool": call.Name})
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

func (l *toolBatch) settleToolResult(
	ctx context.Context,
	tc api.ToolCall,
	toolCtx tools.ToolContext,
	toolMsg api.Message,
	run toolInvocation,
) (toolInvocation, error) {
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
	} else if program := run.captures.commandProgram; program != nil && program.State == api.CommandProgramStateRejected {
		status = api.InvocationStatusRejected
		evidenceKind = "rejection"
		run.invoked = run.captures.commandStarted
		run.failure = rejectionFailure(program.StopCode, "host_rejection", invocationFailureOwner(run.contract, run.captures), run.facts.FeedbackFor(l.Tools.storedCode(ctx, toolCtx.Identity.SessionID, program.StopCode)).Details)
	} else if !run.succeeded() {
		status = api.InvocationStatusError
		evidenceKind = "error"
		if run.failure == nil {
			run.failure = statedOrOwnerFailure(run.facts, run.contract, run.captures)
		}
	}
	ownerRef := invocationOwnerRef(run.captures, toolMsg.ToolResult.Visual)
	run.sourceRevision, run.sourceRootDigest = invocation.SourceRevisionForRoot(tools.HostWriteRoot(toolCtx))
	if tc.Name == toolcontract.ToolCompleteLeg {
		run.sourceRevision, run.sourceRootDigest = sourceledger.SettledVerificationState(ctx, toolCtx.Source.Observations, tools.HostWriteRoot(toolCtx))
	}
	if source := run.captures.sourceRun; source != nil {
		run.sourceRevision, run.sourceRootDigest = source.SourceRevision, source.SourceRootDigest
	}
	return l.Tools.settleInvocation(ctx, run, status, evidenceKind, toolMsg.ID, ownerRef)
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
	run toolInvocation,
) singleToolOutcome {
	code := run.reject.Code()
	advance := l.Tools.overlayIntegrateRejectEndsToolLoop(ctx, sess, sessionID, code.String())
	if !advance {
		l.recordRefusedAttempt(ctx, sessionID, assistantMessageID, tc, &run,
			rejectionFailure(code.String(), "policy_rejection", "", run.reject.Facts.FeedbackFor(code).Details))
	}
	return l.refusedToolOutcome(ctx, sessionID, tc, assistantMessageID, run, advance)
}

// recordRefusedAttempt counts a refusal toward caller repetition and appends
// the escalation that the new total calls for.
func (l *toolBatch) recordRefusedAttempt(ctx context.Context, sessionID, assistantMessageID string, tc api.ToolCall, run *toolInvocation, failure *api.InvocationFailure) {
	_ = l.Nudges.recordDoomLoopAttempt(ctx, sessionID, assistantMessageID, tc.Name, tc.Args, failure, false)
	if escalated := l.Nudges.escalateRepeatedCode(ctx, sessionID, tc.Name, run.asReject()); escalated != nil {
		run.content += "\n\n" + escalated.Body
		run.facts = run.facts.Merge(escalated.Facts)
	}
}

// settleRejectedInvocation settles and projects a refusal of a call that ran.
func (l *toolBatch) settleRejectedInvocation(
	ctx context.Context,
	sess *api.Session,
	sessionID string,
	tc api.ToolCall,
	assistantMessageID string,
	run toolInvocation,
) singleToolOutcome {
	code := run.facts.PrimaryCode()
	run.failure = refusalFailure(run)
	run, err := l.Tools.settleInvocation(ctx, run, api.InvocationStatusRejected, "rejection", code.String(), invocationOwnerRef(run.captures, nil))
	if err != nil {
		return l.settlementHostFault(tc, assistantMessageID, run, err)
	}
	advance := l.countRefusal(ctx, sess, sessionID, tc, assistantMessageID, &run)
	if l.Projection.Deps.OnToolReject != nil {
		l.Projection.Deps.OnToolReject(ctx, sessionID, tc.ID, code.String(), run.content, run.facts)
	}
	return l.refusedToolOutcome(ctx, sessionID, tc, assistantMessageID, run, advance)
}

// refusalFailure is the failure a refused call states, or the one its code stands for.
func refusalFailure(run toolInvocation) *api.InvocationFailure {
	if run.failure != nil {
		return run.failure
	}
	code := run.facts.PrimaryCode()
	return rejectionFailure(code.String(), "host_rejection", invocationFailureOwner(run.contract, run.captures), run.facts.FeedbackFor(code).Details)
}

// countRefusal reports whether the refusal ends the tool loop, and otherwise
// counts it. Host-managed failures do not count as caller repetition.
func (l *toolBatch) countRefusal(ctx context.Context, sess *api.Session, sessionID string, tc api.ToolCall, assistantMessageID string, run *toolInvocation) bool {
	if l.Tools.overlayIntegrateRejectEndsToolLoop(ctx, sess, sessionID, run.facts.PrimaryCode().String()) {
		return true
	}
	if run.failure.CallerFault() {
		l.recordRefusedAttempt(ctx, sessionID, assistantMessageID, tc, run, run.failure)
	}
	return false
}

// withholdToolResult settles a call whose content a rule withholds. Nothing
// the call returned reaches the message; what it did to the turn still holds.
func (l *toolBatch) withholdToolResult(
	ctx context.Context,
	sess *api.Session,
	sessionID string,
	tc api.ToolCall,
	assistantMessageID string,
	run toolInvocation,
	reject *guidance.Refusal,
) singleToolOutcome {
	returned, code := run, reject.Code()
	run.failure = rejectionFailure(code.String(), "content_policy_rejection", invocationFailureOwner(run.contract, run.captures), reject.Facts.FeedbackFor(code).Details)
	run, err := l.Tools.settleInvocation(ctx, run, api.InvocationStatusRejected, "content_policy", code.String(), invocationOwnerRef(run.captures, nil))
	if err != nil {
		return l.settlementHostFault(tc, assistantMessageID, run, err)
	}
	endsToolLoop := false
	if returned.facts.Resolution() == api.ToolResultOutcomeRejected {
		returned.failure = refusalFailure(returned)
		endsToolLoop = l.countRefusal(ctx, sess, sessionID, tc, assistantMessageID, &returned)
	}
	withheld := refusedInvocation(reject)
	withheld.receipt = run.receipt
	out := l.refusedToolOutcome(ctx, sessionID, tc, assistantMessageID, withheld, endsToolLoop)
	out.completion, out.planItemCompleted = run.captures.completion, run.captures.planItemCompleted
	return out
}

// refusedToolOutcome composes a refusal like every other result: only its
// outcome and its text differ.
func (l *toolBatch) refusedToolOutcome(ctx context.Context, sessionID string, tc api.ToolCall, assistantMessageID string, run toolInvocation, endsToolLoop bool) singleToolOutcome {
	run.facts = run.facts.WithOutcome(api.ToolResultOutcomeRejected)
	toolMsg := l.Tools.composeToolResultMessage(ctx, sessionID, tc, assistantMessageID, api.MessageOriginTool, &run)
	out := settledToolOutcome(tc, toolMsg, run)
	out.breakToolLoop = endsToolLoop
	return out
}

// rejectForCallError projects pre-invocation errors as refusals.
func rejectForCallError(err error) *guidance.Refusal {
	if reject, ok := guidance.RefusalFromError(err); ok {
		return reject
	}
	return guidance.NewRefusal(policycode.Code{}, err.Error())
}
