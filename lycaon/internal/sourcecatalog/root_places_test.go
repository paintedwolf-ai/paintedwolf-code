package sourcecatalog

import (
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Whatever one project waits for on a disk that does not answer, another project
// opens, searches, changes and closes as usual.
func TestAProjectOnASilentDiskHoldsUpNoOther(t *testing.T) {
	c, root := indexFixture(t)
	writeIndexFile(t, root.Path, "a.txt", "alpha")
	silent := Root{ID: "silent", Path: t.TempDir()}
	writeIndexFile(t, silent.Path, "b.txt", "beta")

	var hanging atomic.Bool
	answer, asked := make(chan struct{}), make(chan struct{}, 64)
	c.Trees.places.resolve = func(path string) string {
		if path == silent.Path && hanging.Load() {
			asked <- struct{}{}
			<-answer
		}
		return repochange.PhysicalRoot(path)
	}
	waitIndex(t, c, silent)
	_, err := c.Snapshot(t.Context(), "silent", []Root{silent})
	testutil.FailErr(t, "list the project that will hang", err)
	hanging.Store(true)

	structural := repochange.StructuralPathSet{Paths: []string{"b.txt"}}
	waiting := []func(){
		func() { c.InvalidateRootChange(silent.Path, []string{"b.txt"}, structural) },
		func() { c.adoptEpoch(silent.Path) },
		func() { c.Trees.invalidateDeclarations(silent.Path, nil) },
		func() { c.Literals.cache.invalidate(silent.Path, nil) },
		func() { c.CurrentSettled(t.Context(), "silent", []Root{silent}) },
		func() {
			if reader, _, err := c.Trees.OpenIndex(t.Context(), "silent", silent, 0); err == nil && reader != nil {
				_ = reader.Close()
			}
		},
	}
	var stuck sync.WaitGroup
	for _, wait := range waiting {
		stuck.Go(wait)
	}
	for range waiting {
		<-asked
	}

	if files := indexedFileCount(t, waitIndex(t, c, root)); files != 1 {
		t.Errorf("the other project has %d files, want 1", files)
	}
	writeIndexFile(t, root.Path, "c.txt", "gamma")
	c.InvalidateRootChange(root.Path, []string{"c.txt"}, repochange.StructuralPathSet{Paths: []string{"c.txt"}})
	if files := indexedFileCount(t, waitIndex(t, c, root)); files != 2 {
		t.Errorf("after a change the other project has %d files, want 2", files)
	}
	listed, err := c.Snapshot(t.Context(), "project", []Root{root})
	testutil.FailErr(t, "list the other project", err)
	if len(listed.Entries) != 2 {
		t.Errorf("the other project lists %d entries, want 2", len(listed.Entries))
	}
	testutil.FailErr(t, "close the other project", c.Trees.ReleaseTreeRoot(t.Context(), root.Path))

	hanging.Store(false)
	close(answer)
	stuck.Wait()
}

// A root reached through a link hears the changes reported for the folder behind it,
// also after the link leads elsewhere.
func TestARootHearsItsFolderUnderEveryName(t *testing.T) {
	c, base := indexFixture(t)
	first, second := filepath.Join(base.Path, "first"), filepath.Join(base.Path, "second")
	writeIndexFile(t, first, "one.txt", "1")
	writeIndexFile(t, second, "two.txt", "2")
	link := Root{ID: "link", Path: filepath.Join(base.Path, "link")}
	testutil.FailErr(t, "link", os.Symlink(first, link.Path))
	expect := func(when string, want ...string) {
		t.Helper()
		if got := indexedPaths(t, waitIndex(t, c, link), FileScope{}); !slices.Equal(got, want) {
			t.Errorf("%s: %q, want %q", when, got, want)
		}
	}
	expect("behind the link", "one.txt")
	writeIndexFile(t, first, "one-more.txt", "1")
	c.InvalidateRoot(first, "one-more.txt")
	expect("after a change of the folder", "one-more.txt", "one.txt")

	testutil.FailErr(t, "unlink", os.Remove(link.Path))
	testutil.FailErr(t, "link elsewhere", os.Symlink(second, link.Path))
	expect("behind the moved link", "two.txt")
	writeIndexFile(t, second, "two-more.txt", "2")
	c.InvalidateRoot(second, "two-more.txt")
	expect("after a change behind the moved link", "two-more.txt", "two.txt")

	testutil.FailErr(t, "remove the folder", os.RemoveAll(second))
	writeIndexFile(t, second, "new.txt", "3")
	c.InvalidateRoot(link.Path)
	expect("after another folder took its place", "new.txt")
}

// While a root's path leads to no folder, what was read from the folder it led to is
// not reported as current without a word.
func TestAPathThatLostItsFolderIsNotCurrent(t *testing.T) {
	c, base := indexFixture(t)
	root := Root{ID: "project", Path: filepath.Join(base.Path, "project")}
	writeIndexFile(t, root.Path, "one.txt", "1")
	if got := indexedPaths(t, waitIndex(t, c, root), FileScope{}); !slices.Equal(got, []string{"one.txt"}) {
		t.Fatalf("indexed %q", got)
	}
	testutil.FailErr(t, "move the folder away", os.Rename(root.Path, filepath.Join(base.Path, "elsewhere")))
	c.InvalidateRoot(root.Path)
	testutil.WaitFor(t, "the index says that the folder is gone", func() bool {
		reader, status, err := c.Trees.OpenIndex(t.Context(), "p", root, 250*time.Millisecond)
		if reader != nil {
			_ = reader.Close()
		}
		return err != nil || status.Error != ""
	})
	writeIndexFile(t, root.Path, "two.txt", "2")
	c.InvalidateRoot(root.Path)
	if got := indexedPaths(t, waitIndex(t, c, root), FileScope{}); !slices.Equal(got, []string{"two.txt"}) {
		t.Fatalf("after another folder took its place: %q", got)
	}
}
