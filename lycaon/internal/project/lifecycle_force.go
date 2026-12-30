package project

import "context"

type lifecycleForceKey struct{}

// WithForcedLifecycle marks a removal the person confirmed, whose work the API
// boundary has already ended. It discards unsaved edits.
func WithForcedLifecycle(ctx context.Context) context.Context {
	return context.WithValue(ctx, lifecycleForceKey{}, true)
}

func forcedLifecycle(ctx context.Context) bool {
	forced, _ := ctx.Value(lifecycleForceKey{}).(bool)
	return forced
}
