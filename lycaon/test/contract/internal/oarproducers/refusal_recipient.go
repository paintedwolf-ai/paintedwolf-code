package oarproducers

import (
	"context"
	"sync"

	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
)

// RefusalRecipient is what a delivered refusal can read of a cell. Cells that
// differ only in other axes receive the same refusal.
type RefusalRecipient struct {
	reach              hoststate.ReachKey
	mode               api.SessionMode
	posture            api.SessionPosture
	role, surface      string
	profile, exactCell string
}

// RefusalRecipient names c's own cell when its request was built by hand or
// cannot be compared, so its refusals are never shared.
func (c AuthCell) RefusalRecipient() RefusalRecipient {
	r := RefusalRecipient{role: c.Role, surface: c.SurfaceID, mode: c.Mode, posture: c.Posture, profile: c.ProfileID}
	key, exact := c.Auth.ReachKey()
	if c.IsBoundary || !exact {
		r.exactCell = c.Label
		return r
	}
	r.reach = key
	return r
}

type refusalDelivery struct {
	recipient RefusalRecipient
	rejection string
}

// ObserveRejectedToolOnce is ObserveRejectedTool, delivered once for each
// recipient and rejection, also when cells run in parallel. rejectionID must
// identify tool, args and rejection.
func (h *Harness) ObserveRejectedToolOnce(
	ctx context.Context,
	cell AuthCell,
	recipient RefusalRecipient,
	rejectionID, tool string,
	args map[string]any,
	rejection *toolrejection.ToolReject,
) DeliveredRefusalObservation {
	key := refusalDelivery{recipient: recipient, rejection: rejectionID}
	h.deliveredMu.Lock()
	observe := h.delivered[key]
	if observe == nil {
		if h.delivered == nil {
			h.delivered = map[refusalDelivery]func() DeliveredRefusalObservation{}
		}
		observe = sync.OnceValue(func() DeliveredRefusalObservation {
			return h.ObserveRejectedTool(ctx, cell, tool, args, rejection)
		})
		h.delivered[key] = observe
	}
	h.deliveredMu.Unlock()
	return observe()
}
