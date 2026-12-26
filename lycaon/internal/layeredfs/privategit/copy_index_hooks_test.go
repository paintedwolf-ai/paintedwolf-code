package privategit

import "context"

// WithIndexCaptureHooks installs changes on one copy claim only.
func WithIndexCaptureHooks(ctx context.Context, opening, opened, read func() error) context.Context {
	return context.WithValue(ctx, indexCaptureKey{}, indexCaptureHooks{opening: opening, opened: opened, read: read})
}
