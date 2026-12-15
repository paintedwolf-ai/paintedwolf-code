package howlparse

import (
	"context"
	"crypto/sha256"
	"sync"

	"github.com/lycaon/lycaon/internal/howl/graph"
	"github.com/lycaon/lycaon/internal/repomap"
	ts "github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars"
)

type projection struct {
	syntax    graph.Syntax
	tags      []ts.Tag
	hasTagger bool
}
type workKey struct {
	grammar, version string
	digest           [32]byte
}
type request struct {
	done    chan struct{}
	waiters int
	cancel  context.CancelFunc
	result  projection
	err     error
}
type flights struct {
	mu      sync.Mutex
	pending map[workKey]*request
}
type flightKey struct{}

// Scope allows concurrent host tag readers and graph readers to share the
// exact same parse. It holds no completed trees, source buffers or projections.
func (p *Parser) Scope(ctx context.Context) context.Context {
	ctx = context.WithValue(ctx, flightKey{}, &flights{pending: make(map[workKey]*request)})
	return repomap.WithTagSource(ctx, func(ctx context.Context, e grammars.LangEntry, b []byte) ([]ts.Tag, bool, error) {
		if e.Name == "markdown" || len(b) > graph.MaxFileBytes {
			return nil, false, nil
		}
		r, err := p.shared(ctx, e, b)
		return r.tags, r.hasTagger, err
	})
}

func (p *Parser) shared(ctx context.Context, e grammars.LangEntry, b []byte) (projection, error) {
	if err := ctx.Err(); err != nil {
		return projection{}, err
	}
	f, _ := ctx.Value(flightKey{}).(*flights)
	if f == nil {
		return p.project(ctx, e, b)
	}
	k := workKey{e.Name, p.Version(), sha256.Sum256(b)}
	f.mu.Lock()
	w := f.pending[k]
	owner := w == nil
	if owner {
		shared, cancel := context.WithCancel(context.WithoutCancel(ctx))
		w = &request{done: make(chan struct{}), cancel: cancel}
		f.pending[k] = w
		// The first waiter can leave before other readers finish.
		data := append([]byte(nil), b...)
		go func() {
			defer cancel()
			w.result, w.err = p.project(shared, e, data)
			f.mu.Lock()
			if f.pending[k] == w {
				delete(f.pending, k)
			}
			close(w.done)
			f.mu.Unlock()
		}()
	}
	w.waiters++
	f.mu.Unlock()
	select {
	case <-w.done:
		return w.result, w.err
	case <-ctx.Done():
		f.mu.Lock()
		w.waiters--
		if w.waiters == 0 && f.pending[k] == w {
			delete(f.pending, k)
			w.cancel()
		}
		last := w.waiters == 0
		f.mu.Unlock()
		// The owner lends the parse its projection reservation.
		if last || owner {
			<-w.done
		}
		return projection{}, ctx.Err()
	}
}
