package sourcecatalog

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"sync"
)

type navOpenCall struct {
	done chan struct{}
	err  error
}

// navigationResources reuses one confined root descriptor. Active filesystem
// readers pin it across catalog eviction and drain; structural readers pin their
// immutable generation separately.
type navigationResources struct {
	mu       sync.Mutex
	root     *os.Root
	closing  []*os.Root
	users    int
	idle     chan struct{}
	retired  bool
	gen      uint64
	opening  *navOpenCall
	drained  chan struct{}
	openRoot func(string) (*os.Root, error)
}

func (n *navigationResources) Acquire(ctx context.Context, path string) (*os.Root, func(), error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		n.mu.Lock()
		if n.retired {
			n.mu.Unlock()
			return nil, nil, errors.New("source navigation is draining")
		}
		if n.root != nil {
			if n.users == 0 {
				n.idle = make(chan struct{})
			}
			n.users++
			root := n.root
			n.mu.Unlock()
			var once sync.Once
			return root, func() { once.Do(n.release) }, nil
		}
		if n.drained == nil {
			n.drained = make(chan struct{})
		}
		drained := n.drained
		call := n.opening
		if call == nil {
			call = &navOpenCall{done: make(chan struct{})}
			n.opening = call
			gen := n.gen
			openFn := n.openRoot
			if openFn == nil {
				openFn = os.OpenRoot
			}
			n.mu.Unlock()
			go n.runOpen(gen, path, call, openFn)
		} else {
			n.mu.Unlock()
		}
		select {
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		case <-drained:
			return nil, nil, errors.New("source navigation is draining")
		case <-call.done:
			if call.err != nil {
				return nil, nil, call.err
			}
		}
	}
}

func (n *navigationResources) runOpen(gen uint64, path string, call *navOpenCall, openFn func(string) (*os.Root, error)) {
	root, err := openFn(path)
	var discard *os.Root
	n.mu.Lock()
	if n.opening == call {
		n.opening = nil
	}
	if err == nil {
		if n.retired || n.gen != gen {
			discard = root
		} else {
			n.root = root
		}
	}
	call.err = err
	close(call.done)
	n.mu.Unlock()
	if discard != nil {
		_ = discard.Close()
	}
}

func (n *navigationResources) release() {
	var toClose []*os.Root
	n.mu.Lock()
	n.users--
	if n.users == 0 {
		toClose = n.takeClosingLocked()
		if n.retired && n.root != nil {
			toClose = append(toClose, n.root)
			n.root = nil
		}
		close(n.idle)
	}
	n.mu.Unlock()
	for _, r := range toClose {
		_ = r.Close()
	}
}

func (n *navigationResources) takeClosingLocked() []*os.Root {
	if len(n.closing) == 0 {
		return nil
	}
	closing := n.closing
	n.closing = nil
	return closing
}

// Detach clears the cached root descriptor so the next Acquire opens a fresh
// one. When no readers are active it returns the old descriptor for the caller
// to close outside store locks; otherwise the last reader closes it on release.
func (n *navigationResources) Detach() *os.Root {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.gen++
	n.opening = nil
	old := n.root
	if old == nil {
		return nil
	}
	n.root = nil
	if n.users == 0 {
		return old
	}
	n.closing = append(n.closing, old)
	return nil
}

func (n *navigationResources) Drain() (<-chan struct{}, []*os.Root) {
	var toClose []*os.Root
	var idle <-chan struct{}
	n.mu.Lock()
	if !n.retired {
		n.retired = true
		n.gen++
		n.opening = nil
		if n.drained != nil {
			close(n.drained)
		}
	}
	if n.users == 0 {
		toClose = n.takeClosingLocked()
		if n.root != nil {
			toClose = append(toClose, n.root)
			n.root = nil
		}
	} else {
		idle = n.idle
	}
	n.mu.Unlock()
	return idle, toClose
}

func closeNavigationRoots(roots []*os.Root) {
	for _, r := range roots {
		_ = r.Close()
	}
}

func (n *navigationResources) Retired() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.retired
}

func (n *navigationResources) Active() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.users > 0
}

func (s *indexStore) acquireIndex(ctx context.Context) (*sql.DB, *os.Root, func(), error) {
	db, err := openTreeDB(ctx, s.file)
	if err != nil {
		return nil, nil, nil, err
	}
	if _, err := db.ExecContext(ctx, indexSchema); err != nil {
		_ = db.Close()
		return nil, nil, nil, err
	}
	root, err := os.OpenRoot(s.root.Path)
	if err != nil {
		_ = db.Close()
		return nil, nil, nil, err
	}
	return db, root, func() { _ = root.Close(); _ = db.Close() }, nil
}
