package sourcecatalog

import (
	"context"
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

// A root whose symlink resolution blocks (such as a project on an unresponsive
// drive) must not hold TreeStores.mu or stall another project from opening,
// searching, or receiving change deliveries.
func TestBlockedRootResolutionDoesNotStallOtherProjects(t *testing.T) {
	catalog, healthy := indexFixture(t)
	writeIndexFile(t, healthy.Path, "a.txt", "alpha")

	stuckDir := t.TempDir()
	stuckRoot := Root{ID: "stuck", Path: stuckDir}
	stuckClean := cleanAbs(stuckDir)

	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	var releaseOnce sync.Once
	unlock := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(unlock)

	catalog.Trees.places.resolve = func(path string) (string, error) {
		if path == stuckClean {
			select {
			case entered <- struct{}{}:
			default:
			}
			<-release
			return path, nil
		}
		return filepath.EvalSymlinks(path)
	}

	stuckDone := make(chan error, 1)
	go func() {
		reader, _, err := catalog.Trees.OpenIndex(t.Context(), "project-stuck", stuckRoot, 0)
		if reader != nil {
			_ = reader.Close()
		}
		stuckDone <- err
	}()

	<-entered

	// While project-stuck is blocked in EvalSymlinks, project-healthy opens,
	// searches, and receives change deliveries without blocking.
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
	testutil.FailErr(t, "finish unblocked root open", <-stuckDone)
}

// Symlinked roots match deliveries for their physical path in memory without
// calling EvalSymlinks during delivery, and ReleaseTreeRoot renews the cached
// physical place when the symlink target changes later.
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
	catalog.Trees.places.resolve = func(path string) (string, error) {
		resolveCalls.Add(1)
		return filepath.EvalSymlinks(path)
	}

	if paths := indexedPaths(t, waitIndex(t, catalog, linkRoot), FileScope{}); len(paths) != 1 {
		t.Fatalf("initial index = %v, want 1 path", paths)
	}
	if resolveCalls.Load() == 0 {
		t.Fatal("expected symlink resolution during root registration")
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

	// ReleaseTreeRoot forgets the cached physical place; repointing the symlink
	// and reopening resolves the new target.
	testutil.FailErr(t, "release link root", catalog.Trees.ReleaseTreeRoot(t.Context(), linkPath))
	testutil.FailErr(t, "remove old symlink", os.Remove(linkPath))
	testutil.FailErr(t, "symlink real-b", os.Symlink(realB, linkPath))

	realBCanon, err := filepath.EvalSymlinks(realB)
	testutil.FailErr(t, "eval realB", err)
	catalog.Trees.places.register(linkPath)
	if got := catalog.Trees.places.lookup(linkPath); got != filepath.Clean(realBCanon) {
		t.Fatalf("renewed physical place = %q, want %q", got, filepath.Clean(realBCanon))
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
