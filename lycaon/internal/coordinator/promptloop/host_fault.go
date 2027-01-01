package promptloop

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/noticeerr"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/pkg/api"
)

// HostFaultError ends a turn whose host could not record a tool call's
// outcome. The call's result and receipt are durable before the turn ends.
type HostFaultError struct {
	Tool string
	// CallRan is the owner's invoked fact for the call.
	CallRan bool
	Cause   error
}

func (e *HostFaultError) Error() string {
	return fmt.Sprintf("host could not record the %s call's outcome: %v", e.Tool, e.Cause)
}

func (e *HostFaultError) Unwrap() error { return e.Cause }

// NoticeCode routes the turn failure to the host-fault notice.
func (e *HostFaultError) NoticeCode() api.NoticeCode { return api.NoticeCodeHostFault }

// NoticeHostFault supplies the notice's call facts.
func (e *HostFaultError) NoticeHostFault() (tool string, callRan bool) { return e.Tool, e.CallRan }

// settlementHostFault replaces a call's result with the host fault that kept
// its outcome from the ledger. The owner's content is withheld: it has not
// crossed the delivery policy that a recorded result crosses.
func (l *toolBatch) settlementHostFault(ctx context.Context, sess *api.Session, sessionID string, tc api.ToolCall, assistantMessageID string, run toolInvocation, cause error) singleToolOutcome {
	fault := &HostFaultError{Tool: tc.Name, CallRan: run.invoked || run.invokedUnknown, Cause: cause}
	var receipt *api.InvocationReceipt
	var refused *invocation.SettlementRefusedError
	if errors.As(cause, &refused) && refused.Receipt != nil {
		receipt = refused.Receipt
		fault.CallRan = !receipt.NotInvoked()
	}
	reject := l.Tools.toolReject(policycode.InvocationSettlementRefused, map[string]any{"tool": tc.Name})
	// The copy renders as a refusal; the call failed rather than being refused.
	facts := reject.Facts
	facts.Outcome = api.ToolResultOutcomeError
	run = l.Tools.withholdOutput(ctx, run, hostWords{content: reject.Body, facts: facts})
	// The row's first code is the one the ledger states, also for a call that was
	// cut off, whose text starts with the interruption.
	run.facts = facts.Merge(run.facts)
	msg := l.Tools.composeToolResultMessage(ctx, sess, sessionID, tc, assistantMessageID, api.MessageOriginTool, &run)
	msg.ToolResult.Invocation = receipt
	return singleToolOutcome{
		toolName: tc.Name, toolMsg: msg, endTurn: fault,
		taskCommitted: run.startedWorker(), operations: run.captures.operations, planItemCompleted: run.captures.planItemCompleted, operations: run.captures.operations,
	}
}

// unreadReview is the failed read or missing phase of a workflow's review a
// call was refused for. It preserves a typed cause when present, and otherwise
// ends the turn held so the next turn reads again.
func unreadReview(result *api.ToolResult, cause error) error {
	if result == nil || !slices.Contains(result.Codes, policycode.WorkflowReviewUnread.String()) {
		return nil
	}
	if tr := toolrejection.AsToolReject(cause); tr != nil {
		if inner := tr.Unwrap(); inner != nil {
			return inner
		}
	}
	return &noticeerr.UnreadError{Fact: "workflow review", Cause: errors.New("the change was refused")}
}

// batchHostFault joins the host faults of a concurrent batch's results.
func batchHostFault(outcomes []toolCallOutcome) error {
	var faults []error
	for _, out := range outcomes {
		if out.endTurn != nil {
			faults = append(faults, out.endTurn)
		}
	}
	return errors.Join(faults...)
}

// closeBatchForHostFault settles the calls a host fault or failed read kept from
// running and ends the turn with it.
func (l *toolBatch) closeBatchForHostFault(
	ctx context.Context, sess *api.Session, sessionID, assistantID string,
	history []api.Message, calls []api.ToolCall, turnTools []string,
	lastToolTS *time.Time, st *promptLoopTurnState, fault error,
) ([]api.Message, []string, error) {
	cause := notRunBoundary
	if unread := (*noticeerr.UnreadError)(nil); errors.As(fault, &unread) {
		cause = notRunWorkflowUnread
	}
	history, turnTools, err := l.settleUnattemptedCalls(ctx, sess, sessionID, assistantID, history, calls, turnTools, lastToolTS, st, cause)
	return history, turnTools, errors.Join(fault, err)
}
