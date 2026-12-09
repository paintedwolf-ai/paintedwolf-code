package discovery

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/workcount"
)

// ErrorRetryDelay spaces retries of a failed listing. A successful listing
// stays valid until Invalidate, because only a provider configuration change
// or an explicit refresh can change it. A failure has no event that announces
// recovery, so elapsed time is the one signal for retrying it.
const ErrorRetryDelay = 30 * time.Second

// Discovery work by provider: listings fetched, fresh cached listings reused,
// callers joined to a fetch in flight, and fetches that failed.
var (
	discoveryFetches   = workcount.For("model_discovery_fetches")
	discoveryCacheHits = workcount.For("model_discovery_cache_hits")
	discoveryJoins     = workcount.For("model_discovery_joins")
	discoveryErrors    = workcount.For("model_discovery_errors")
)

// Cache shares refresh work and retains the last usable model catalog.
type Cache struct {
	now func() time.Time
	// lasting keys name listings, and listing failures, that change only by
	// an event that invalidates them, so they do not expire.
	lasting func(key string) bool
	mu      sync.Mutex
	entries map[string]discoveryCacheEntry
	flights map[string]*discoveryFlight
	closed  bool
	workers sync.WaitGroup
}

type discoveryCacheEntry struct {
	models  []modelinfo.Entry
	fetched time.Time
	err     error
}

type discoveryFlight struct {
	done   chan struct{}
	cancel context.CancelFunc
	models []modelinfo.Entry
	err    error
}

// NewCache uses the wall clock when now is nil; lasting may be nil.
func NewCache(now func() time.Time, lasting func(key string) bool) *Cache {
	if now == nil {
		now = time.Now
	}
	if lasting == nil {
		lasting = func(string) bool { return false }
	}
	return &Cache{now: now, lasting: lasting, entries: make(map[string]discoveryCacheEntry), flights: make(map[string]*discoveryFlight)}
}

// Snapshot retains the last usable catalog while a failed entry is retried.
// valid reports that the entry needs no fetch.
func (c *Cache) Snapshot(key string) (models []modelinfo.Entry, present, valid bool, lastErr error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	if !ok {
		return nil, false, false, nil
	}
	return modelinfo.CloneEntries(entry.models), true, c.validLocked(key, entry), entry.err
}

// Get returns the valid catalog for key, or the error its last fetch recorded.
func (c *Cache) Get(key string) (models []modelinfo.Entry, valid bool, lastErr error) {
	models, _, valid, lastErr = c.Snapshot(key)
	if lastErr != nil {
		models = nil
	}
	return models, valid, lastErr
}

func (c *Cache) validLocked(key string, entry discoveryCacheEntry) bool {
	return c.lasting(key) || entry.err == nil || c.now().Sub(entry.fetched) < ErrorRetryDelay
}

func (c *Cache) Put(key string, models []modelinfo.Entry, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.putLocked(key, models, err)
}

func (c *Cache) putLocked(key string, models []modelinfo.Entry, err error) {
	if c.closed {
		return
	}
	if err != nil {
		models = c.entries[key].models
	}
	c.entries[key] = discoveryCacheEntry{models: modelinfo.CloneEntries(models), fetched: c.now(), err: err}
}

// Load joins one refresh; canceling a reader does not cancel other readers.
func (c *Cache) Load(ctx context.Context, key string, fetch func(context.Context) ([]modelinfo.Entry, error)) ([]modelinfo.Entry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	flight, fetching := c.start(ctx, key, fetch)
	if fetching {
		workcount.Waited(ctx, workcount.WaitDiscoveryFetch)
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-flight.done:
		return modelinfo.CloneEntries(flight.models), flight.err
	}
}

// Refresh starts at most one bounded request and returns immediately.
func (c *Cache) Refresh(ctx context.Context, key string, fetch func(context.Context) ([]modelinfo.Entry, error)) {
	if ctx.Err() == nil {
		_, _ = c.start(ctx, key, fetch)
	}
}

// start reports whether the returned flight is a fetch still running, which
// a caller then waits on.
func (c *Cache) start(ctx context.Context, key string, fetch func(context.Context) ([]modelinfo.Entry, error)) (*discoveryFlight, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return completedDiscovery(nil, context.Canceled), false
	}
	provider, _, _ := strings.Cut(key, "\x00")
	if entry, ok := c.entries[key]; ok && c.validLocked(key, entry) {
		discoveryCacheHits.Inc(provider)
		if entry.err != nil {
			return completedDiscovery(nil, entry.err), false
		}
		return completedDiscovery(entry.models, nil), false
	}
	if flight := c.flights[key]; flight != nil {
		discoveryJoins.Inc(provider)
		return flight, true
	}
	discoveryFetches.Inc(provider)
	// Discovery has provider-specific network deadlines. The cache owns its
	// lifetime so a prompt's cancellation cannot strand another caller's refresh.
	workCtx, cancel := context.WithCancel(workcount.Detached(context.WithoutCancel(ctx)))
	flight := &discoveryFlight{done: make(chan struct{}), cancel: cancel}
	c.flights[key] = flight
	c.workers.Add(1)
	go c.fetch(workCtx, key, flight, fetch)
	return flight, true
}

func completedDiscovery(models []modelinfo.Entry, err error) *discoveryFlight {
	flight := &discoveryFlight{done: make(chan struct{}), models: modelinfo.CloneEntries(models), err: err}
	close(flight.done)
	return flight
}

func (c *Cache) fetch(ctx context.Context, key string, flight *discoveryFlight, fetch func(context.Context) ([]modelinfo.Entry, error)) {
	defer c.workers.Done()
	defer flight.cancel()
	models, err := fetch(ctx)
	if err != nil && ctx.Err() == nil {
		provider, _, _ := strings.Cut(key, "\x00")
		discoveryErrors.Inc(provider)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.flights[key] == flight {
		delete(c.flights, key)
		if ctx.Err() == nil {
			c.putLocked(key, models, err)
		}
	}
	flight.models, flight.err = modelinfo.CloneEntries(models), err
	if ctx.Err() != nil {
		flight.models, flight.err = nil, ctx.Err()
	}
	close(flight.done)
}

func (c *Cache) Invalidate(providerID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	prefix := providerID + "\x00"
	for key := range c.entries {
		if key == providerID || strings.HasPrefix(key, prefix) {
			delete(c.entries, key)
		}
	}
	for key, flight := range c.flights {
		if key == providerID || strings.HasPrefix(key, prefix) {
			flight.cancel()
			delete(c.flights, key)
		}
	}
}

func (c *Cache) InvalidateAll() {
	c.mu.Lock()
	defer c.mu.Unlock()
	clear(c.entries)
	for _, flight := range c.flights {
		flight.cancel()
	}
	clear(c.flights)
}

func (c *Cache) Close(ctx context.Context) error {
	c.mu.Lock()
	c.closed = true
	for _, flight := range c.flights {
		flight.cancel()
	}
	c.mu.Unlock()
	done := make(chan struct{})
	go func() { c.workers.Wait(); close(done) }()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
