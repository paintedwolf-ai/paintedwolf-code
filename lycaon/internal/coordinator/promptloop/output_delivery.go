package promptloop

import (
	"context"
	"maps"
	"slices"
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
	failure := rejectionFailure(code.String(), api.FailureClassOwnerError, invocationFailureOwner(run.contract, run.captures), data)
	reject := l.rejectToolOccurrence(ctx, sess, tc, toolCtx, code, data)
	run.reject = reject
	run.facts.HostNote = ""
	return l.withholdOutput(ctx, run, hostWords{
		content: reject.Body,
		// The final refusal selects the card; earlier observations remain attached.
		facts:     reject.Facts.Merge(run.facts),
		failure:   failure,
		keepsText: true,
	})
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

// outputRefused reports whether the result's content is the host's alone.
func (t toolInvocation) outputRefused() bool { return t.captures.loss == api.ResultWithheld }

// hostWords is what a result says in place of its output.
type hostWords struct {
	content string
	facts   guidance.ToolResultFacts
	// failure replaces the call's own, whose details can quote the output.
	failure *api.InvocationFailure
	// keepsText leaves the text captured beside the output, for a reason that
	// puts no doubt on it: the output was too large to keep, or the call refused.
	keepsText bool
}

// withholdOutput is how every result loses its output. What the call did stays
// on the result and in its text, and a call that was cut off stays an
// interruption.
// [OAR-OPS-6] Nothing captured beside the output may carry its text.
func (l *toolInvocations) withholdOutput(ctx context.Context, run toolInvocation, said hostWords) toolInvocation {
	run.facts = said.facts
	if !said.keepsText {
		run.facts.ContentReplaced = true
		run.captures.callRecord = run.captures.withoutText()
	}
	if said.failure != nil {
		run.failure = said.failure
	} else if run.failure != nil {
		run.failure.Details = nil
	}
	run.captures.returnedOutput = returnedOutput{loss: api.ResultWithheld}
	parts := []string{said.content, l.callRecordText(ctx, run)}
	if run.interruption != nil {
		code := policycode.ToolOwnerInterrupted
		parts = slices.Insert(parts, 0, l.toolReject(ctx, code, run.interruption).Body)
		aboutOutput := run.facts
		aboutOutput.Outcome = ""
		run.facts = guidance.ToolResultFacts{Outcome: api.ToolResultOutcomeError}.WithFeedback(code, run.interruption, nil).Merge(aboutOutput)
		run.failure, run.reject = run.interruptedFailure(), nil
	}
	parts = slices.DeleteFunc(parts, func(part string) bool { return strings.TrimSpace(part) == "" })
	run.content = strings.Join(parts, "\n\n")
	return run
}
