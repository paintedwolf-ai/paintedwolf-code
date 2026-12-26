package git

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/workscope"
)

// DefaultStatusCacheTTL bounds board and client git staleness.
const DefaultStatusCacheTTL = 2 * time.Second

const statusCacheRefreshTimeout = 30 * time.Second

// statusLoader reads the status StatusCache keeps (Manager).
type statusLoader interface {
	Status(ctx context.Context, projectDir string) (*GitStatus, error)
}

type statusCacheEntry struct {
	status   *GitStatus
	built    time.Time
	revision uint64
	stale    bool
}

// CachedStatus is one GetOrLoad result.
type CachedStatus struct {
	Status   *GitStatus
	CacheHit bool
	Revision uint64
	// ChangeSignal is why the last Invalidate happened for this dir
	// (mutation|watcher|ttl|git_host), or empty on first load.
	ChangeSignal repochange.Source
}

// StatusCache amortizes Manager.Status / porcelain cost per absolute project dir.
type StatusCache struct {
	loader statusLoader
	ttl    time.Duration
	now    func() time.Time

	mu      sync.Mutex
	entries map[string]*statusCacheEntry
	// lastSignal records the Source of the most recent Invalidate for dir.
	// A TTL miss without Invalidate is recorded as SourceTTL on the miss path.
	lastSignal map[string]repochange.Source
	// refreshing holds the dirs a background reload is running for.
	refreshing map[string]struct{}
	// generations prevents invalidated loads from publishing.
	generations map[string]uint64
	group       singleflight.Group
	revision    uint64
	refreshes   workscope.Group
}

var errStatusLoadSuperseded = errors.New("git status load superseded by invalidation")

// StatusCacheOption configures a StatusCache at construction.
type StatusCacheOption func(*StatusCache)

// NewStatusCache wraps loader (usually *Manager) with TTL + singleflight.
func NewStatusCache(loader statusLoader, opts ...StatusCacheOption) *StatusCache {
	c := &StatusCache{
		loader:      loader,
		ttl:         DefaultStatusCacheTTL,
		now:         time.Now,
		entries:     make(map[string]*statusCacheEntry),
		lastSignal:  make(map[string]repochange.Source),
		refreshing:  make(map[string]struct{}),
		generations: make(map[string]uint64),
	}
	for _, opt := range opts {
		opt(c)
	}
	return c
}

// Stop refuses new background refreshes and cancels what runs.
func (c *StatusCache) Stop() { c.refreshes.Stop() }

// Close stops background refreshes and waits for it to end.
func (c *StatusCache) Close(ctx context.Context) error {
	c.Stop()
	return c.refreshes.Wait(ctx)
}

// RegisterRepochangeObserver invalidates when refs, index, or working files
// change, until the returned release runs.
func (c *StatusCache) RegisterRepochangeObserver() (release func()) {
	if c == nil {
		return func() {}
	}
	return repochange.RegisterObserver(func(_ context.Context, ev repochange.Event) {
		if ev.Kind != repochange.HeadMoved && ev.Kind != repochange.WorktreeChanged && ev.Kind != repochange.IndexChanged {
			return
		}
		src := ev.Source
		if src == "" {
			src = repochange.SourceGitHost
		}
		c.InvalidateWithSource(ev.ProjectDir, src)
	})
}

// InvalidateWithSource marks status stale and records the change source.
func (c *StatusCache) InvalidateWithSource(dir string, source repochange.Source) {
	if c == nil {
		return
	}
	key := cacheKey(dir)
	if key == "" {
		return
	}
	if source == "" {
		source = repochange.SourceGitHost
	}
	c.mu.Lock()
	// Revalidation leaves the last snapshot available.
	if ent := c.entries[key]; ent != nil {
		ent.stale = true
	}
	c.generations[key]++
	c.lastSignal[key] = source
	c.mu.Unlock()
}

// GetOrLoad returns cached Status when fresh; otherwise singleflight-loads.
// Lazily starts the pruned worktree watcher after the first load.
func (c *StatusCache) GetOrLoad(ctx context.Context, dir string) (CachedStatus, error) {
	if c == nil || c.loader == nil {
		return CachedStatus{}, fmt.Errorf("git status cache not configured")
	}
	key := cacheKey(dir)
	if key == "" {
		st, err := c.loader.Status(ctx, dir)
		return CachedStatus{Status: st}, err
	}
	repochange.EnsureRoot(ctx, key)

	if hit, ok := c.lookup(key); ok {
		return hit, nil
	}
	// Expired entries report TTL; other misses retain the invalidation source.
	c.mu.Lock()
	if ent := c.entries[key]; ent != nil && c.now().Sub(ent.built) >= c.ttl {
		c.lastSignal[key] = repochange.SourceTTL
		ent.stale = true
	} else if _, had := c.lastSignal[key]; !had {
		c.lastSignal[key] = repochange.SourceTTL
	}
	c.mu.Unlock()

	for {
		v, err, _ := c.group.Do(key, func() (any, error) {
			if hit, ok := c.lookup(key); ok {
				return hit, nil
			}
			c.mu.Lock()
			generation := c.generations[key]
			c.mu.Unlock()
			st, err := c.loader.Status(ctx, key)
			if err != nil {
				return CachedStatus{}, err
			}
			built := c.now()
			c.mu.Lock()
			if c.generations[key] != generation {
				c.mu.Unlock()
				return CachedStatus{}, errStatusLoadSuperseded
			}
			c.revision++
			revision := c.revision
			entry := &statusCacheEntry{status: cloneStatus(st), built: built, revision: revision}
			c.entries[key] = entry
			signal := c.lastSignal[key]
			c.mu.Unlock()
			return CachedStatus{
				Status:       cloneStatus(st),
				CacheHit:     false,
				Revision:     revision,
				ChangeSignal: signal,
			}, nil
		})
		if errors.Is(err, errStatusLoadSuperseded) {
			if ctx.Err() != nil {
				return CachedStatus{}, ctx.Err()
			}
			continue
		}
		if err != nil {
			return CachedStatus{}, err
		}
		return v.(CachedStatus), nil
	}
}

// Peek returns the cached status entry for dir without triggering a refresh.
func (c *StatusCache) Peek(dir string) (CachedStatus, bool) {
	if c == nil {
		return CachedStatus{}, false
	}
	key := cacheKey(dir)
	if key == "" {
		return CachedStatus{}, false
	}
	return c.lookupAny(key)
}

// PeekOrRevalidate returns immediately and refreshes absent or stale entries.
func (c *StatusCache) PeekOrRevalidate(ctx context.Context, dir string) (CachedStatus, bool, error) {
	if c == nil || c.loader == nil {
		return CachedStatus{}, false, fmt.Errorf("git status cache not configured")
	}
	key := cacheKey(dir)
	if key == "" {
		return CachedStatus{}, false, fmt.Errorf("git status cache requires an absolute project directory")
	}
	cached, ok := c.lookupAny(key)
	if !ok {
		c.revalidate(ctx, key)
		return CachedStatus{}, false, nil
	}
	if !cached.CacheHit {
		c.revalidate(ctx, key)
	}
	return cached, true, nil
}

// revalidate bounds one detached refresh per directory.
func (c *StatusCache) revalidate(ctx context.Context, key string) {
	c.mu.Lock()
	if _, busy := c.refreshing[key]; busy {
		c.mu.Unlock()
		return
	}
	work, finish, err := c.refreshes.Begin(context.WithoutCancel(ctx))
	if err != nil {
		c.mu.Unlock()
		return
	}
	c.refreshing[key] = struct{}{}
	c.mu.Unlock()

	go func() {
		defer finish()
		ctx, cancel := context.WithTimeout(work, statusCacheRefreshTimeout)
		defer cancel()
		defer observability.GuardPanic("git.status_cache.revalidate")
		defer func() {
			c.mu.Lock()
			delete(c.refreshing, key)
			c.mu.Unlock()
		}()
		_, _ = c.GetOrLoad(ctx, key)
	}()
}

func (c *StatusCache) lookup(key string) (CachedStatus, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	ent := c.entries[key]
	if ent == nil || ent.stale || c.now().Sub(ent.built) >= c.ttl {
		return CachedStatus{}, false
	}
	return c.snapshotLocked(key, ent, true), true
}

// lookupAny returns the last value for key regardless of freshness.
func (c *StatusCache) lookupAny(key string) (CachedStatus, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	ent := c.entries[key]
	if ent == nil {
		return CachedStatus{}, false
	}
	fresh := !ent.stale && c.now().Sub(ent.built) < c.ttl
	return c.snapshotLocked(key, ent, fresh), true
}

func (c *StatusCache) snapshotLocked(key string, ent *statusCacheEntry, hit bool) CachedStatus {
	return CachedStatus{
		Status:       cloneStatus(ent.status),
		CacheHit:     hit,
		Revision:     ent.revision,
		ChangeSignal: c.lastSignal[key],
	}
}

// Roots in one repository share status and invalidation; non-repository paths key themselves.
func cacheKey(dir string) string {
	if filepath.Clean(strings.TrimSpace(dir)) == "." {
		return ""
	}
	abs := gitrepo.CanonicalDir(dir)
	if abs == "" {
		return ""
	}
	if repo, ok := gitrepo.Discover(abs); ok {
		return repo.Root
	}
	return abs
}

func cloneStatus(st *GitStatus) *GitStatus {
	if st == nil {
		return nil
	}
	cp := *st
	if st.Files != nil {
		cp.Files = append([]GitStatusEntry(nil), st.Files...)
	}
	return &cp
}

// WithStatusCacheClock sets the TTL clock.
func WithStatusCacheClock(now func() time.Time) StatusCacheOption {
	return func(c *StatusCache) {
		if now != nil {
			c.now = now
		}
	}
}
