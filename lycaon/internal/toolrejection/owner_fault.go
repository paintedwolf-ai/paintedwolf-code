package toolrejection

import (
	"context"
	"errors"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/linuxsandbox"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// ConfinementUnavailableCode refuses an action whose required sandbox cannot
// be applied on this host.
const ConfinementUnavailableCode = "CONFINEMENT_UNAVAILABLE"

// OwnerFault types an owner error that carries no code, so a failed effect
// always settles with a stated reason. It returns nil for errors that already
// settle on their own terms: typed refusals, producer domain failures and
// cancellation.
func OwnerFault(tool, owner string, err error) *ToolReject {
	if !uncoded(err) {
		return nil
	}
	if reject := ConfinementFault(tool, owner, err); reject != nil {
		return reject
	}
	return OwnerFailure(tool, owner, err)
}

// ConfinementFault types a missing required sandbox and returns nil for any
// other error.
func ConfinementFault(tool, owner string, err error) *ToolReject {
	if !uncoded(err) || !errors.Is(err, confine.ErrNotConfined) {
		return nil
	}
	return CompleteFailureMetadata(ConfinementUnavailable(err), tool, owner)
}

func uncoded(err error) bool {
	if err == nil || AsToolReject(err) != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if _, ok := guidance.RefusalFromError(err); ok {
		return false
	}
	// A reader that closed early ends the stream; pipeline evaluation settles it.
	var closed interface{ ConsumerClosed() bool }
	if errors.As(err, &closed) && closed.ConsumerClosed() {
		return false
	}
	var domain toolcontract.ProducerFailure
	return !errors.As(err, &domain)
}

// ConfinementUnavailable carries the platform's typed reason and remedy.
func ConfinementUnavailable(err error) *ToolReject {
	data := map[string]any{}
	var reason *linuxsandbox.Unavailability
	if errors.As(err, &reason) {
		data["confinement_unavailable"] = reason.Code
		data["confinement_remedy"] = string(reason.Remedy)
		if reason.Remedy != "" {
			data["confinement_remedy_"+string(reason.Remedy)] = true
		}
		data["confinement_profile"] = reason.Profile
	}
	return &ToolReject{Code: policycode.ConfinementUnavailable, BeforeEffect: true, Data: data}
}
