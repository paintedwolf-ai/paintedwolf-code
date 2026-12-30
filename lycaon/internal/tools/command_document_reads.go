package tools

import "context"

type commandReadKey struct{}

// WithCommandReadObserver binds a program-local observation of native file
// inputs by absolute path. It records a read for provenance, never evidence of model delivery.
func WithCommandReadObserver(ctx context.Context, observer func(context.Context, string) error) context.Context {
	return context.WithValue(ctx, commandReadKey{}, observer)
}

func ObserveCommandFileRead(ctx context.Context, path string) error {
	if observer, ok := ctx.Value(commandReadKey{}).(func(context.Context, string) error); ok {
		return observer(ctx, path)
	}
	return nil
}
