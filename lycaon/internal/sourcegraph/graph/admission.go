package graph

import (
	"context"
	"errors"
	"sync"

	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

const (
	MaxRootBytes = 128 << 20
	hostCapacity = 256 << 20
)

// budget bounds aggregate retained and in-flight allocations even if a caller
// supplies a larger process-wide budget shared with SQL.
type budget struct {
	mu          sync.Mutex
	external    relation.Budget
	roots       map[string]int64
	bytes, peak int64
}

func (b *budget) reserve(ctx context.Context, root string, n int64, external relation.Budget) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	b.mu.Lock()
	if n < 0 || n > MaxRootBytes-b.roots[root] || n > hostCapacity-b.bytes {
		b.mu.Unlock()
		return nil, ErrLimit
	}
	b.roots[root] += n
	b.bytes += n
	b.peak = max(b.peak, b.bytes)
	b.mu.Unlock()
	release := func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		b.bytes -= n
		b.roots[root] -= n
		if b.roots[root] == 0 {
			delete(b.roots, root)
		}
	}
	if external == nil {
		return release, nil
	}
	done, err := external.Reserve(ctx, root, n)
	if err != nil {
		release()
		return nil, err
	}
	return func() { done(); release() }, nil
}

// Eviction can free retained memory, but cannot help a separate invocation
// account. Keep hot summaries intact on SQL or parser scratch denial.
func (c *Cache) reserveTransient(ctx context.Context, root string, n int64, external relation.Budget) (func(), error) {
	release, err := c.reserve(ctx, root, n, nil)
	if err != nil || external == nil {
		return release, err
	}
	done, err := external.Reserve(ctx, root, n)
	if err != nil {
		release()
		return nil, err
	}
	return func() { done(); release() }, nil
}

func (c *Cache) reserve(ctx context.Context, root string, n int64, external relation.Budget) (func(), error) {
	for {
		done, err := c.memory.reserve(ctx, root, n, external)
		if !errors.Is(err, ErrLimit) {
			return done, err
		}
		c.mu.Lock()
		back := c.lru.Back()
		if back == nil && c.compact.Back() != nil {
			c.dropModule(c.compact.Back())
			c.mu.Unlock()
			continue
		}
		if back == nil {
			c.mu.Unlock()
			return nil, err
		}
		c.drop(back)
		c.mu.Unlock()
	}
}

// Arena reservation covers bounded source copies, syntax projection, and
// per-file analysis scratch. The pinned result has a separate charge.
func parseBytes(size int64) int64 {
	return scratchBytes(size, initialNodes(size))
}

func scratchBytes(size int64, nodes int) int64 {
	return 65536 + 4*size + int64(nodes)*nodeBytes
}

func (c *Cache) reserveResult(ctx context.Context, root string, u *unit) (func(), error) {
	return c.reserve(ctx, root, u.bytes(), c.memory.external)
}

const nodeBytes = 160
const nodeBatch = 1024

func initialNodes(size int64) int {
	return min(MaxNodes, (int(size)/(2*nodeBatch)+1)*nodeBatch)
}

type projectionKey struct{}
type arena struct {
	cache    *Cache
	root     string
	external relation.Budget
	nodes    int
	releases []func()
}

// AdmitSyntax bounds owned syntax before each batch of node copies. A parser
// may request more than the initial source-size estimate, up to MaxNodes.
// Calls are serial within a parse. A parser cannot retain this context.
func AdmitSyntax(ctx context.Context, count int) error {
	if count < 0 || count > MaxNodes {
		return ErrLimit
	}
	a, _ := ctx.Value(projectionKey{}).(*arena)
	if a == nil || count <= a.nodes {
		return ctx.Err()
	}
	limit := min(MaxNodes, ((count+nodeBatch-1)/nodeBatch)*nodeBatch)
	release, err := a.cache.reserveTransient(ctx, a.root, int64(limit-a.nodes)*nodeBytes, a.external)
	if err != nil {
		return err
	}
	a.nodes = limit
	a.releases = append(a.releases, release)
	return nil
}

// A file that cannot be parsed is not read. Reading takes no more than parsing
// does, so read runs in the room the parse was given, before the parse takes
// it: whether a view kept the bytes or has to read them again changes nothing.
func (c *Cache) reserveProjection(ctx context.Context, root string, size int64, transient relation.Budget, read func() error) (*arena, func(), error) {
	select {
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	case c.slots <- struct{}{}:
	}
	free, err := c.reserveTransient(ctx, root, parseBytes(size), transient)
	if err == nil && read != nil {
		free()
		if err = read(); err == nil {
			free, err = c.reserveTransient(ctx, root, parseBytes(size), transient)
		}
	}
	if err != nil {
		<-c.slots
		return nil, nil, err
	}
	a := &arena{cache: c, root: root, external: transient, nodes: initialNodes(size)}
	done := func() {
		for _, release := range a.releases {
			release()
		}
		free()
		<-c.slots
	}
	return a, done, nil
}
