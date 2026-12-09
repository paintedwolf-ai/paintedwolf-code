package sourcecatalog

import (
	"bytes"
	"context"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"

	"github.com/lycaon/lycaon/internal/workcount"
)

// treeLock names one of the catalog's tree-store locks. Each guards memory
// only: no filesystem call is made while it is held, so a caller that finds
// it busy waits for a map update, never for the disk.
type treeLock string

const (
	treeStoresLock    treeLock = "tree_stores"
	treeLifecycleLock treeLock = "tree_lifecycle"
	treeStoreLock     treeLock = "tree_store"
)

// treeLocks is the catalog of tree-store locks.
var treeLocks = []treeLock{treeStoresLock, treeLifecycleLock, treeStoreLock}

// treeMutex is the tree-store map lock.
type treeMutex struct{ mutex[treeStoresLockName] }

// storeMutex is one store's state lock.
type storeMutex struct{ mutex[treeStoreLockName] }

type treeStoresLockName struct{}

func (treeStoresLockName) lock() treeLock { return treeStoresLock }

type treeStoreLockName struct{}

func (treeStoreLockName) lock() treeLock { return treeStoreLock }

type mutex[N interface{ lock() treeLock }] struct{ m sync.Mutex }

func (m *mutex[N]) Lock() {
	m.m.Lock()
	var name N
	holds.acquired(name.lock())
}

func (m *mutex[N]) Unlock() {
	var name N
	holds.released(name.lock())
	m.m.Unlock()
}

func (m *mutex[N]) TryLock() bool {
	if !m.m.TryLock() {
		return false
	}
	var name N
	holds.acquired(name.lock())
	return true
}

// treeRWMutex is the lifecycle lock that orders store admission with
// retirement, fencing and clearing.
type treeRWMutex struct{ sync.RWMutex }

func (m *treeRWMutex) Lock()   { m.RWMutex.Lock(); holds.acquired(treeLifecycleLock) }
func (m *treeRWMutex) Unlock() { holds.released(treeLifecycleLock); m.RWMutex.Unlock() }
func (m *treeRWMutex) RLock()  { m.RWMutex.RLock(); holds.acquired(treeLifecycleLock) }
func (m *treeRWMutex) RUnlock() {
	holds.released(treeLifecycleLock)
	m.RWMutex.RUnlock()
}
func (m *treeRWMutex) TryRLock() bool {
	if !m.RWMutex.TryRLock() {
		return false
	}
	holds.acquired(treeLifecycleLock)
	return true
}

// lockHolds attributes tree-lock holds to goroutines while tracking is on, so
// a filesystem call made under a held tree lock is counted against that lock.
// Tracking is off in the product; tests turn it on.
type lockHolds struct {
	tracking  atomic.Bool
	mu        sync.Mutex
	held      map[uint64]map[treeLock]int
	acquires  map[treeLock]int
	fileCalls map[treeLock]int
}

var holds lockHolds

func (h *lockHolds) acquired(lock treeLock) {
	if !h.tracking.Load() {
		return
	}
	id := goroutineID()
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.held[id] == nil {
		h.held[id] = map[treeLock]int{}
	}
	h.held[id][lock]++
	h.acquires[lock]++
}

func (h *lockHolds) released(lock treeLock) {
	if !h.tracking.Load() {
		return
	}
	id := goroutineID()
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.held[id][lock] > 0 {
		h.held[id][lock]--
	}
}

// filesystemCall marks a filesystem call on the tree-store path.
func (h *lockHolds) filesystemCall() {
	if !h.tracking.Load() {
		return
	}
	id := goroutineID()
	h.mu.Lock()
	defer h.mu.Unlock()
	for lock, n := range h.held[id] {
		if n > 0 {
			h.fileCalls[lock]++
		}
	}
}

// track starts attribution and returns a stop that reports, per tree lock,
// its acquisitions and the filesystem calls made while it was held.
func (h *lockHolds) track() func() (acquires, fileCalls map[treeLock]int) {
	h.mu.Lock()
	h.held, h.acquires, h.fileCalls = map[uint64]map[treeLock]int{}, map[treeLock]int{}, map[treeLock]int{}
	h.mu.Unlock()
	h.tracking.Store(true)
	return func() (map[treeLock]int, map[treeLock]int) {
		h.tracking.Store(false)
		h.mu.Lock()
		defer h.mu.Unlock()
		return h.acquires, h.fileCalls
	}
}

// goroutineID reads the runtime's goroutine header; used only while tracking.
func goroutineID() uint64 {
	var buf [64]byte
	header := buf[:runtime.Stack(buf[:], false)]
	header = bytes.TrimPrefix(header, []byte("goroutine "))
	id, _ := strconv.ParseUint(string(header[:bytes.IndexByte(header, ' ')]), 10, 64)
	return id
}

// treeGate holds new stores back while lifecycle work does file I/O outside
// the tree locks: a root being released, generations being reclaimed, or the
// whole catalog being cleared.
type treeGate struct {
	// root is the gated root path; empty gates every root.
	root string
	// files are the gated generation files; nil gates every file of root.
	files map[string]bool
	done  chan struct{}
}

func (g *treeGate) covers(rootPath string, files ...string) bool {
	if g.root != "" && g.root != filepath.Clean(rootPath) {
		return false
	}
	if g.files == nil {
		return true
	}
	for _, file := range files {
		if g.files[file] {
			return true
		}
	}
	return false
}

// treeGates is the lifecycle work in progress, guarded by treeLifecycle.
type treeGates map[*treeGate]struct{}

// covering returns a gate a new store for rootPath and files waits behind.
func (g treeGates) covering(rootPath string, files ...string) *treeGate {
	for gate := range g {
		if gate.covers(rootPath, files...) {
			return gate
		}
	}
	return nil
}

func (g treeGates) overlapping(next *treeGate) *treeGate {
	for gate := range g {
		if gate.root == "" || next.root == "" || gate.root == next.root {
			return gate
		}
	}
	return nil
}

// lockGate waits out overlapping lifecycle work, registers gate, and returns
// with treeLifecycle held for writing; the caller unlocks it before its I/O.
func (c *TreeStores) lockGate(ctx context.Context, gate *treeGate) error {
	gate.done = make(chan struct{})
	for {
		c.treeLifecycle.Lock()
		overlapping := c.gates.overlapping(gate)
		if overlapping == nil {
			if c.gates == nil {
				c.gates = treeGates{}
			}
			c.gates[gate] = struct{}{}
			return nil
		}
		c.treeLifecycle.Unlock()
		if err := waitGate(ctx, overlapping); err != nil {
			return err
		}
	}
}

func (c *TreeStores) closeGate(gate *treeGate) {
	c.treeLifecycle.Lock()
	delete(c.gates, gate)
	c.treeLifecycle.Unlock()
	close(gate.done)
}

// waitGate waits for lifecycle work a new store must not overlap; the wait
// counts as a lock wait of the operation.
func waitGate(ctx context.Context, gate *treeGate) error {
	workcount.Waited(ctx, workcount.WaitLock)
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-gate.done:
		return nil
	}
}
