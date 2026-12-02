package modelcall

import (
	"context"
	"sync"
)

// residentPreparation carries ownership across opening decisions, prompt
// fitting, and dispatch. A wait or the native runtime can end it early.
type residentPreparation struct {
	release func()
	once    sync.Once
	done    chan struct{}
}

type residentPreparationKey struct{}

func WithResidentPreparation(ctx context.Context, release func()) context.Context {
	p := &residentPreparation{release: release, done: make(chan struct{})}
	return context.WithValue(ctx, residentPreparationKey{}, p)
}

// WithoutResidentPreparation keeps ancillary work from disposing its caller's model reference.
func WithoutResidentPreparation(ctx context.Context) context.Context {
	if !HasResidentPreparation(ctx) {
		return ctx
	}
	return context.WithValue(ctx, residentPreparationKey{}, struct{}{})
}

func HasResidentPreparation(ctx context.Context) bool {
	p, _ := ctx.Value(residentPreparationKey{}).(*residentPreparation)
	if p == nil {
		return false
	}
	select {
	case <-p.done:
		return false
	default:
		return true
	}
}

func ReleaseResidentPreparation(ctx context.Context) {
	if p, ok := ctx.Value(residentPreparationKey{}).(*residentPreparation); ok {
		p.finish()
	}
}

func (p *residentPreparation) finish() {
	p.once.Do(func() {
		p.release()
		close(p.done)
	})
}
