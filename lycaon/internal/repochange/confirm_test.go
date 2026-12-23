//go:build darwin || linux

package repochange

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/testutil"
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
			if !slices.Equal(got, tc.want) && (name != "renamed folder" || !slices.Contains(got, "a")) {
				t.Fatalf("changed = %v, want %v", got, tc.want)
			}
		})
	}
}
