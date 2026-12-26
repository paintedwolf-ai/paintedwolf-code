package git

import (
	"container/list"
	"context"
	"sync"

	"github.com/lycaon/lycaon/internal/sharedcall"
)

const immutableCacheBytes = 32 << 20
const immutableEntryBytes = 4 << 20

type immutableEntry[T any] struct {
	key   string
	value T
	bytes int
}

// Resolved object keys share immutable values; callers copy projections.
type immutableCache[T any] struct {
	mu      sync.Mutex
	entries map[string]*list.Element
	order   list.List
	bytes   int
	flights map[string]*immutableFlight[T]
}

func (c *immutableCache[T]) getLocked(key string) (T, bool) {
	if item := c.entries[key]; item != nil {
		c.order.MoveToFront(item)
		return item.Value.(immutableEntry[T]).value, true
	}
	var zero T
	return zero, false
}

func (c *immutableCache[T]) putLocked(key string, value T, bytes int) {
	if bytes <= 0 || bytes > immutableEntryBytes {
		return
	}
	if c.entries == nil {
		c.entries = make(map[string]*list.Element)
	}
	if item := c.entries[key]; item != nil {
		c.bytes -= item.Value.(immutableEntry[T]).bytes
		c.order.Remove(item)
	}
	c.entries[key] = c.order.PushFront(immutableEntry[T]{key, value, bytes})
	c.bytes += bytes
	for c.bytes > immutableCacheBytes || len(c.entries) > 128 {
		last := c.order.Back()
		entry := last.Value.(immutableEntry[T])
		delete(c.entries, entry.key)
		c.bytes -= entry.bytes
		c.order.Remove(last)
	}
}

type immutableFlight[T any] struct{ read *sharedcall.Call[T] }

// load returns the cached value for key, or joins the read that is acquiring it.
// The read ends when its last caller leaves.
func (c *immutableCache[T]) load(ctx context.Context, key string, read func(context.Context) (T, int, error)) (T, string, error) {
	var zero T
	if err := ctx.Err(); err != nil {
		return zero, "canceled", err
	}
	c.mu.Lock()
	if value, ok := c.getLocked(key); ok {
		c.mu.Unlock()
		return value, "hit", nil
	}
	flight, disposition := c.flights[key], "shared"
	if flight == nil || !flight.read.Join() {
		disposition = "miss"
		if c.flights == nil {
			c.flights = make(map[string]*immutableFlight[T])
		}
		flight = &immutableFlight[T]{}
		c.flights[key] = flight
		flight.read = sharedcall.Start(ctx, func(ctx context.Context) (T, error) {
			return c.acquire(ctx, key, flight, read)
		})
	}
	c.mu.Unlock()
	value, err := flight.read.Wait(ctx)
	if err != nil {
		return zero, disposition, err
	}
	return value, disposition, nil
}

func (c *immutableCache[T]) acquire(ctx context.Context, key string, flight *immutableFlight[T], read func(context.Context) (T, int, error)) (T, error) {
	defer func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.flights[key] == flight {
			delete(c.flights, key)
		}
	}()
	value, bytes, err := read(ctx)
	if err == nil {
		err = ctx.Err()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err == nil && c.flights[key] == flight {
		c.putLocked(key, value, bytes)
	}
	return value, err
}
