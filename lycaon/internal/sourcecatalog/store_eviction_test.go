package sourcecatalog

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/backgroundwork"
	"github.com/lycaon/lycaon/internal/fspath"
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

// installEvictionGeneration publishes a complete root listing on store.
func installEvictionGeneration(t *testing.T, store *indexStore) {
	t.Helper()
	generation, _, _ := lifecycleGeneration(t, store, 1)
	store.mu.Lock()
	store.initializeStructureLocked()
	releases := store.installStructureLocked(generation)
	store.mu.Unlock()
	releases.run()
}

func storeRetired(store *indexStore) bool {
	store.mu.Lock()
	defer store.mu.Unlock()
	return store.retired
}

// requireNoReplacementScratch fails when an interrupted replacement left its
// temporary file beside the checkpoint.
func requireNoReplacementScratch(t *testing.T, store *indexStore) {
	t.Helper()
	entries, err := os.ReadDir(filepath.Dir(store.structureFile))
	testutil.FailErr(t, "list checkpoint directory", err)
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".") && strings.HasSuffix(entry.Name(), ".tmp") {
			t.Fatalf("interrupted checkpoint left %q", entry.Name())
		}
	}
}

// A checkpoint coalesced into its cooldown pins nothing. Keeping its idle store
// resident would push the store bound onto roots still in use.
func TestTreeEvictionCancelsCooldownCheckpoint(t *testing.T) {
	store, evict := evictionCandidate(t)
	installEvictionGeneration(t, store)
	store.checkpoint.Schedule(t.Context(), store.checkpointStructure)
	if first, _ := store.checkpoint.Status(); first != nil {
		testutil.AwaitClosed(t, "first checkpoint settles", first)
	}
	_, err := store.checkpoint.Status()
	testutil.FailErr(t, "first checkpoint", err)
	written, err := os.ReadFile(store.structureFile)
	testutil.FailErr(t, "read first checkpoint", err)

	// The write just made starts the cooldown, so the next request waits.
	store.checkpoint.Schedule(t.Context(), store.checkpointStructure)
	deferred, _ := store.checkpoint.Status()
	if deferred == nil {
		t.Fatal("checkpoint was not deferred by its cooldown")
	}
	evict()
	if !storeRetired(store) {
		t.Fatal("a deferred checkpoint kept an idle store past the store bound")
	}
	testutil.AwaitClosed(t, "retirement ends the deferred checkpoint", deferred)
	after, err := os.ReadFile(store.structureFile)
	testutil.FailErr(t, "read checkpoint after retirement", err)
	if !bytes.Equal(after, written) {
		t.Fatal("retirement changed the last written checkpoint")
	}
	requireNoReplacementScratch(t, store)
}

// A write in progress holds its I/O grant and a pin on the generation it
// copies. Eviction must wait for it rather than retire the store under it.
func TestTreeEvictionWaitsForCheckpointWriteInProgress(t *testing.T) {
	store, evict := evictionCandidate(t)
	installEvictionGeneration(t, store)
	// The writer compares fingerprints under the scheduler lock after taking
	// its pin, so holding that lock stops it mid-write.
	store.checkpoint.mu.Lock()
	type result struct {
		written bool
		err     error
	}
	finished := make(chan result, 1)
	go func() {
		written, err := store.checkpointStructure(t.Context())
		finished <- result{written, err}
	}()
	testutil.WaitFor(t, "the write pins its generation", func() bool {
		store.mu.Lock()
		defer store.mu.Unlock()
		return len(store.pins.held) > 0
	})
	evict()
	retiredDuringWrite := storeRetired(store)
	store.checkpoint.mu.Unlock()
	if retiredDuringWrite {
		t.Fatal("eviction retired a store whose checkpoint write was in progress")
	}
	done := testutil.Receive(t, "the write finishes", finished)
	testutil.FailErr(t, "checkpoint write", done.err)
	if !done.written {
		t.Fatal("the held write did not write its checkpoint")
	}
	requireNoReplacementScratch(t, store)
	evict()
	if !storeRetired(store) {
		t.Fatal("the store stayed resident after its write finished")
	}
}

// A write canceled while it waits for I/O admission holds no pin, so eviction
// may retire its store. The last written checkpoint must survive whole, and the
// next store for the root must restore from it and reconcile to the tree a cold
// engine lists.
func TestTreeEvictionCancelsQueuedCheckpointAndRestoresTheLastWrite(t *testing.T) {
	t.Setenv("LYCAON_CONFIG_DIR", t.TempDir())
	rootPath := t.TempDir()
	for _, rel := range []string{"src/a.txt", "src/deep/b.txt", "other/c.txt"} {
		writeIndexFile(t, rootPath, rel, "content")
	}
	watchRestoreRoot(t, rootPath)
	dirs := []string{".", "src", "src/deep", "other"}
	catalog := New()
	catalog.Trees.treeDir = t.TempDir()
	catalog.Trees.limit = 1
	broker := backgroundwork.New(map[backgroundwork.Resource]backgroundwork.Limits{
		backgroundwork.ResourceDirectory: {Total: 8, PerLane: 4},
		backgroundwork.ResourceMetadata:  {Total: 4, PerLane: 1},
		backgroundwork.ResourceIO:        {Total: 1},
		backgroundwork.ResourceCPU:       {Total: 2},
	})
	catalog.Trees.broker = broker
	t.Cleanup(func() { testutil.FailErr(t, "drain eviction catalog", catalog.Drain(context.Background())) })
	root := Root{ID: "queued-checkpoint", Path: rootPath}
	testutil.FailErr(t, "start inventory", catalog.Directories.WarmNavigation(t.Context(), "p", root))
	testutil.FailErr(t, "await inventory", catalog.Directories.AwaitNavigation(t.Context(), "p", root))
	store, err := catalog.Trees.indexStore(t.Context(), "p", root)
	testutil.FailErr(t, "open store", err)
	testutil.WaitFor(t, "every directory listing records its stamp", func() bool {
		for _, dir := range dirs {
			observation, err := store.readObservation(t.Context(), dir)
			testutil.FailErr(t, "read observation", err)
			if !observation.Stamp.Known {
				return false
			}
		}
		return true
	})
	// Publication may already have checkpointed this tree; either way the file
	// on disk is then the head's.
	if active, _ := store.checkpoint.Status(); active != nil {
		testutil.AwaitClosed(t, "the publication checkpoint settles", active)
	}
	_, err = store.checkpointStructure(t.Context())
	testutil.FailErr(t, "write checkpoint", err)
	checkpoint, err := loadStructuralCheckpoint(t.Context(), store, true)
	testutil.FailErr(t, "load checkpoint", err)
	before := make(map[string]DirectoryObservation, len(dirs))
	for _, dir := range dirs {
		record, found, err := checkpoint.directories.Get(t.Context(), dir)
		testutil.FailErr(t, "read checkpointed directory", err)
		if !found {
			t.Fatalf("checkpoint omitted %q", dir)
		}
		before[dir] = record.observation
	}
	checkpoint.close()

	hold, err := broker.Acquire(t.Context(), backgroundwork.Request{Key: "hold-io", Resources: []backgroundwork.Resource{backgroundwork.ResourceIO}})
	testutil.FailErr(t, "hold checkpoint I/O capacity", err)
	// No checkpoint write can start or be in flight while the hold lasts.
	checkpointed, err := os.ReadFile(store.structureFile)
	testutil.FailErr(t, "read checkpoint", err)
	store.checkpoint.schedule(t.Context(), store.checkpointStructure, true)
	queued, _ := store.checkpoint.Status()
	if queued == nil {
		t.Fatal("the urgent checkpoint did not start")
	}
	testutil.WaitFor(t, "the write waits for I/O admission", func() bool {
		store.checkpoint.mu.Lock()
		defer store.checkpoint.mu.Unlock()
		return !store.checkpoint.pending
	})
	_, err = catalog.Trees.indexStore(t.Context(), "p", Root{ID: "other", Path: t.TempDir()})
	testutil.FailErr(t, "admit another root", err)
	if !storeRetired(store) {
		t.Fatal("a write waiting for I/O admission kept its store resident")
	}
	testutil.AwaitClosed(t, "retirement cancels the queued write", queued)
	hold()
	after, err := os.ReadFile(store.structureFile)
	testutil.FailErr(t, "read checkpoint after cancellation", err)
	if !bytes.Equal(after, checkpointed) {
		t.Fatal("the canceled write changed the last checkpoint")
	}
	requireNoReplacementScratch(t, store)

	// One directory changes while the root has no store.
	otherDir := filepath.Join(rootPath, "other")
	testutil.WaitFor(t, "the changed directory's stamp moves past the checkpoint", func() bool {
		added := filepath.Join(otherDir, "d.txt")
		if err := os.Remove(added); err != nil && !os.IsNotExist(err) {
			testutil.FailErr(t, "remove the added file", err)
		}
		testutil.FailErr(t, "add a file while the root is retired", os.WriteFile(added, []byte("content"), 0o600))
		info, err := os.Stat(otherDir)
		testutil.FailErr(t, "stat the changed directory", err)
		return fspath.ObserveFile(info) != before["other"].Stamp
	})

	testutil.FailErr(t, "restart inventory", catalog.Directories.WarmNavigation(t.Context(), "p", root))
	testutil.FailErr(t, "await restarted inventory", catalog.Directories.AwaitNavigation(t.Context(), "p", root))
	successor, err := catalog.Trees.indexStore(t.Context(), "p", root)
	testutil.FailErr(t, "open successor store", err)
	if successor == store {
		t.Fatal("the retired store was reused")
	}
	for _, dir := range []string{".", "src", "src/deep"} {
		observation, err := successor.readObservation(t.Context(), dir)
		testutil.FailErr(t, "read restored observation", err)
		if observation.Sequence != before[dir].Sequence || observation.Entries != before[dir].Entries {
			t.Fatalf("successor relisted unchanged %q instead of restoring it: %+v, checkpointed %+v", dir, observation, before[dir])
		}
	}
	restored := indexedPaths(t, waitIndex(t, catalog, root), FileScope{Audience: HumanAudience, IncludeHidden: true})

	cold := New()
	cold.Trees.treeDir = t.TempDir()
	t.Cleanup(func() { testutil.FailErr(t, "drain cold catalog", cold.Drain(context.Background())) })
	coldRoot := Root{ID: "queued-checkpoint-cold", Path: rootPath}
	listed := indexedPaths(t, waitIndex(t, cold, coldRoot), FileScope{Audience: HumanAudience, IncludeHidden: true})
	if !slices.Equal(restored, listed) || !slices.Contains(restored, "other/d.txt") {
		t.Fatalf("restored tree %v, cold engine lists %v", restored, listed)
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
