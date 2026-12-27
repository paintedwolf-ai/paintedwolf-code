package promptrender

import (
	"context"
	"sync"

	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
)

// coordinatorRecipient is a coordinator with the projections of its state that
// kicks need beyond its own turn. They do not depend on a kick's occurrence, so
// every kick and occurrence reads the same ones.
type coordinatorRecipient struct {
	coordRep
	closeoutReader func() (prompts.Reader, error)
	// jobSettled and heldCallSettled are its authority after a command job or a
	// held call finished.
	jobSettled, heldCallSettled func() (hoststate.TurnAuthority, error)
}

func newCoordinatorRecipients(ctx context.Context, reps []coordRep) []*coordinatorRecipient {
	out := make([]*coordinatorRecipient, len(reps))
	for i, cr := range reps {
		settled := func(resources toolcontract.ResourcePresence) func() (hoststate.TurnAuthority, error) {
			return sync.OnceValues(func() (hoststate.TurnAuthority, error) {
				return hoststate.FreezeTurnAuthorityWithResources(ctx, cr.state, resources)
			})
		}
		out[i] = &coordinatorRecipient{
			coordRep:        cr,
			closeoutReader:  sync.OnceValues(func() (prompts.Reader, error) { return closeoutTurnReader(cr.state, false) }),
			jobSettled:      settled(toolcontract.ResourcePresence{CommandJobs: true}),
			heldCallSettled: settled(toolcontract.ResourcePresence{HeldCalls: true}),
		}
	}
	return out
}

// workerRecipient is a worker with the reader its closeout kicks address.
type workerRecipient struct {
	workerRep
	closeoutReader func() (prompts.Reader, error)
}

func newWorkerRecipients(reps []workerRep) []*workerRecipient {
	out := make([]*workerRecipient, len(reps))
	for i, wr := range reps {
		out[i] = &workerRecipient{
			workerRep:      wr,
			closeoutReader: sync.OnceValues(func() (prompts.Reader, error) { return workerCloseoutReader(wr.ws) }),
		}
	}
	return out
}
