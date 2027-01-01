package promptloop

import (
	"context"
	"maps"
	"strings"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// Output admission happens after execution; refusing delivery does not undo it.
func (l *toolInvocations) refuseOutputDelivery(ctx context.Context, sess *api.Session, tc api.ToolCall, toolCtx tools.ToolContext, run toolInvocation, code policycode.Code, data map[string]any) toolInvocation {
	data = maps.Clone(data)
	if data == nil {
		data = map[string]any{}
	}
	data["execution_outcome"] = string(run.facts.Resolution())
	if run.interruption != nil {
		data["execution_outcome"] = string(api.InvocationStatusInterrupted)
	}
	if run.failure != nil {
		data["execution_failure_code"] = run.failure.Code
		data["execution_failure_class"] = run.failure.Class
	}
	run.failure = rejectionFailure(code.String(), api.FailureClassOwnerError, invocationFailureOwner(run.contract, run.captures), data)
	return run.refusedBy(l.rejectToolOccurrence(ctx, sess, tc, toolCtx, code, data))
}

// noteInterruption records that the call was cut off. A nil ran means that the
// host cannot tell how much of it ran.
func (t *toolInvocation) noteInterruption(ran *bool, facts map[string]any) {
	t.invoked, t.invokedUnknown = ran != nil && *ran, ran == nil
	t.interruption = facts
}

func (t toolInvocation) interruptedFailure() *api.InvocationFailure {
	return &api.InvocationFailure{
		Code: policycode.ToolOwnerInterrupted.String(), Class: "interrupted",
		Retryable: !t.invoked && !t.invokedUnknown,
		OwnerRef:  invocationFailureOwner(t.contract, t.captures),
	}
}

// outputRefused reports whether a cut-off call's content is the host's alone.
func (t toolInvocation) outputRefused() bool {
	return t.interruption != nil && t.captures.loss == api.ResultWithheld
}

// interruptedWithoutOutput keeps a cut-off call an interruption after the host
// refused or replaced its output: what may have changed comes first, then what
// the host said about the output.
func (l *toolInvocations) interruptedWithoutOutput(run toolInvocation) toolInvocation {
	code := policycode.ToolOwnerInterrupted
	run.content = strings.TrimSpace(l.toolReject(code, run.interruption).Body + "\n\n" + run.content)
	aboutOutput := run.facts
	aboutOutput.Outcome = ""
	run.facts = guidance.ToolResultFacts{Outcome: api.ToolResultOutcomeError}.WithFeedback(code, run.interruption, nil).Merge(aboutOutput)
	run.failure, run.reject = run.interruptedFailure(), nil
	run.captures.loss = api.ResultWithheld
	run.captures.mcpEvidence, run.captures.sourceDeliveries, run.captures.shownEnds, run.captures.sourceReads = nil, nil, nil, nil
	return run
}
