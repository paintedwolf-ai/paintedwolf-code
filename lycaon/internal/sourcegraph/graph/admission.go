package graph

import (
	"context"
	"errors"
	"sync"

	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

// MaxRootBytes bounds the working memory of one reader's root.
const MaxRootBytes = 128 << 20

// budget keeps two accounts apart. What the cache retains belongs to no reader
// and has the one limit of external. What a reader works with is charged to
// that reader, so no other reader's work or cached files can refuse it.
type budget struct {
	mu          sync.Mutex
	external    relation.Budget
	roots       map[string]int64
	bytes, peak int64
}

func (b *budget) add(n int64) {
	b.bytes += n
	b.peak = max(b.peak, b.bytes)
}

func (b *budget) retain(ctx context.Context, n int64) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if n < 0 {
		return nil, ErrLimit
	}
	done := func() {}
	if b.external != nil {
		var err error
		if done, err = b.external.Reserve(ctx, "", n); err != nil {
			return nil, err
		}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.add(n)
	return func() {
		done()
		b.mu.Lock()
		defer b.mu.Unlock()
		b.bytes -= n
	}, nil
}

func (c *Cache) reserveTransient(ctx context.Context, root string, n int64, reader relation.Budget) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	b := &c.memory
	b.mu.Lock()
	if n < 0 || n > MaxRootBytes-b.roots[root] {
		b.mu.Unlock()
		return nil, ErrLimit
	}
	b.roots[root] += n
	b.add(n)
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
	if reader == nil {
		return release, nil
	}
	done, err := reader.Reserve(ctx, root, n)
	if err != nil {
		release()
		return nil, err
	}
	return func() { done(); release() }, nil
}

// retain charges what stays after its reader is done and makes room by
// dropping the entries used least recently, syntax before summaries.
func (c *Cache) retain(ctx context.Context, n int64) (func(), error) {
	for {
		done, err := c.memory.retain(ctx, n)
		if !errors.Is(err, ErrLimit) {
			return done, err
		}
		c.mu.Lock()
		switch {
		case c.lru.Len() > 0:
			c.drop(c.lru.Back())
		case c.compact.Len() > 0:
			c.dropModule(c.compact.Back())
		default:
			c.mu.Unlock()
			return nil, err
		}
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
