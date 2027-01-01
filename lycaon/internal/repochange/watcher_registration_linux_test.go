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

func (f *inotifyRoot) bound() *worktreeWatcher {
	f.t.Helper()
	f.registry.mu.Lock()
	defer f.registry.mu.Unlock()
	w := f.registry.byDir[f.root]
	if w == nil {
		f.t.Fatal("root holds no watcher")
	}
	return w
}

// A root may be opened without a folder list, and a caller may leave in the
// middle of its own.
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

// Folders appear before, during and after registration, the list names a folder
// that is a file by now, and only one of the others.
func TestRootUnderConstantWritesBecomesCompleteAndMissesNothing(t *testing.T) {
	fixture := unboundInotifyRoot(t, 4096)
	listed := fixture.mkdir("early/000")
	for i := range 40 {
		fixture.mkdir(fmt.Sprintf("early/%03d/deep", i))
	}
	file := filepath.Join(fixture.root, "was-a-folder")
	testutil.FailErr(t, "write the file", os.WriteFile(file, nil, 0o600))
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
	fixture.registry.SeedExisting(t.Context(), fixture.root, []WatchDirectory{{Path: fixture.root}, {Path: file}, {Path: listed}})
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
	fixture.waitComplete()
	staged := filepath.Join(filepath.Dir(fixture.root), "staged")
	for i := range maxAdoptedChanges + 20 {
		testutil.FailErr(t, "mkdir staged", os.MkdirAll(filepath.Join(staged, fmt.Sprintf("%04d", i), "deep"), 0o755))
	}
	testutil.FailErr(t, "move the tree in", os.Rename(staged, filepath.Join(fixture.root, "moved")))
	last := fmt.Sprintf("moved/%04d/deep", maxAdoptedChanges+19)
	testutil.WaitFor(t, "the last folder is watched", func() bool { return fixture.registry.DirWatched(fixture.root, last) })
	fixture.waitComplete()
	fixture.requireReported(filepath.Join(fixture.root, filepath.FromSlash(last)))
}

// A root that cannot be read is tried once and not again and again. It becomes
// complete with the next list once it can be read.
func TestUnreadableRootWaitsForTheNextList(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory permission checks")
	}
	fixture := unboundInotifyRoot(t, 64)
	nested := fixture.mkdir("sub/deep")
	testutil.FailErr(t, "close the root", os.Chmod(fixture.root, 0))
	t.Cleanup(func() { _ = os.Chmod(fixture.root, 0o755) })
	fixture.registry.Ensure(t.Context(), fixture.root)
	w := fixture.bound()
	testutil.WaitFor(t, "the pass ends", func() bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		return !w.startup.starting && !w.folders.running && !w.folders.queued && len(w.folders.unread) == 0 && len(w.folders.refused) > 0
	})
	testutil.FailErr(t, "open the root", os.Chmod(fixture.root, 0o755))
	if coverage := fixture.registry.Coverage(fixture.root); coverage.Complete {
		t.Fatalf("unread root is complete: %+v", coverage)
	}
	fixture.registry.SeedExisting(t.Context(), fixture.root, []WatchDirectory{{Path: fixture.root}})
	fixture.waitComplete()
	fixture.requireReported(nested)
}

// Lost events may hide that another folder took the place of a watched one, and
// what was made in it.
func TestLostEventsLeaveNoReplacedFolderUnwatched(t *testing.T) {
	fixture := unboundInotifyRoot(t, 64)
	sub := fixture.mkdir("sub/inner")
	fixture.registry.Ensure(t.Context(), fixture.root)
	fixture.waitComplete()
	w := fixture.bound()
	testutil.FailErr(t, "lose the watch of sub", w.watcher.Remove(filepath.Dir(sub)))
	testutil.FailErr(t, "lose the watch of inner", w.watcher.Remove(sub))
	unseen := fixture.mkdir("sub/inner/unseen")
	w.recoverOverflow(t.Context())
	if coverage := fixture.registry.Coverage(fixture.root); coverage.Complete {
		t.Fatalf("complete with unread folders: %+v", coverage)
	}
	w.registerFolders(t.Context(), nil)
	fixture.waitComplete()
	for _, dir := range []string{filepath.Dir(sub), sub, unseen} {
		fixture.requireReported(dir)
	}
}
