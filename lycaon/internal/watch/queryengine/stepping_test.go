package queryengine

import "context"

// StepScheduler runs one fair round over the pending subscriptions, one after
// the other.
func (e *Engine) StepScheduler(ctx context.Context) int {
	picked := e.live.takeTurns()
	for _, sub := range picked {
		e.takeTurn(ctx, sub)
	}
	return len(picked)
}

// offeredTo is an arbiter that hands every fire on and keeps none.
type offeredTo func(DeliveryEnvelope) error

var _ PresentationArbiter = offeredTo(nil)

func (o offeredTo) Present(_ context.Context, _ string, env DeliveryEnvelope) error { return o(env) }

func (o offeredTo) Hold(context.Context, DeliveryEnvelope) (func(), bool) { return func() {}, true }

func (o offeredTo) ForgetWithdrawn(context.Context, string) {}

func (o offeredTo) LookAgain(string) {}

func (o offeredTo) OnRelease(func(string)) {}
