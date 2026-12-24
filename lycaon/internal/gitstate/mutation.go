package gitstate

import "context"

// Mutation describes a live Git effect just before it runs.
type Mutation struct {
	Dir string
	// Paths names the files the effect can change, relative to Dir.
	Paths []string
	// Unsaved are the Paths whose present text no commit holds.
	Unsaved []string
}

// MutationObserver brackets a live Git effect while its repository lease is held.
// Finishing records observations even when execution failed or was canceled.
type MutationObserver func(context.Context, Mutation) (func(context.Context) error, error)

type mutationObserverKey struct{}

func WithMutationObserver(ctx context.Context, observer MutationObserver) context.Context {
	return context.WithValue(ctx, mutationObserverKey{}, observer)
}

func BeginMutation(ctx context.Context, mutation Mutation) (func(context.Context) error, error) {
	if observer, ok := ctx.Value(mutationObserverKey{}).(MutationObserver); ok {
		return observer(ctx, mutation)
	}
	return func(context.Context) error { return nil }, nil
}
