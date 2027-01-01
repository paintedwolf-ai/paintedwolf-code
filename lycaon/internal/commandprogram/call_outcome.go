package commandprogram

import (
	"errors"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// CallOutcome keeps the utility's actual result separate from the host's
// decision. A process can handle a denied request and exit successfully.
type CallOutcome struct {
	Producer    toolcontract.ProducerResult
	HostStop    policycode.Code
	missing     *ResultNotRecorded
	inputFailed bool
}

func (c CallOutcome) OutputPublishable() bool {
	return !c.inputFailed && c.missing == nil && c.HostStop.IsZero() && c.Producer.PublicationEligible
}

// Control is the outcome for the surrounding statement. The child receipt
// keeps the original status and evidence even when admission has stopped.
func (c CallOutcome) Control() toolcontract.ProducerResult {
	r := c.Producer
	if c.missing != nil && r.Terminal != toolcontract.ProducerInterrupted && c.HostStop.IsZero() && r.StopCode.IsZero() {
		return toolcontract.ProducerResult{Status: 1, Terminal: toolcontract.ProducerFailed, StopCode: policycode.ToolOwnerFailed, EffectCertainty: r.EffectCertainty}
	}
	if !c.HostStop.IsZero() {
		r.Terminal, r.Status, r.StopCode = toolcontract.ProducerRefused, 2, c.HostStop
		r.Complete, r.PublicationEligible = false, false
	}
	if c.inputFailed {
		r.Complete, r.PublicationEligible = false, false
		if r.Terminal == toolcontract.ProducerCompleted {
			r.Terminal = toolcontract.ProducerFailed
			if r.Status == 0 {
				r.Status = 1
			}
		}
	}
	return r
}

// A typed rejection accompanying a completed utility is a host decision
// even for a dispatcher that did not supply a separate stop.
func (c CallOutcome) Checked(err error) CallOutcome {
	if c.missing == nil {
		errors.As(err, &c.missing)
	}
	if c.HostStop.IsZero() && c.Producer.Terminal == toolcontract.ProducerCompleted {
		var refusal interface{ PolicyCode() policycode.Code }
		if errors.As(err, &refusal) {
			c.HostStop = refusal.PolicyCode()
		}
	}
	return c
}

func (c CallOutcome) Settlement(invoked bool) toolcontract.ProgramChildSettlement {
	return toolcontract.ProgramChildSettlement{
		Result: c.Producer, HostStopCode: c.HostStop.String(), OwnerInvoked: invoked,
		OutputPublishable: c.OutputPublishable(),
	}
}

// Produced adapts a utility result without a separate host decision.
func Produced(result toolcontract.ProducerResult, err error) (CallOutcome, error) {
	return CallOutcome{Producer: result}.Checked(err), err
}

func failedEntry(invocation toolcontract.OperationInvocation, cause error) ProgramOutcome {
	result := ownerResult(cause)
	kind := StopOwner
	switch result.Terminal {
	case toolcontract.ProducerRefused:
		kind = StopAuthority
	case toolcontract.ProducerInterrupted:
		kind = StopInterrupted
	default:
		// Other terminals stay with the owner.
	}
	return ProgramOutcome{Status: result.Status, Stop: &HostStop{Kind: kind, ExecutionID: invocation.Identity.ExecutionID, Result: result}}
}
