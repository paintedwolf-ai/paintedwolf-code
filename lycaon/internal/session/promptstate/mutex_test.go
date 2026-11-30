package promptstate

import (
	"context"
	"errors"
	"sync"
	"testing"
)

func TestSessionLockReleasesIdleEntry(t *testing.T) {
	m := &MutexRegistry{}
	for _, lock := range []*Lock{m.Acquire("sess-1")} {
		if refs := lockRefCountAndRelease(lock); refs < 1 {
			t.Fatalf("lock refs = %d, want at least 1", refs)
		}
	}
	if got := m.len(); got != 0 {
		t.Fatalf("prompt mutex entries = %d, want 0", got)
	}

}

func TestSessionLockIsStableUnderConcurrency(t *testing.T) {
	m := &MutexRegistry{}
	const goroutines = 64
	got := make([]*Lock, goroutines)
	var start, done sync.WaitGroup
	start.Add(1)
	done.Add(goroutines)
	for i := range got {
		go func(idx int) {
			defer done.Done()
			start.Wait()
			got[idx] = m.Acquire("sess-1")
		}(i)
	}
	start.Done()
	done.Wait()
	for i, lock := range got {
		if lock.entry != got[0].entry {
			t.Fatalf("caller %d received a different mutex for one session", i)
		}
	}
	for _, lock := range got {
		if refs := lockRefCountAndRelease(lock); refs < 1 {
			t.Fatalf("lock refs = %d, want at least 1", refs)
		}
	}
	if got := m.len(); got != 0 {
		t.Fatalf("prompt mutex entries = %d, want 0", got)
	}
}

func lockRefCountAndRelease(lock *Lock) int {
	lock.Lock()
	refs := lock.entry.refs
	lock.Unlock()
	return refs
}

func TestPromptLockFailedTryReleasesReference(t *testing.T) {
	var state MutexRegistry
	first := state.Acquire("session")
	first.Lock()
	second := state.Acquire("session")
	if second.TryLock() {
		t.Fatal("matching prompt acquired an already-held lock")
	}
	first.Unlock()
	if got := state.len(); got != 0 {
		t.Fatalf("failed try retained %d idle lock entries", got)
	}
}

func TestCanceledPromptLockReleasesReference(t *testing.T) {
	var state MutexRegistry
	owner := state.Acquire("session")
	owner.Lock()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := state.Acquire("session").LockContext(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("lock canceled before acquisition: %v", err)
	}
	owner.Unlock()
	if got := state.len(); got != 0 {
		t.Fatalf("canceled wait retained %d idle lock entries", got)
	}
}

func (r *MutexRegistry) len() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.entries)
}
