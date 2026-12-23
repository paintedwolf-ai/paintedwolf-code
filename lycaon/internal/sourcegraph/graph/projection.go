package graph

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"sync"

	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

type navigationKey struct{}
type navigationLease struct {
	mu                    sync.Mutex
	arena                 *arena
	size                  int64
	spent, active, closed bool
	free                  func()
}

// BeginProjection admits exactly one captured file under the same root and
// host budgets used for ordinary graph input. Release after charging any
// retained results separately. Release is safe during cancellation.
func (c *Cache) BeginProjection(ctx context.Context, rootID string, size int64, budget relation.Budget) (context.Context, func(), error) {
	if rootID == "" || ctx.Value(projectionKey{}) != nil || ctx.Value(navigationKey{}) != nil {
		return nil, nil, ErrRevoked
	}
	if size < 0 || size > MaxFileBytes {
		return nil, nil, ErrLimit
	}
	if !c.available(rootID) {
		return nil, nil, ErrRevoked
	}
	a, free, err := c.reserveProjection(ctx, rootID, size, budget, func() error { return nil })
	if err != nil {
		return nil, nil, err
	}
	if !c.available(rootID) {
		free()
		return nil, nil, ErrRevoked
	}
	l := &navigationLease{arena: a, size: size, free: free}
	return context.WithValue(ctx, navigationKey{}, l), sync.OnceFunc(l.close), nil
}

func (c *Cache) available(root string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return !c.closed && !c.retired[root]
}

func (l *navigationLease) close() {
	l.mu.Lock()
	l.closed = true
	active := l.active
	l.mu.Unlock()
	if !active {
		l.free()
	}
}

// ProjectCapture consumes the reserved syntax arena only for the verified
// bytes. Cancellation and retirement suppress publication and drain work.
func ProjectCapture(ctx context.Context, file File, src []byte, project func(context.Context) error) (err error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	l, _ := ctx.Value(navigationKey{}).(*navigationLease)
	if l == nil || project == nil || ctx.Value(projectionKey{}) != nil || l.size != file.Size || int64(len(src)) != l.size {
		return ErrRevoked
	}
	l.mu.Lock()
	if l.closed || l.spent {
		l.mu.Unlock()
		return ErrRevoked
	}
	l.spent, l.active = true, true
	l.mu.Unlock()
	defer func() {
		l.mu.Lock()
		l.active = false
		closed := l.closed
		l.mu.Unlock()
		if closed {
			l.free()
			err = ErrRevoked
		}
	}()
	sum := sha256.Sum256(src)
	if hex.EncodeToString(sum[:]) != file.Digest || !l.arena.cache.available(l.arena.root) {
		return ErrRevoked
	}
	if err := project(context.WithValue(ctx, projectionKey{}, l.arena)); err != nil {
		return err
	}
	if !l.arena.cache.available(l.arena.root) {
		return ErrRevoked
	}
	return ctx.Err()
}
