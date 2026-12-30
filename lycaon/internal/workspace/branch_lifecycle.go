package workspace

import (
	"context"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/enginepaths"
)

// branchLifecycleEntry coordinates in-process branch preparation and
// reconciliation for a single job/view identity. Preparation holds are
// re-entrant so a lane owner and workspace manager can both guard the same
// preparation without blocking each other; reconciliation takes exclusive
// ownership and revalidates durable retention before settling or deleting
// either the branch tree or its metadata.
type branchLifecycleEntry struct {
	prepCount   int
	reconciling bool
	waiters     int
	changed     chan struct{}
}

var branchLifecycle = struct {
	mu      sync.Mutex
	entries map[enginepaths.BranchName]*branchLifecycleEntry
}{entries: make(map[enginepaths.BranchName]*branchLifecycleEntry)}

func (e *branchLifecycleEntry) notify() {
	if e.changed != nil {
		close(e.changed)
		e.changed = nil
	}
}

func (e *branchLifecycleEntry) waitChan() <-chan struct{} {
	if e.changed == nil {
		e.changed = make(chan struct{})
	}
	return e.changed
}

func cleanupBranchLifecycleEntry(name enginepaths.BranchName, e *branchLifecycleEntry) {
	if e.prepCount == 0 && !e.reconciling && e.waiters == 0 {
		delete(branchLifecycle.entries, name)
	}
}

// AcquireBranchPreparation guards name (both its branch tree and metadata)
// against concurrent reconciliation from the first visible provision step
// through durable publication. Nested calls for the same name within a
// preparation flow succeed without blocking.
func AcquireBranchPreparation(ctx context.Context, name enginepaths.BranchName) (func(), error) {
	name = enginepaths.BranchName(strings.TrimSpace(string(name)))
	if name == "" {
		return func() {}, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	branchLifecycle.mu.Lock()
	for {
		entry := branchLifecycle.entries[name]
		if entry == nil {
			entry = &branchLifecycleEntry{}
			branchLifecycle.entries[name] = entry
		}
		if !entry.reconciling {
			entry.prepCount++
			branchLifecycle.mu.Unlock()
			var once sync.Once
			return func() {
				once.Do(func() {
					branchLifecycle.mu.Lock()
					entry.prepCount--
					entry.notify()
					cleanupBranchLifecycleEntry(name, entry)
					branchLifecycle.mu.Unlock()
				})
			}, nil
		}
		ch := entry.waitChan()
		entry.waiters++
		branchLifecycle.mu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
			branchLifecycle.mu.Lock()
			entry.waiters--
			cleanupBranchLifecycleEntry(name, entry)
			branchLifecycle.mu.Unlock()
			return nil, ctx.Err()
		}
		branchLifecycle.mu.Lock()
		entry.waiters--
		cleanupBranchLifecycleEntry(name, entry)
	}
}

// acquireBranchReconcile waits for any in-flight preparation of name to finish
// and acquires exclusive reconciliation ownership for name.
func acquireBranchReconcile(ctx context.Context, name enginepaths.BranchName) (func(), error) {
	name = enginepaths.BranchName(strings.TrimSpace(string(name)))
	if name == "" {
		return func() {}, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	branchLifecycle.mu.Lock()
	for {
		entry := branchLifecycle.entries[name]
		if entry == nil {
			entry = &branchLifecycleEntry{}
			branchLifecycle.entries[name] = entry
		}
		if entry.prepCount == 0 && !entry.reconciling {
			entry.reconciling = true
			branchLifecycle.mu.Unlock()
			var once sync.Once
			return func() {
				once.Do(func() {
					branchLifecycle.mu.Lock()
					entry.reconciling = false
					entry.notify()
					cleanupBranchLifecycleEntry(name, entry)
					branchLifecycle.mu.Unlock()
				})
			}, nil
		}
		ch := entry.waitChan()
		entry.waiters++
		branchLifecycle.mu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
			branchLifecycle.mu.Lock()
			entry.waiters--
			cleanupBranchLifecycleEntry(name, entry)
			branchLifecycle.mu.Unlock()
			return nil, ctx.Err()
		}
		branchLifecycle.mu.Lock()
		entry.waiters--
		cleanupBranchLifecycleEntry(name, entry)
	}
}
