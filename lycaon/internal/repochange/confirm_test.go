//go:build darwin || linux

package repochange

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/testutil"
	"golang.org/x/sys/unix"
)

// readTree records every folder and file under root, as an answer built from
// the whole tree would.
func readTree(t *testing.T, root string) *Evidence {
	t.Helper()
	evidence := &Evidence{}
	testutil.FailErr(t, "read tree", filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		file, err := os.Open(path)
		if err != nil {
			return err
		}
		defer func() { _ = file.Close() }()
		if entry.IsDir() {
			return evidence.ReadFolder(filepath.ToSlash(rel), file)
		}
		floor := fspath.FileChangeFloor(file)
		info, err := file.Stat()
		if err != nil {
			return err
		}
		evidence.ReadFile(filepath.ToSlash(rel), info, floor)
		return nil
	}))
	return evidence
}

// Every way of changing a tree must withdraw the answer read from it, with no
// event involved.
func TestConfirmFindsEveryChangeOnDisk(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(root string) error
		want   []string
	}{
		"nothing": {func(string) error { return nil }, nil},
		"new file": {func(root string) error {
			return os.WriteFile(filepath.Join(root, "a/deep/new"), []byte("x"), 0o600)
		}, []string{"a/deep"}},
		"new folder": {func(root string) error { return os.Mkdir(filepath.Join(root, "b"), 0o700) }, []string{"."}},
		"deleted file": {func(root string) error { return os.Remove(filepath.Join(root, "a/file")) },
			[]string{"a", "a/file"}},
		"renamed folder": {func(root string) error {
			return os.Rename(filepath.Join(root, "a/deep"), filepath.Join(root, "a/moved"))
		}, []string{"a", "a/deep", "a/deep/file"}},
		"same size and modification time": {func(root string) error {
			path := filepath.Join(root, "a/file")
			info, err := os.Stat(path)
			if err != nil {
				return err
			}
			if err := os.WriteFile(path, []byte("two"), 0o600); err != nil {
				return err
			}
			return os.Chtimes(path, info.ModTime(), info.ModTime())
		}, []string{"a/file"}},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			testutil.FailErr(t, "create folders", os.MkdirAll(filepath.Join(root, "a/deep"), 0o700))
			for _, rel := range []string{"a/file", "a/deep/file"} {
				testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(root, rel), []byte("one"), 0o600))
			}
			var evidence *Evidence
			testutil.WaitFor(t, "the clock passes the last change", func() bool {
				evidence = readTree(t, root)
				changed, err := evidence.Confirm(t.Context(), root)
				testutil.FailErr(t, "confirm", err)
				return len(changed) == 0
			})
			testutil.FailErr(t, "change the tree", tc.change(root))
			got, err := evidence.Confirm(t.Context(), root)
			testutil.FailErr(t, "confirm", err)
			if !slices.Equal(got, tc.want) {
				t.Fatalf("changed = %v, want %v", got, tc.want)
			}
		})
	}
}

// Some file systems keep both change times when two entries change places, so
// an entry with equal facts and another identity is a change.
func TestConfirmFindsAnotherEntryWithEqualTimes(t *testing.T) {
	root := t.TempDir()
	testutil.FailErr(t, "create folder", os.Mkdir(filepath.Join(root, "folder"), 0o700))
	testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(root, "file"), []byte("one"), 0o600))
	var evidence *Evidence
	testutil.WaitFor(t, "the clock passes the last change", func() bool {
		evidence = readTree(t, root)
		changed, err := evidence.Confirm(t.Context(), root)
		testutil.FailErr(t, "confirm", err)
		return len(changed) == 0
	})
	exchanged := []string{"file", "folder"}
	for _, rel := range exchanged {
		before := evidence.paths[rel]
		before.seen.Identity.Inode++
		evidence.paths[rel] = before
	}
	changed, err := evidence.Confirm(t.Context(), root)
	testutil.FailErr(t, "confirm", err)
	if !slices.Equal(changed, exchanged) {
		t.Fatalf("changed = %v, want %v", changed, exchanged)
	}
}

// A file rewritten right after the read is found, whether the platform gives the
// second write a change time of its own or not.
func TestConfirmFindsChangesInTheClockTickOfTheRead(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "file")
	for n := range 200 {
		testutil.FailErr(t, "write file", os.WriteFile(path, fmt.Appendf(nil, "a%03d", n), 0o600))
		evidence := readTree(t, root)
		testutil.FailErr(t, "write the same size again", os.WriteFile(path, fmt.Appendf(nil, "b%03d", n), 0o600))
		changed, err := evidence.Confirm(t.Context(), root)
		testutil.FailErr(t, "confirm", err)
		if !slices.Contains(changed, "file") {
			t.Fatalf("round %d: the changed file was taken as unchanged", n)
		}
	}
}

// A program that mapped the file before the read can change it without a write.
func TestConfirmFindsStoresThroughAnEarlierMapping(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "file")
	testutil.FailErr(t, "write file", os.WriteFile(path, []byte("one"), 0o600))
	file, err := os.OpenFile(path, os.O_RDWR, 0)
	testutil.FailErr(t, "open file", err)
	mapped, err := unix.Mmap(int(file.Fd()), 0, 3, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	testutil.FailErr(t, "map file", errors.Join(err, file.Close()))
	mapped[0] = 'x'
	evidence := readTree(t, root)
	mapped[0] = 'y'
	testutil.FailErr(t, "close the mapping", unix.Munmap(mapped))
	changed, err := evidence.Confirm(t.Context(), root)
	testutil.FailErr(t, "confirm", err)
	if !slices.Contains(changed, "file") {
		t.Fatal("the changed file was taken as unchanged")
	}
}

// Where the platform promises nothing about change times, equal facts prove
// nothing.
func TestConfirmTrustsOnlyMeasuredFileSystems(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "file")
	testutil.FailErr(t, "write file", os.WriteFile(path, []byte("one"), 0o600))
	info, err := os.Stat(path)
	testutil.FailErr(t, "stat file", err)
	evidence := &Evidence{}
	evidence.ReadFile("file", info, fspath.ChangeFloor{})
	changed, err := evidence.Confirm(t.Context(), root)
	testutil.FailErr(t, "confirm", err)
	if !slices.Equal(changed, []string{"file"}) {
		t.Fatalf("changed = %v, want the file", changed)
	}
	moved, err := evidence.Moved(t.Context(), root)
	testutil.FailErr(t, "compare", err)
	if len(moved) != 0 {
		t.Fatalf("moved = %v although nothing differs", moved)
	}
}
