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

func TestRootStaysIncompleteUntilAStoppedRegistrationIsRepeated(t *testing.T) {
	fixture := unboundInotifyRoot(t, 64)
	nested := fixture.mkdir("a/b/c")
	fixture.registry.Ensure(t.Context(), fixture.root)
	fixture.awaitStarted()
	stopped, cancel := context.WithCancel(t.Context())
	cancel()
	fixture.registry.SeedExisting(stopped, fixture.root, []WatchDirectory{{Path: fixture.root}})
	if coverage := fixture.registry.Coverage(fixture.root); coverage.Complete || !coverage.Unregistered {
		t.Fatalf("coverage = %+v with unregistered folders", coverage)
	}
	fixture.registry.SeedExisting(t.Context(), fixture.root, []WatchDirectory{{Path: fixture.root}})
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
