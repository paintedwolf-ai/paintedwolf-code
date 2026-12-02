package nativegen

import (
	"context"
	"errors"

	"github.com/lycaon/lycaon/internal/inference"
)

func (p *Runtime) acquire(ctx context.Context) (context.Context, func(), error) {
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(p.lifetime, cancel)
	p.admissionMu.Lock()
	p.foreground++
	if p.preparationCancel != nil {
		p.preparationCancel()
	}
	p.admissionMu.Unlock()
	finish := func(acquired bool) {
		stop()
		cancel()
		p.admissionMu.Lock()
		p.foreground--
		if acquired {
			p.gate <- struct{}{}
		}
		p.admissionMu.Unlock()
	}
	select {
	case <-ctx.Done():
		finish(false)
		return nil, nil, ctx.Err()
	case <-p.gate:
		if p.lifetime.Err() != nil || ctx.Err() != nil {
			finish(true)
			return nil, nil, context.Canceled
		}
		return ctx, func() { finish(true) }, nil
	}
}

func (p *Runtime) acquirePreparation(ctx context.Context) (context.Context, func(), bool) {
	p.admissionMu.Lock()
	defer p.admissionMu.Unlock()
	if ctx.Err() != nil || p.lifetime.Err() != nil || p.foreground > 0 || p.preparationCancel != nil {
		return nil, nil, false
	}
	select {
	case <-p.gate:
	default:
		return nil, nil, false
	}
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(p.lifetime, cancel)
	p.preparationCancel = cancel
	return ctx, func() {
		stop()
		cancel()
		p.admissionMu.Lock()
		p.preparationCancel = nil
		p.gate <- struct{}{}
		p.admissionMu.Unlock()
	}, true
}

var ErrBackgroundBusy = errors.New("native generation: background work yielded to a foreground request")

func (p *Runtime) acquireRequest(ctx context.Context, priority inference.Priority) (context.Context, func(), error) {
	if priority != inference.Background {
		return p.acquire(ctx)
	}
	work, release, ok := p.acquirePreparation(ctx)
	if ok {
		return work, release, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if err := p.lifetime.Err(); err != nil {
		return nil, nil, err
	}
	return nil, nil, ErrBackgroundBusy
}
