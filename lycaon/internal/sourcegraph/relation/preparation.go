package relation

import "context"

type preparationKey struct{}

// PreparationFn runs shared preparation whose duration does not count against
// the current statement's own time limit while still honoring caller
// cancellation.
type PreparationFn func(ctx context.Context, fn func(context.Context) error) error

// WithPreparation binds a statement-clock pause handler to ctx.
func WithPreparation(ctx context.Context, run PreparationFn) context.Context {
	if run == nil {
		return ctx
	}
	return context.WithValue(ctx, preparationKey{}, run)
}

// RunPreparation executes fn with the statement's own clock paused when one is
// active on ctx, preserving caller cancellation.
func RunPreparation(ctx context.Context, fn func(context.Context) error) error {
	if run, ok := ctx.Value(preparationKey{}).(PreparationFn); ok && run != nil {
		return run(ctx, fn)
	}
	return fn(ctx)
}
