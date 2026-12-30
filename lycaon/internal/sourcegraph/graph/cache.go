package graph

import (
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"sync"

	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

type key struct {
	root, visibility, parser string
	file                     File
}

// summaryKey names a module summary: its syntax and the module name its
// qualified names were built under.
type summaryKey struct {
	key
	module string
}

type entry struct {
	module  *moduleSummary
	summary *declarationSummary
	key     key
	data    *unit
	release func()
	refs    int
}
type work struct {
	done       chan struct{}
	callerDone <-chan struct{}
	cancel     context.CancelFunc
	users      int
	item       *entry
	err        error
}

// Cache shares immutable syntax only. Import bindings, negative lookups and
// evidence coverage are derived independently for each pinned inventory.
type Cache struct {
	residentSyntax int64
	modules        map[summaryKey]*list.Element
	compact        list.List
	mu             sync.Mutex
	lru            list.List
	byKey          map[key]*list.Element
	pending        map[key]*work
	retired        map[string]bool
	closed         bool
	memory         budget
	slots          chan struct{}
	stats          Stats
}

type Stats struct {
	ModuleHits, ModuleMisses, ModuleEvicted, SyntaxVisited, InputBytes, GraphVisited uint64
	DeclarationHits                                                                  uint64
	Hits, Misses, Joined, Evicted                                                    uint64
	Bytes, HighWater                                                                 int64
}

func NewCacheWithBudget(b relation.Budget) *Cache {
	return &Cache{modules: make(map[summaryKey]*list.Element),
		byKey: make(map[key]*list.Element), pending: make(map[key]*work),
		retired: make(map[string]bool), memory: budget{external: b, roots: make(map[string]int64)}, slots: make(chan struct{}, MaxWorkers),
	}
}

func (c *Cache) Stats() Stats {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.stats
	c.memory.mu.Lock()
	s.Bytes, s.HighWater = c.memory.bytes, c.memory.peak
	c.memory.mu.Unlock()
	return s
}

func (c *Cache) has(k key) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.byKey[k] != nil
}

func (c *Cache) pin(k key) *entry {
	if e := c.byKey[k]; e != nil {
		c.lru.MoveToFront(e)
		c.stats.Hits++
		item := e.Value.(*entry)
		item.refs++
		return item
	}
	return nil
}

func (c *Cache) unpin(e *entry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e.drop()
}

func (e *entry) drop() {
	e.refs--
	if e.refs == 0 {
		e.release()
	}
}

func (c *Cache) get(ctx context.Context, k key, p Parser, v View, transient relation.Budget) (*entry, error) {
	id := v.Identity()
	item, err := c.acquire(ctx, k, p, v, transient)
	if !errors.Is(err, errCallerCanceled) && !errors.Is(err, errCallerLimit) {
		return item, err
	}
	// The initiating reader's analysis scope or transient limit ended while a
	// different authorized reader was waiting. Reacquire once using that
	// reader's context, budget, view, and a new file validation and digest check.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if id != v.Identity() || id.RootID != k.root || id.Visibility != k.visibility || p.Version() != k.parser {
		return nil, ErrRevoked
	}
	if err := v.Validate(ctx); err != nil {
		return nil, err
	}
	item, err = c.acquire(ctx, k, p, v, transient)
	if errors.Is(err, errCallerCanceled) {
		return nil, errParse
	}
	if errors.Is(err, errCallerLimit) {
		return nil, ErrLimit
	}
	return item, err
}

func (c *Cache) acquire(ctx context.Context, k key, p Parser, v View, transient relation.Budget) (*entry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if k.file.Size < 0 || k.file.Size > MaxFileBytes {
		return nil, ErrLimit
	}
	if err := validateFile(ctx, v, k.file); err != nil {
		return nil, err
	}
	c.mu.Lock()
	if c.closed || c.retired[k.root] {
		c.mu.Unlock()
		return nil, ErrRevoked
	}
	hit := c.pin(k)
	w := c.pending[k]
	if w != nil {
		w.users++
		c.stats.Joined++
	}
	c.mu.Unlock()
	var err error
	parsedBySelf := false
	switch {
	case hit != nil:
	case w != nil:
		hit, err = c.wait(ctx, k, w, true)
	default:
		hit, parsedBySelf, err = c.read(ctx, k, p, v, transient)
	}
	if err != nil {
		return nil, err
	}
	if !parsedBySelf {
		err = c.admitResident(ctx, k.root, hit.data.scratch, transient)
	}
	if err == nil {
		err = validateFile(ctx, v, k.file)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.retired[k.root] {
		err = ErrRevoked
	}
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		hit.drop()
		return nil, err
	}
	return hit, nil
}

// A resident unit or summary is admitted against the caller's account with
// the parse's real need, so whether a statement keeps a file never depends on
// what earlier statements cached. Nothing is allocated, so nothing is evicted.
func (c *Cache) admitResident(ctx context.Context, root string, need int64, transient relation.Budget) error {
	if transient == nil || need <= 0 {
		return nil
	}
	release, err := transient.Reserve(ctx, root, need)
	if err != nil {
		return err
	}
	release()
	return nil
}

// Read through the caller's view. Transfer only immutable bytes and the
// allocation reservation to shared work, never an editor lease or path.
// Returns parsedBySelf=true only when this caller ran the parse under its own
// transient budget.
func (c *Cache) read(ctx context.Context, k key, p Parser, v View, transient relation.Budget) (*entry, bool, error) {
	a, done, err := c.reserveProjection(ctx, k.root, k.file.Size, transient)
	if err != nil {
		return nil, false, err
	}
	data, err := v.Read(ctx, k.file)
	if err != nil {
		done()
		return nil, false, err
	}
	sum := sha256.Sum256(data)
	if int64(len(data)) != k.file.Size || hex.EncodeToString(sum[:]) != k.file.Digest {
		done()
		return nil, false, ErrRevoked
	}
	if err := ctx.Err(); err != nil {
		done()
		return nil, false, err
	}
	c.mu.Lock()
	if c.closed || c.retired[k.root] {
		c.mu.Unlock()
		done()
		return nil, false, ErrRevoked
	}
	if item := c.pin(k); item != nil {
		c.mu.Unlock()
		done()
		return item, false, nil
	}
	w := c.pending[k]
	joined := w != nil
	if w == nil {
		shared, cancel := context.WithCancel(context.WithoutCancel(ctx))
		w = &work{callerDone: ctx.Done(), done: make(chan struct{}), cancel: cancel}
		c.pending[k] = w
		c.stats.Misses++
		go c.run(context.WithValue(shared, projectionKey{}, a), k, w, p, append([]byte(nil), data...), done)
	} else {
		c.stats.Joined++
		done()
	}
	w.users++
	c.mu.Unlock()
	item, err := c.wait(ctx, k, w, joined)
	return item, !joined, err
}

func (c *Cache) wait(ctx context.Context, k key, w *work, joined bool) (*entry, error) {
	select {
	case <-w.done:
		if errors.Is(w.err, errCallerCanceled) {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if !joined {
				return nil, errParse
			}
		}
		if errors.Is(w.err, errCallerLimit) {
			if !joined {
				return nil, ErrLimit
			}
			return nil, errCallerLimit
		}
		return w.item, w.err
	case <-ctx.Done():
		c.mu.Lock()
		w.users--
		if w.item != nil {
			w.item.drop()
		}
		if w.users == 0 && c.pending[k] == w {
			delete(c.pending, k)
			w.cancel()
		}
		last := w.users == 0
		c.mu.Unlock()
		if last {
			<-w.done
		}
		return nil, ctx.Err()
	}
}

func (c *Cache) run(ctx context.Context, k key, w *work, p Parser, data []byte, done func()) {
	defer w.cancel()
	defer close(w.done)
	defer done()
	u, err := parseUnit(ctx, k, p, data)
	if a, _ := ctx.Value(projectionKey{}).(*arena); a != nil && u != nil {
		u.scratch = scratchBytes(k.file.Size, a.nodes)
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		select {
		case <-w.callerDone:
			err = errCallerCanceled
		default:
			err = errParse
		}
	}
	var release func()
	if err == nil {
		release, err = c.reserveResult(ctx, k.root, u)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pending[k] != w || c.closed || c.retired[k.root] {
		if release != nil {
			release()
		}
		w.err = ErrRevoked
		return
	}
	delete(c.pending, k)
	w.err = err
	if err == nil {
		w.item = &entry{key: k, data: u, refs: w.users + 1, release: release}
		c.byKey[k] = c.lru.PushFront(w.item)
		c.residentSyntax += u.bytes()
	}
}

func (c *Cache) drop(e *list.Element) {
	item := c.lru.Remove(e).(*entry)
	c.residentSyntax -= item.data.bytes()
	item.drop()
	delete(c.byKey, item.key)
	c.stats.Evicted++
}

// Revoke permanently retires this incarnation. IDs cannot be reused.
func (c *Cache) Revoke(root string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.retired[root] = true
	c.discard(root)
}

// Close prevents new admissions, cancels pending parses and drops cache
// leases. Live readers retain their own charges until they release.
func (c *Cache) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	c.discard("")
	return nil
}
func (c *Cache) discard(root string) {
	for k, e := range c.byKey {
		if c.closed || k.root == root {
			c.drop(e)
		}
	}
	for k, e := range c.modules {
		if c.closed || k.root == root {
			c.dropModule(e)
		}
	}
	for k, w := range c.pending {
		if c.closed || k.root == root {
			w.cancel()
			delete(c.pending, k)
		}
	}
}

var errCallerCanceled = errors.New("source parse caller canceled")
var errCallerLimit = errors.New("source parse caller limit")
var errParse = errors.New("source parse unavailable")

func parseUnit(ctx context.Context, k key, p Parser, data []byte) (*unit, error) {
	syn, err := p.Parse(ctx, k.file, data)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if p.Version() != k.parser {
		return nil, ErrRevoked
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return nil, err
	}
	if errors.Is(err, errCallerLimit) {
		return nil, err
	}
	if errors.Is(err, ErrLimit) {
		return nil, ErrLimit
	}
	if err != nil {
		return nil, errParse
	}
	if err := AdmitSyntax(ctx, len(syn.Nodes)); err != nil {
		return nil, err
	}
	return compact(k.file, data, syn)
}
