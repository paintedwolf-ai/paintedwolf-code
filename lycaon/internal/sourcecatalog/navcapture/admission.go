package navcapture

import (
	"context"
	"errors"
	"os"

	"github.com/lycaon/lycaon/internal/backgroundwork"
)

var errReadQuota = errors.New("navigation read exceeds active byte budget")

// Each goroutine owns a single grant. Never keep a CPU while blocked on
// disk or waiting for a flight, which needs that CPU itself.
type preparationPermit struct {
	build   *snapshotBuild
	request backgroundwork.Request
	release func()
}

func (b *snapshotBuild) admit(ctx context.Context, prefix string) (*preparationPermit, error) {
	lane := b.scopeID
	if lane == "" {
		lane = "navigation"
	}
	p := &preparationPermit{build: b, request: backgroundwork.Request{Key: prefix + b.key, Lane: lane, Priority: backgroundwork.PriorityProactive}}
	err := p.acquire(ctx, backgroundwork.ResourceCPU)
	return p, err
}

func (p *preparationPermit) drop() {
	if p != nil && p.release != nil {
		p.release()
		p.release = nil
	}
}

// handOff moves the grant to the goroutine that does the work p was admitted for.
func (p *preparationPermit) handOff() *preparationPermit {
	if p == nil {
		return nil
	}
	moved := *p
	p.release = nil
	return &moved
}

func (p *preparationPermit) acquire(ctx context.Context, r backgroundwork.Resource) error {
	if p == nil { // foreground lookup
		return ctx.Err()
	}
	p.drop()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	req := p.request
	req.Resources = []backgroundwork.Resource{r}
	release, err := p.build.index.broker.Acquire(ctx, req)
	if err != nil {
		return err
	}
	if ctx.Err() != nil {
		release()
		return ctx.Err()
	}
	if p.build.index.ScopeInvalidationGen(p.build.scopeID) != p.build.invalidationGen {
		release()
		return ErrScopeInvalidated
	}
	p.release = release
	return nil
}

// Keep the bounded buffer charged through both handoffs, until the caller
// releases it. Digest checks and parsing require CPU, the observation check
// also needs a disk grant.
func (p *preparationPermit) read(ctx context.Context, read func(context.Context) ([]byte, error), limit int64) (data []byte, release func(), err error) {
	if p == nil {
		data, err = read(ctx)
		return data, func() {}, err
	}
	buffer := p.build.index.newRetention()
	if err := p.acquire(ctx, backgroundwork.ResourceIO); err != nil {
		return nil, buffer.release, err
	}
	data, err = read(ctx)
	p.drop()
	switch {
	case err != nil:
		data = nil
	case int64(len(data)) > limit:
		data, err = nil, ErrSizeCapExceeded
	case !buffer.grow(int64(cap(data))):
		data, err = nil, errReadQuota
	}
	if acquireErr := p.acquire(ctx, backgroundwork.ResourceCPU); acquireErr != nil {
		return nil, buffer.release, acquireErr
	}
	return data, buffer.release, err
}

func (p *preparationPermit) stat(ctx context.Context, path string) (os.FileInfo, error) {
	if p == nil {
		return os.Stat(path)
	}
	if err := p.acquire(ctx, backgroundwork.ResourceIO); err != nil {
		return nil, err
	}
	info, err := os.Stat(path)
	if acquireErr := p.acquire(ctx, backgroundwork.ResourceCPU); acquireErr != nil {
		return nil, acquireErr
	}
	return info, err
}
