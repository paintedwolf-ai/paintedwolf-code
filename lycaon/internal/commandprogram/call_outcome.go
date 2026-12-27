package commandprogram

import (
	"errors"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// CallOutcome keeps the utility's actual result separate from the host's
// decision. A process can handle a denied request and exit successfully.
type CallOutcome struct {
	Producer toolcontract.ProducerResult
	HostStop policycode.Code
}

func (c CallOutcome) OutputPublishable() bool {
	return c.HostStop.IsZero() && c.Producer.PublicationEligible
}

// Control is the outcome for the surrounding statement. The child receipt
// keeps the original status and evidence even when admission has stopped.
func (c CallOutcome) Control() toolcontract.ProducerResult {
	r := c.Producer
	if !c.HostStop.IsZero() {
		r.Terminal, r.Status, r.StopCode = toolcontract.ProducerRefused, 2, c.HostStop
		r.Complete, r.PublicationEligible = false, false
	}
	return r
}

// A typed rejection accompanying a completed utility is a host decision
// even for a dispatcher that did not supply a separate stop.
func (c CallOutcome) Checked(err error) CallOutcome {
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
