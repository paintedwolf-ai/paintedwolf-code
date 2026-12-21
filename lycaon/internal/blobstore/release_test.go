package blobstore

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/bytebound"
	"github.com/lycaon/lycaon/internal/descriptors"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestReleaseRootClosesIdleCursorsAndRespectsPathBoundaries(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "store")
	nested := filepath.Join(root, "projects", "p1")
	sibling := filepath.Join(base, "store-other")
	trailingSpace := filepath.Join(base, "store ")
	for _, dir := range []string{root, nested, sibling, trailingSpace} {
		testutil.FailErr(t, "mkdir", os.MkdirAll(dir, 0o755))
	}
	link := filepath.Join(base, "store-link")
	testutil.FailErr(t, "symlink", os.Symlink(root, link))
	t.Cleanup(func() {
		ReleaseRoot(root)
		ReleaseRoot(sibling)
		ReleaseRoot(trailingSpace)
	})

	attachIdleCursor := func(store Store) (key string, contentDir, stagingDir *os.File) {
		key = filepath.Clean(store.Root) + "\x00" + filepath.ToSlash(store.Dir)
		state, release := store.acquireState()
		var err error
		contentDir, err = os.Open(store.Root)
		testutil.FailErr(t, "open content cursor", err)
		stagingDir, err = os.Open(store.Root)
		testutil.FailErr(t, "open staging cursor", err)
		state.contentPrune.dir = contentDir
		state.stagingPrune.dir = stagingDir
		release()
		return key, contentDir, stagingDir
	}

	rootStore := Store{Root: root, Dir: "tool-output"}
	nestedStore := Store{Root: nested, Dir: "model-content"}
	siblingStore := Store{Root: sibling, Dir: "tool-output"}
	spaceStore := Store{Root: trailingSpace, Dir: "tool-output"}

	rootKey, rootContent, rootStaging := attachIdleCursor(rootStore)
	nestedKey, nestedContent, nestedStaging := attachIdleCursor(nestedStore)
	siblingKey, siblingContent, siblingStaging := attachIdleCursor(siblingStore)
	spaceKey, spaceContent, spaceStaging := attachIdleCursor(spaceStore)

	// Releasing through the symlink alias must match root and nested,
	// while protecting both the sibling prefix and whitespace-distinct directory.
	ReleaseRoot(link)

	storeStates.Lock()
	_, rootRetained := storeStates.byKey[rootKey]
	_, nestedRetained := storeStates.byKey[nestedKey]
	_, siblingRetained := storeStates.byKey[siblingKey]
	_, spaceRetained := storeStates.byKey[spaceKey]
	storeStates.Unlock()

	if rootRetained || nestedRetained {
		t.Fatalf("expected root and nested idle states released, got root=%t nested=%t", rootRetained, nestedRetained)
	}
	if !siblingRetained {
		t.Fatal("sibling prefix root state was unexpectedly released")
	}
	if !spaceRetained {
		t.Fatal("whitespace-distinct root state was unexpectedly released")
	}
	for name, f := range map[string]*os.File{
		"root content":   rootContent,
		"root staging":   rootStaging,
		"nested content": nestedContent,
		"nested staging": nestedStaging,
	} {
		if _, err := f.Stat(); !errors.Is(err, os.ErrClosed) {
			t.Fatalf("%s cursor stat err = %v, want os.ErrClosed", name, err)
		}
	}
	for name, f := range map[string]*os.File{
		"sibling content": siblingContent,
		"sibling staging": siblingStaging,
		"space content":   spaceContent,
		"space staging":   spaceStaging,
	} {
		if _, err := f.Stat(); err != nil {
			t.Fatalf("%s cursor unexpectedly closed: %v", name, err)
		}
	}

	// Repeated reopen on the same root acquires a clean fresh state.
	reopened, release := rootStore.acquireState()
	if reopened.contentPrune.dir != nil || reopened.stagingPrune.dir != nil {
		release()
		t.Fatal("reopened store state unexpectedly carried stale cursors")
	}
	release()
}

func TestReleaseRootClosesMultiBatchPruneCursor(t *testing.T) {
	root := t.TempDir()
	t.Cleanup(func() {
		ReleaseRoot(root)
		fseffect.ReleaseCachedParents(root)
	})

	before := descriptors.ObserveNative()
	store := Store{Root: root, Dir: "tool-output", StagedTTL: time.Hour}
	for i := range expiredPruneBatch + 2 {
		name := fmt.Sprintf("blob-%03d.txt", i)
		_, err := store.PutContext(t.Context(), name, bytes.NewReader([]byte(name)), bytebound.Materialization(1024))
		testutil.FailErr(t, "put blob", err)
	}

	key := filepath.Clean(store.Root) + "\x00" + store.Dir
	storeStates.Lock()
	state := storeStates.byKey[key]
	hasCursor := state != nil && state.contentPrune.dir != nil
	storeStates.Unlock()
	if !hasCursor {
		t.Fatal("expected multi-batch prune cursor to remain open after >batch puts")
	}

	during := descriptors.ObserveNative()
	ReleaseRoot(root)
	afterBlob := descriptors.ObserveNative()

	storeStates.Lock()
	_, retained := storeStates.byKey[key]
	storeStates.Unlock()
	if retained {
		t.Fatal("idle prune cursor state remained after ReleaseRoot")
	}
	if during.Available && afterBlob.Available && afterBlob.Count >= during.Count {
		t.Fatalf("ReleaseRoot did not drop native handle count: during=%d after=%d", during.Count, afterBlob.Count)
	}

	// PutContext also populates fseffect's shared parent cache; releasing both returns to baseline.
	fseffect.ReleaseCachedParents(root)
	if afterAll := descriptors.ObserveNative(); before.Available && afterAll.Available && afterAll.Count > before.Count {
		t.Fatalf("native handle count grew after releasing root cursors and parent cache: before=%d after=%d", before.Count, afterAll.Count)
	}
}

func TestReleaseRootPreservesActiveUsersAndPruneProgress(t *testing.T) {
	root := t.TempDir()
	t.Cleanup(func() { ReleaseRoot(root) })

	store := Store{Root: root, Dir: "tool-output"}
	key := filepath.Clean(store.Root) + "\x00" + store.Dir
	state, release := store.acquireState()
	cursorDir, err := os.Open(root)
	testutil.FailErr(t, "open cursor", err)
	state.contentPrune.dir = cursorDir

	// ReleaseRoot while active must preserve both state and live prune cursor.
	ReleaseRoot(root)

	storeStates.Lock()
	got := storeStates.byKey[key]
	storeStates.Unlock()
	if got != state {
		release()
		t.Fatal("active store state was evicted during ReleaseRoot")
	}
	if _, err := cursorDir.Stat(); err != nil {
		release()
		t.Fatalf("active prune cursor closed while leased: %v", err)
	}

	release()

	// Once idle, ReleaseRoot closes the cursor and removes the state.
	ReleaseRoot(root)
	storeStates.Lock()
	_, stillPresent := storeStates.byKey[key]
	storeStates.Unlock()
	if stillPresent {
		t.Fatal("idle store state remained after ReleaseRoot")
	}
	if _, err := cursorDir.Stat(); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("idle prune cursor stat err = %v, want os.ErrClosed", err)
	}
}

func TestReleaseRootConcurrentOwnership(t *testing.T) {
	root := t.TempDir()
	t.Cleanup(func() { ReleaseRoot(root) })

	store := Store{Root: root, Dir: "tool-output"}
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 32 {
				state, release := store.acquireState()
				state.mu.Lock()
				if state.contentPrune.dir == nil {
					if dir, err := os.Open(root); err == nil {
						state.contentPrune.dir = dir
					}
				}
				state.mu.Unlock()
				release()
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for range 32 {
			ReleaseRoot(root)
		}
	}()
	wg.Wait()

	ReleaseRoot(root)
	key := filepath.Clean(store.Root) + "\x00" + store.Dir
	storeStates.Lock()
	_, retained := storeStates.byKey[key]
	storeStates.Unlock()
	if retained {
		t.Fatal("idle state remained after final ReleaseRoot")
	}
}
