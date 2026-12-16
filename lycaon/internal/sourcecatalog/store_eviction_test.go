package sourcecatalog

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestTreeEvictionDoesNotWaitForAnotherRoot(t *testing.T) {
	t.Setenv("LYCAON_CONFIG_DIR", t.TempDir())
	catalog := New()
	trees := catalog.Trees
	trees.limit = 2
	t.Cleanup(func() { testutil.FailErr(t, "drain eviction fixture", catalog.Drain(context.Background())) })

	busyRoot := Root{ID: "busy", Path: t.TempDir()}
	idleRoot := Root{ID: "idle", Path: t.TempDir()}
	newRoot := Root{ID: "new", Path: t.TempDir()}
	busy, err := trees.indexStore(t.Context(), "project", busyRoot)
	testutil.FailErr(t, "open busy root store", err)
	idle, err := trees.indexStore(t.Context(), "project", idleRoot)
	testutil.FailErr(t, "open idle root store", err)

	busy.mu.Lock()
	admitted := make(chan error, 1)
	go func() {
		_, err := trees.indexStore(t.Context(), "project", newRoot)
		admitted <- err
	}()
	select {
	case err = <-admitted:
		busy.mu.Unlock()
	case <-time.After(2 * time.Second):
		busy.mu.Unlock()
		<-admitted
		t.Fatal("admitting an unrelated root waited for a busy tree store")
	}
	testutil.FailErr(t, "admit unrelated root", err)
	if busy.retired || !idle.retired {
		t.Fatalf("retired busy root = %v, idle root = %v", busy.retired, idle.retired)
	}
}

// Another root's admission makes the selected store compete for the one slot.
func evictionCandidate(t *testing.T) (*indexStore, func()) {
	t.Helper()
	t.Setenv("LYCAON_CONFIG_DIR", t.TempDir())
	catalog := New()
	catalog.Trees.limit = 1
	t.Cleanup(func() { testutil.FailErr(t, "drain eviction fixture", catalog.Drain(context.Background())) })
	admit := func() *indexStore {
		t.Helper()
		store, err := catalog.Trees.indexStore(t.Context(), "project", Root{ID: "root", Path: t.TempDir()})
		testutil.FailErr(t, "admit eviction candidate", err)
		return store
	}
	return admit(), func() { admit() }
}

func TestTreeEvictionRechecksPinAdmittedAfterSelection(t *testing.T) {
	store, evict := evictionCandidate(t)
	generation, segment, page := lifecycleGeneration(t, store, 1)
	store.mu.Lock()
	store.initializeStructureLocked()
	releases := store.installStructureLocked(generation)
	selected := treeStoreEvictableLocked(store)
	store.mu.Unlock()
	releases.run()
	if !selected {
		t.Fatal("idle store was not an eviction candidate")
	}
	// Another caller enters after selection and before retirement takes the lock.
	pin, err := store.retainGeneration(1, false)
	testutil.FailErr(t, "retain selected generation", err)
	defer pin.Release()
	evict()
	if store.retired {
		t.Fatal("eviction retired a newly pinned generation")
	}
	_, err = segment.bytes.Read(t.Context(), page&structuralOffsetMask)
	testutil.FailErr(t, "read generation protected from eviction", err)
	// The head and latest-complete snapshot own independent references. The pin
	// prevents retirement from releasing either while coordinates are active.
	if segment.refs.Load() != 2 {
		t.Fatalf("protected segment references = %d", segment.refs.Load())
	}
	pin.Release()
	evict()
	if !store.retired {
		t.Fatal("released store remained ineligible for retirement")
	}
	if _, err := segment.bytes.Read(t.Context(), page&structuralOffsetMask); !errors.Is(err, errStructuralSegmentsClosed) {
		t.Fatalf("retired segment remains readable: %v", err)
	}
	if segment.refs.Load() != 0 {
		t.Fatalf("retired segment released more than once: %d", segment.refs.Load())
	}
}

// A checkpoint coalesced into its cooldown pins nothing. Keeping its idle store
// resident would push the store bound onto roots still in use.
func TestTreeEvictionCancelsDeferredCheckpoint(t *testing.T) {
	store, evict := evictionCandidate(t)
	generation, _, _ := lifecycleGeneration(t, store, 1)
	store.mu.Lock()
	store.initializeStructureLocked()
	releases := store.installStructureLocked(generation)
	store.mu.Unlock()
	releases.run()
	store.checkpoint.mu.Lock()
	store.checkpoint.nextWrite = time.Now().Add(time.Hour)
	store.checkpoint.mu.Unlock()
	store.checkpoint.Schedule(t.Context(), store.checkpointStructure)
	deferred, _ := store.checkpoint.Status()
	if deferred == nil {
		t.Fatal("checkpoint was not deferred by its cooldown")
	}
	evict()
	store.mu.Lock()
	retired := store.retired
	store.mu.Unlock()
	if !retired {
		t.Fatal("a deferred checkpoint kept an idle store past the store bound")
	}
	select {
	case <-deferred:
	case <-t.Context().Done():
		t.Fatal("retirement left the deferred checkpoint running")
	}
	if _, err := os.Stat(store.structureFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("retired store wrote its deferred checkpoint: %v", err)
	}
}

// Review overlays write into their store between frames, when no navigation
// or pin holds it. Retiring it under an open projection would fail every later
// write with ErrExpired.
func TestTreeEvictionSkipsStoreWithOpenProjection(t *testing.T) {
	store, evict := evictionCandidate(t)
	rows, err := newProjectionRows(t.Context(), store)
	testutil.FailErr(t, "open projection rows", err)
	store.mu.Lock()
	selected := treeStoreEvictableLocked(store)
	store.mu.Unlock()
	if selected {
		t.Fatal("eviction selected a store whose projection rows are open")
	}
	evict()
	if store.retired {
		t.Fatal("eviction retired a store whose projection rows are open")
	}
	testutil.FailErr(t, "write through the open projection", rows.Release(t.Context()))
	rows.Close()
	evict()
	if !store.retired {
		t.Fatal("store stayed ineligible after its projection closed")
	}
}

// An open view reads its root between frames without pinning a generation.
// Its hold keeps the store through store-count eviction until released.
func TestTreeEvictionSkipsHeldRoot(t *testing.T) {
	t.Setenv("LYCAON_CONFIG_DIR", t.TempDir())
	catalog := New()
	t.Cleanup(func() { testutil.FailErr(t, "drain catalog", catalog.Drain(context.Background())) })
	held := Root{ID: "held", Path: t.TempDir()}
	release, err := catalog.Trees.HoldRoot(t.Context(), "project", held)
	testutil.FailErr(t, "hold root", err)
	store, err := catalog.Trees.indexStore(t.Context(), "project", held)
	testutil.FailErr(t, "resolve held store", err)
	churn := func(prefix string) {
		for i := range catalog.Trees.limit + 4 {
			_, err := catalog.Trees.indexStore(t.Context(), "project", Root{ID: fmt.Sprintf("%s-%d", prefix, i), Path: t.TempDir()})
			testutil.FailErr(t, "open another root", err)
		}
	}
	churn("while-held")
	store.mu.Lock()
	retired := store.retired
	store.mu.Unlock()
	if retired {
		t.Fatal("eviction retired a held root")
	}
	release()
	release()
	churn("after-release")
	store.mu.Lock()
	retired = store.retired
	store.mu.Unlock()
	if !retired {
		t.Fatal("released root stayed resident past the store bound")
	}
}
