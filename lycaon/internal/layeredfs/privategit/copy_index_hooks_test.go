package privategit

import "context"

type indexCaptureHookContext struct {
	context.Context
	hooks indexCaptureHooks
}

func (c indexCaptureHookContext) indexCaptureHooks() indexCaptureHooks { return c.hooks }

// WithIndexCaptureHooks installs changes on one copy claim only.
func WithIndexCaptureHooks(ctx context.Context, opening, opened, read func() error) context.Context {
	return indexCaptureHookContext{
		Context: ctx,
		hooks:   indexCaptureHooks{opening: opening, opened: opened, read: read},
	}
}

// WithRefCaptureHooks installs ref-packing hooks on one copy claim only.
func WithRefCaptureHooks(ctx context.Context, refOpening, refsRead func() error) context.Context {
	return indexCaptureHookContext{
		Context: ctx,
		hooks:   indexCaptureHooks{refOpening: refOpening, refsRead: refsRead},
	}
}

// WithRefDirOpeningHook installs a hook run after a refs subfolder is listed
// and before it is opened.
func WithRefDirOpeningHook(ctx context.Context, refDirOpening func(rel string) error) context.Context {
	return indexCaptureHookContext{
		Context: ctx,
		hooks:   indexCaptureHooks{refDirOpening: refDirOpening},
	}
}
