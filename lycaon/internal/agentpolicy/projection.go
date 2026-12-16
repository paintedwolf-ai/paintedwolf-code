package agentpolicy

import "context"

type readOnlyProjectionKey struct{}

// WithReadOnlyProjection marks an idle prefix projection context so policy
// index reads consume only already-published snapshots without scheduling
// background workspace surveys.
func WithReadOnlyProjection(ctx context.Context) context.Context {
	return context.WithValue(ctx, readOnlyProjectionKey{}, true)
}

// ReadOnlyProjection reports whether ctx belongs to a read-only idle prefix
// projection that must not schedule background policy index warming.
func ReadOnlyProjection(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(readOnlyProjectionKey{}).(bool)
	return v
}
