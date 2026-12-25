//go:build linux

package repochange

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func (f *inotifyRoot) mkdir(rel string) string {
	f.t.Helper()
	dir := filepath.Join(f.root, filepath.FromSlash(rel))
	testutil.FailErr(f.t, "mkdir", os.MkdirAll(dir, 0o755))
	return dir
}

func (f *inotifyRoot) waitComplete() {
	f.t.Helper()
	testutil.WaitFor(f.t, "every folder is registered", func() bool { return f.registry.Coverage(f.root).Complete })
}

func (f *inotifyRoot) requireReported(dir string) {
	f.t.Helper()
	file := filepath.Join(dir, "later.txt")
	testutil.FailErr(f.t, "write below the root", os.WriteFile(file, []byte("x"), 0o644))
	rel, err := filepath.Rel(f.root, file)
	testutil.FailErr(f.t, "relative path", err)
	f.waitFor(filepath.ToSlash(rel), WorktreeChangeUnknown)
}

// Git status and instruction files open a root without a folder list, and a
// caller may leave in the middle of its own.
func TestRootBecomesCompleteWithoutAFolderList(t *testing.T) {
	fixture := unboundInotifyRoot(t, 64)
	nested := fixture.mkdir("a/b/c")
	fixture.registry.Ensure(t.Context(), fixture.root)
	stopped, cancel := context.WithCancel(t.Context())
	cancel()
	fixture.registry.SeedExisting(stopped, fixture.root, []WatchDirectory{{Path: fixture.root}})
	fixture.waitComplete()
	fixture.requireReported(nested)
}

// Folders appear before, during and after registration, and the list names only
// one of them.
func TestRootUnderConstantWritesBecomesCompleteAndMissesNothing(t *testing.T) {
	fixture := unboundInotifyRoot(t, 4096)
	listed := fixture.mkdir("early/000")
	for i := range 40 {
		fixture.mkdir(fmt.Sprintf("early/%03d/deep", i))
	}
	fixture.registry.Ensure(t.Context(), fixture.root)
	stop, done := make(chan struct{}), make(chan []string)
	go func() {
		var made []string
		for i := 0; ; i++ {
			select {
			case <-stop:
				done <- made
				return
			default:
			}
			dir := filepath.Join(fixture.root, "early", fmt.Sprintf("%03d", i%40), fmt.Sprintf("late%04d", i), "deep")
			if i < 400 && os.MkdirAll(dir, 0o755) == nil {
				made = append(made, dir)
			}
			_ = os.WriteFile(filepath.Join(fixture.root, "busy.txt"), []byte{byte(i)}, 0o600)
			gone := filepath.Join(fixture.root, "brief")
			_ = os.Mkdir(gone, 0o755)
			_ = os.Remove(gone)
		}
	}()
	fixture.registry.SeedExisting(t.Context(), fixture.root, []WatchDirectory{{Path: fixture.root}, {Path: listed}})
	fixture.waitComplete()
	close(stop)
	made := <-done
	for i := range 40 {
		made = append(made, filepath.Join(fixture.root, "early", fmt.Sprintf("%03d", i), "deep"))
	}
	fixture.waitComplete()
	for _, dir := range made {
		fixture.requireReported(dir)
	}
}

func TestOversizedNewTreeIsRegisteredWithoutAnotherList(t *testing.T) {
	fixture := newInotifyRoot(t, 4096)
	fixture.registry.SeedExisting(t.Context(), fixture.root, []WatchDirectory{{Path: fixture.root}})
	fixture.waitComplete()
	staged := filepath.Join(filepath.Dir(fixture.root), "staged")
	for i := range maxAdoptedChanges + 20 {
		testutil.FailErr(t, "mkdir staged", os.MkdirAll(filepath.Join(staged, fmt.Sprintf("%04d", i), "deep"), 0o755))
	}
	testutil.FailErr(t, "move the tree in", os.Rename(staged, filepath.Join(fixture.root, "moved")))
	last := filepath.Join(fixture.root, "moved", fmt.Sprintf("%04d", maxAdoptedChanges+19), "deep")
	testutil.WaitFor(t, "the last folder is watched", func() bool {
		return fixture.registry.DirWatched(fixture.root, last[len(fixture.root)+1:])
	})
	fixture.waitComplete()
	fixture.requireReported(last)
}

func TestUnopenableRootStopsAfterOnePassAndCompletesWhenReopened(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory permission checks")
	}
	fixture := unboundInotifyRoot(t, 64)
	nested := fixture.mkdir("sub/deep")
	testutil.FailErr(t, "chmod root 0000", os.Chmod(fixture.root, 0o000))
	t.Cleanup(func() { _ = os.Chmod(fixture.root, 0o755) })

	fixture.registry.Ensure(t.Context(), fixture.root)
	fixture.registry.mu.Lock()
	w := fixture.registry.byDir[fixture.root]
	fixture.registry.mu.Unlock()
	if w == nil {
		t.Fatal("expected watcher for root")
	}

	testutil.WaitFor(t, "unopenable root settles as refused after one pass", func() bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		return !w.folders.running && !w.folders.queued && len(w.folders.unread) == 0 && len(w.folders.refused) > 0
	})
	select {
	case <-w.folders.interrupted:
		t.Fatal("unopenable root signaled interrupted instead of settling as refused")
	default:
	}
	if cov := fixture.registry.Coverage(fixture.root); cov.Complete {
		t.Fatalf("coverage = %+v, want incomplete while root is refused", cov)
	}

	testutil.FailErr(t, "restore root permissions", os.Chmod(fixture.root, 0o755))
	if cov := fixture.registry.Coverage(fixture.root); cov.Complete {
		t.Fatalf("coverage = %+v, want incomplete until the next reading", cov)
	}

	fixture.registry.SeedExisting(t.Context(), fixture.root, []WatchDirectory{{Path: fixture.root}})
	fixture.waitComplete()
	fixture.requireReported(nested)
}

func TestLostMoveAndReplaceRewatchesNewFolderInOldPlace(t *testing.T) {
	fixture := unboundInotifyRoot(t, 64)
	sub := fixture.mkdir("sub")
	fixture.registry.Ensure(t.Context(), fixture.root)
	fixture.waitComplete()

	fixture.registry.mu.Lock()
	w := fixture.registry.byDir[fixture.root]
	fixture.registry.mu.Unlock()
	if w == nil {
		t.Fatal("expected watcher for root")
	}

	// Move sub away so inotify_stream_linux drops its registration on IN_MOVE_SELF,
	// then replace it with a new directory at the same path and reproduce the lost-event
	// state where w.watched still remembers the old name while the backend dropped it.
	moved := filepath.Join(t.TempDir(), "moved-sub")
	testutil.FailErr(t, "rename sub away", os.Rename(sub, moved))
	testutil.WaitFor(t, "backend drops moved folder registration", func() bool {
		return !w.watcher.HasWatch(sub)
	})
	testutil.FailErr(t, "create new sub in old place", os.Mkdir(sub, 0o755))
	// Wait for any live-loop CREATE handling to settle, then drop the backend
	// watch so we deterministically test the lost-event state where w.watched
	// remembers sub while the backend has no watch on it.
	fixture.waitComplete()
	_ = w.watcher.Remove(sub)

	w.mu.Lock()
	if _, remembered := w.watched[sub]; !remembered {
		w.watched[sub] = 1
		if w.watchOwners == nil {
			w.watchOwners = map[string]watchConsumers{}
		}
		w.watchOwners[sub] = watchConsumerCatalog
		w.spent++
	}
	w.mu.Unlock()
	if w.watcher.HasWatch(sub) {
		t.Fatalf("expected backend watch for %q to be absent before recoverOverflow", sub)
	}

	w.recoverOverflow(t.Context())
	w.registerFolders(t.Context(), nil)
	fixture.waitComplete()
	fixture.requireReported(sub)
}

func TestMovedNestedFolderDropsStaleChildWatchAndRewatchesRecreatedChild(t *testing.T) {
	fixture := unboundInotifyRoot(t, 64)
	parent := fixture.mkdir("a")
	child := fixture.mkdir("a/b")
	fixture.registry.Ensure(t.Context(), fixture.root)
	fixture.waitComplete()

	fixture.registry.mu.Lock()
	w := fixture.registry.byDir[fixture.root]
	fixture.registry.mu.Unlock()
	if w == nil {
		t.Fatal("expected watcher for root")
	}

	// Move a/ out of root; on Linux IN_MOVE_SELF fires for a/ only while a/b
	// disappears from under root. Seed the stale watch entry for a/b and verify
	// read() drops it on ENOENT so a recreated a/b is watched again.
	moved := filepath.Join(t.TempDir(), "moved-a")
	testutil.FailErr(t, "rename parent away", os.Rename(parent, moved))
	testutil.WaitFor(t, "backend drops moved parent registration", func() bool {
		return !w.watcher.HasWatch(parent)
	})

	w.mu.Lock()
	if _, remembered := w.watched[child]; !remembered {
		w.watched[child] = 1
		if w.watchOwners == nil {
			w.watchOwners = map[string]watchConsumers{}
		}
		w.watchOwners[child] = watchConsumerCatalog
		w.spent++
	}
	w.markUnreadLocked(child)
	w.mu.Unlock()

	w.registerFolders(t.Context(), nil)
	if w.isWatchedBy(child, watchConsumerCatalog) {
		t.Fatalf("missing nested folder %q remained in watched map after ENOENT", child)
	}

	recreated := fixture.mkdir("a/b")
	w.recoverOverflow(t.Context())
	w.registerFolders(t.Context(), nil)
	fixture.waitComplete()
	fixture.requireReported(recreated)
}

func TestFileReplacingListedFolderDoesNotLeaveCoverageIncomplete(t *testing.T) {
	fixture := unboundInotifyRoot(t, 64)
	sub := fixture.mkdir("sub")
	notDir := filepath.Join(fixture.root, "not_a_dir")
	testutil.FailErr(t, "write file", os.WriteFile(notDir, []byte("file"), 0o644))

	fixture.registry.Ensure(t.Context(), fixture.root)
	fixture.registry.SeedExisting(t.Context(), fixture.root, []WatchDirectory{
		{Path: fixture.root},
		{Path: sub},
		{Path: notDir},
	})
	fixture.waitComplete()

	fixture.registry.mu.Lock()
	w := fixture.registry.byDir[fixture.root]
	fixture.registry.mu.Unlock()
	if w == nil {
		t.Fatal("expected watcher for root")
	}
	if w.isWatchedBy(notDir, watchConsumerCatalog) {
		t.Fatalf("regular file %q was registered as a watched folder", notDir)
	}

	// Replace a previously watched folder with a regular file and run a registration
	// pass while the watcher still remembers the path: ENOTDIR must drop the watch
	// instead of leaving coverage permanently incomplete.
	testutil.FailErr(t, "remove sub", os.RemoveAll(sub))
	testutil.FailErr(t, "write file at sub", os.WriteFile(sub, []byte("now-a-file"), 0o644))
	w.mu.Lock()
	if _, remembered := w.watched[sub]; !remembered {
		w.watched[sub] = 1
		w.watchOwners[sub] = watchConsumerCatalog
		w.spent++
	}
	w.markUnreadLocked(sub)
	w.mu.Unlock()

	w.registerFolders(t.Context(), nil)
	fixture.waitComplete()
	if w.isWatchedBy(sub, watchConsumerCatalog) {
		t.Fatalf("replaced file %q remained in watched map after ENOTDIR", sub)
	}
}
