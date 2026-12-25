package sourcecatalog

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/backgroundwork"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/sourcecatalog/declindex"
	"github.com/lycaon/lycaon/internal/testutil"
)

// A project whose root resolution and drive accesses block must not hold
// TreeStores.mu or stall another project from opening, searching, or receiving
// change deliveries — including when a delivery arrives FOR the stuck project.
func TestBlockedRootResolutionAndDeliveryDoNotStallOtherProjects(t *testing.T) {
	catalog, healthy := indexFixture(t)
	writeIndexFile(t, healthy.Path, "a.txt", "alpha")

	stuckDir := t.TempDir()
	stuckRoot := Root{ID: "stuck", Path: stuckDir}
	writeIndexFile(t, stuckDir, "stuck.txt", "before")
	stuckClean := cleanAbs(stuckDir)

	// First open the stuck store while the drive still answers so it sits in
	// c.trees and receives deliveries.
	_ = waitIndex(t, catalog, stuckRoot)

	// Now simulate the stuck drive becoming unresponsive on EVERY file access
	// (resolution, volumes, and walks).
	entered := make(chan struct{}, 4)
	release := make(chan struct{})
	var releaseOnce sync.Once
	unlock := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(unlock)

	blockIfStuck := func(path string) {
		if cleanAbs(path) == stuckClean {
			select {
			case entered <- struct{}{}:
			default:
			}
			<-release
		}
	}
	catalog.Trees.resolveRoot = func(path string) (string, error) {
		blockIfStuck(path)
		return filepath.EvalSymlinks(path)
	}
	catalog.Trees.volumes = func(dir string) fspath.Volumes {
		blockIfStuck(dir)
		return fspath.NewVolumes([]string{"/", stuckClean}, dir)
	}
	origBuild := catalog.build
	catalog.build = func(ctx context.Context, roots []Root, policy walkPolicy) (Snapshot, error) {
		for _, r := range roots {
			blockIfStuck(r.Path)
		}
		return origBuild(ctx, roots, policy)
	}

	// Start a second open of a summary store on the stuck root that blocks in
	// resolveRoot outside TreeStores.mu.
	stuckOpenDone := make(chan error, 1)
	go func() {
		r, _, err := catalog.Trees.OpenSummary(t.Context(), "project-stuck", stuckRoot, TreeScope{Key: "summary"}, 0)
		if r != nil {
			_ = r.Close()
		}
		stuckOpenDone <- err
	}()
	<-entered

	// Deliver a change FOR the stuck root itself: synchronous delivery must not
	// block on the stuck drive or hold TreeStores.mu across file I/O.
	catalog.InvalidateRootChange(stuckRoot.Path, []string{"stuck.txt"}, repochange.StructuralPathSet{Paths: []string{"stuck.txt"}})
	catalog.Trees.adoptTreeEpoch(stuckRoot.Path)

	// Meanwhile, project-healthy opens, searches, and receives its own changes.
	list, _, err := catalog.ObserveWithin(t.Context(), "project-healthy", []Root{healthy}, time.Minute)
	testutil.FailErr(t, "observe healthy project", err)
	if len(list.Entries) != 1 {
		t.Fatalf("healthy list = %+v, want 1 entry", list.Entries)
	}
	if paths := indexedPaths(t, waitIndex(t, catalog, healthy), FileScope{}); len(paths) != 1 {
		t.Fatalf("healthy index = %v, want 1 path", paths)
	}

	writeIndexFile(t, healthy.Path, "b.txt", "beta")
	catalog.InvalidateRootChange(healthy.Path, []string{"b.txt"}, repochange.StructuralPathSet{Paths: []string{"b.txt"}})
	catalog.Trees.adoptTreeEpoch(healthy.Path)

	if paths := indexedPaths(t, waitIndex(t, catalog, healthy), FileScope{}); len(paths) != 2 {
		t.Fatalf("healthy index after delivery = %v, want 2 paths", paths)
	}

	unlock()
	testutil.FailErr(t, "finish unblocked stuck summary open", <-stuckOpenDone)
}

// CurrentSettled must return immediately without resolving symlinks on a stuck
// drive; physical-place resolution belongs to the background build it starts.
func TestCurrentSettledDoesNotWaitForBlockedRootResolution(t *testing.T) {
	catalog := New()
	catalog.Trees.treeDir = t.TempDir()
	stuckDir := t.TempDir()
	stuckRoot := Root{ID: "stuck", Path: stuckDir}

	release := make(chan struct{})
	var releaseOnce sync.Once
	unlock := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(unlock)

	catalog.Trees.resolveRoot = func(path string) (string, error) {
		<-release
		return filepath.EvalSymlinks(path)
	}

	// Call CurrentSettled synchronously while resolveRoot is blocked on release.
	// It must return without waiting for root resolution.
	_, _ = catalog.CurrentSettled(t.Context(), "p-stuck", []Root{stuckRoot})
	unlock()
}

// A failed EvalSymlinks leaves the root's physical place unknown rather than
// caching the unresolved lexical path, so a drive that recovers is resolved on
// the next refresh and deliveries under the real path match.
func TestFailedRootResolutionStaysUnknownAndRetries(t *testing.T) {
	catalog := New()
	catalog.Trees.treeDir = t.TempDir()

	base := t.TempDir()
	realDir := filepath.Join(base, "real")
	testutil.FailErr(t, "mkdir real", os.MkdirAll(realDir, 0o755))
	writeIndexFile(t, realDir, "one.txt", "1")
	linkPath := filepath.Join(base, "link")
	testutil.FailErr(t, "symlink real", os.Symlink(realDir, linkPath))
	linkRoot := Root{ID: "link", Path: linkPath}

	var failResolve atomic.Bool
	failResolve.Store(true)
	catalog.Trees.resolveRoot = func(path string) (string, error) {
		if failResolve.Load() {
			return "", errors.New("drive temporarily unavailable")
		}
		return filepath.EvalSymlinks(path)
	}

	store, err := catalog.Trees.indexStore(t.Context(), "p", linkRoot)
	testutil.FailErr(t, "open store while resolve fails", err)
	store.mu.Lock()
	initialPhys := store.rootPhys
	store.mu.Unlock()
	if initialPhys != "" {
		t.Fatalf("failed resolve cached rootPhys = %q, want empty (unknown)", initialPhys)
	}

	// Once the drive answers, the store's refresh retries and learns the real path.
	failResolve.Store(false)
	_ = waitIndex(t, catalog, linkRoot)
	realCanon, err := filepath.EvalSymlinks(realDir)
	testutil.FailErr(t, "eval realDir", err)
	store.mu.Lock()
	learnedPhys := store.rootPhys
	store.mu.Unlock()
	if learnedPhys != filepath.Clean(realCanon) {
		t.Fatalf("retried rootPhys = %q, want %q", learnedPhys, filepath.Clean(realCanon))
	}
}

// Symlinked roots match deliveries for their physical path in memory without
// calling EvalSymlinks during delivery, and ReleaseTreeRoot ends the store
// along with its physical-place fact so a repointed symlink resolves fresh.
func TestSymlinkedRootInvalidationMatchesInMemoryAndRenewsOnRelease(t *testing.T) {
	catalog := New()
	catalog.Trees.treeDir = t.TempDir()

	base := t.TempDir()
	realA := filepath.Join(base, "real-a")
	realB := filepath.Join(base, "real-b")
	testutil.FailErr(t, "mkdir real-a", os.MkdirAll(realA, 0o755))
	testutil.FailErr(t, "mkdir real-b", os.MkdirAll(realB, 0o755))
	writeIndexFile(t, realA, "first.txt", "one")
	writeIndexFile(t, realB, "second.txt", "two")

	linkPath := filepath.Join(base, "link")
	testutil.FailErr(t, "symlink real-a", os.Symlink(realA, linkPath))
	linkRoot := Root{ID: "link", Path: linkPath}

	var resolveCalls atomic.Int32
	catalog.Trees.resolveRoot = func(path string) (string, error) {
		resolveCalls.Add(1)
		return filepath.EvalSymlinks(path)
	}

	if paths := indexedPaths(t, waitIndex(t, catalog, linkRoot), FileScope{}); len(paths) != 1 {
		t.Fatalf("initial index = %v, want 1 path", paths)
	}
	if resolveCalls.Load() == 0 {
		t.Fatal("expected symlink resolution during root open")
	}

	// Synchronous invalidation and epoch adoption must not invoke EvalSymlinks.
	callsBeforeDelivery := resolveCalls.Load()
	realACanon, err := filepath.EvalSymlinks(realA)
	testutil.FailErr(t, "eval realA", err)
	writeIndexFile(t, realA, "added.txt", "more")
	catalog.InvalidateRoot(realACanon, "added.txt")
	catalog.Trees.adoptTreeEpoch(realACanon)
	if got := resolveCalls.Load(); got != callsBeforeDelivery {
		t.Fatalf("delivery invoked resolve %d times, want 0", got-callsBeforeDelivery)
	}

	if paths := indexedPaths(t, waitIndex(t, catalog, linkRoot), FileScope{}); len(paths) != 2 {
		t.Fatalf("index after physical-path delivery = %v, want 2 paths", paths)
	}

	// ReleaseTreeRoot retires the store (and its physical-place fact); repointing
	// the symlink and reopening resolves the new target.
	testutil.FailErr(t, "release link root", catalog.Trees.ReleaseTreeRoot(t.Context(), linkPath))
	testutil.FailErr(t, "remove old symlink", os.Remove(linkPath))
	testutil.FailErr(t, "symlink real-b", os.Symlink(realB, linkPath))

	store, err := catalog.Trees.indexStore(t.Context(), "p", linkRoot)
	testutil.FailErr(t, "reopen link root", err)
	realBCanon, err := filepath.EvalSymlinks(realB)
	testutil.FailErr(t, "eval realB", err)
	store.mu.Lock()
	renewedPhys := store.rootPhys
	store.mu.Unlock()
	if renewedPhys != filepath.Clean(realBCanon) {
		t.Fatalf("renewed physical place = %q, want %q", renewedPhys, filepath.Clean(realBCanon))
	}
}

type blockingDeclExtractor struct {
	matchRel string
	entered  chan struct{}
	release  <-chan struct{}
}

func (e *blockingDeclExtractor) ParserVersion() string { return "test-v1" }

func (e *blockingDeclExtractor) ExtractDeclarations(_ context.Context, relPath string, _ []byte) declindex.DeclarationExtraction {
	if relPath == e.matchRel {
		select {
		case e.entered <- struct{}{}:
		default:
		}
		<-e.release
	}
	return declindex.DeclarationExtraction{Supported: true}
}

// Background declaration warming uses the same per-volume metadata accounting
// as the other walkers: when the walk enters a folder on another volume, it
// releases the project's own volume and holds the nested volume instead.
func TestDeclarationWarmSwitchesVolumeOnNestedMount(t *testing.T) {
	catalog, root := indexFixture(t)
	shareDir := filepath.Join(root.Path, "share")
	writeIndexFile(t, root.Path, "root.go", "package root\n")
	writeIndexFile(t, shareDir, "nested.go", "package share\n")

	broker := backgroundwork.New(map[backgroundwork.Resource]backgroundwork.Limits{
		backgroundwork.ResourceMetadata: {Total: 1, PerVolume: true},
	})
	catalog.Trees.broker = broker
	catalog.Trees.volumes = func(dir string) fspath.Volumes {
		return fspath.NewVolumes([]string{"/", shareDir}, dir)
	}

	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	var releaseOnce sync.Once
	unlock := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(unlock)

	ext := &blockingDeclExtractor{matchRel: "share/nested.go", entered: entered, release: release}
	catalog.Trees.WarmDeclarations(t.Context(), "p", root, FileScope{}, ext)

	<-entered

	free := func(volume string) bool {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		rel, err := broker.Acquire(ctx, backgroundwork.Request{
			Volume:    volume,
			Resources: []backgroundwork.Resource{backgroundwork.ResourceMetadata},
		})
		if err == nil {
			rel()
		}
		return err == nil
	}

	if !free("/") {
		t.Fatal("root volume '/' is still held while declindex is scanning nested mount")
	}
	if free(shareDir) {
		t.Fatal("nested volume is not held while declindex is scanning inside it")
	}

	unlock()
	testutil.FailErr(t, "drain declarations", catalog.Trees.drainDeclarations(t.Context()))
}
