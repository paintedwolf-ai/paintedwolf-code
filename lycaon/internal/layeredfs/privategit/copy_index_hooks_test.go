package privategit

import "context"

// WithIndexCaptureHooks installs changes on one copy claim only.
func WithIndexCaptureHooks(ctx context.Context, opened, read func() error) context.Context {
	return context.WithValue(ctx, indexCaptureKey{}, indexCaptureHooks{opened: opened, read: read})
}
