//go:build linux

package fseffect

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/lycaon/lycaon/internal/testutil"
)

// withoutNoReplace stands in a filesystem, such as NFS, that refuses
// RENAME_NOREPLACE.
func withoutNoReplace(t *testing.T) {
	t.Helper()
	previous := renameat2
	renameat2 = func(int, string, int, string, uint) error { return unix.EINVAL }
	t.Cleanup(func() { renameat2 = previous })
}

func TestRenameNoReplaceFallsBackWithoutKernelSupport(t *testing.T) {
	withoutNoReplace(t)
	root := t.TempDir()
	testutil.FailErr(t, "seed file", os.WriteFile(filepath.Join(root, "file"), []byte("saved"), 0o600))
	testutil.FailErr(t, "publish file", renameIdentifiedEntry(t, root, "file", "published"))
	if _, err := os.Lstat(filepath.Join(root, "file")); !os.IsNotExist(err) {
		t.Fatalf("source remained after publication: %v", err)
	}
	if body, err := os.ReadFile(filepath.Join(root, "published")); err != nil || string(body) != "saved" {
		t.Fatalf("published file = %q, %v", body, err)
	}
	testutil.FailErr(t, "seed link", os.Symlink("published", filepath.Join(root, "link")))
	testutil.FailErr(t, "publish link", renameIdentifiedEntry(t, root, "link", "moved-link"))
	if target, err := os.Readlink(filepath.Join(root, "moved-link")); err != nil || target != "published" {
		t.Fatalf("moved link = %q, %v", target, err)
	}
	testutil.FailErr(t, "seed folder", os.Mkdir(filepath.Join(root, "folder"), 0o700))
	testutil.FailErr(t, "seed folder content", os.WriteFile(filepath.Join(root, "folder", "inside"), nil, 0o600))
	testutil.FailErr(t, "publish folder", renameIdentifiedEntry(t, root, "folder", "moved-folder"))
	if _, err := os.Stat(filepath.Join(root, "moved-folder", "inside")); err != nil {
		t.Fatalf("published folder content: %v", err)
	}
}

func TestRenameNoReplaceFallbackPreservesOccupants(t *testing.T) {
	withoutNoReplace(t)
	root := t.TempDir()
	testutil.FailErr(t, "seed source", os.WriteFile(filepath.Join(root, "source"), []byte("saved"), 0o600))
	testutil.FailErr(t, "seed occupant", os.WriteFile(filepath.Join(root, "dest"), []byte("new"), 0o600))
	if err := renameIdentifiedEntry(t, root, "source", "dest"); !os.IsExist(err) {
		t.Fatalf("file over occupant: %v", err)
	}
	testutil.FailErr(t, "seed folder", os.Mkdir(filepath.Join(root, "folder"), 0o700))
	testutil.FailErr(t, "seed folder occupant", os.Mkdir(filepath.Join(root, "taken"), 0o700))
	if err := renameIdentifiedEntry(t, root, "folder", "taken"); !os.IsExist(err) {
		t.Fatalf("folder over occupant: %v", err)
	}
	for name, want := range map[string]string{"source": "saved", "dest": "new"} {
		body, err := os.ReadFile(filepath.Join(root, name))
		testutil.FailErr(t, "read "+name, err)
		if string(body) != want {
			t.Fatalf("%s = %q, want %q", name, body, want)
		}
	}
	if _, err := os.Stat(filepath.Join(root, "folder")); err != nil {
		t.Fatalf("refused folder lost: %v", err)
	}
}

func TestRemovalWithoutExclusiveRenameKeepsSource(t *testing.T) {
	withoutNoReplace(t)
	r, dir, id := removalFixture(t)
	if err := r.Remove(PathLocation(dir), id); !errors.Is(err, ErrUnsupported) {
		t.Fatal("conditional removal used a non-atomic move")
	}
	if body, err := os.ReadFile(filepath.Join(dir, "item")); err != nil || string(body) != "mine" {
		t.Fatalf("remaining source = %q, %v", body, err)
	}
}

func TestConditionalRemoveWithoutExclusiveRename(t *testing.T) {
	withoutNoReplace(t)
	for _, kind := range []string{"file", "link"} {
		for _, value := range []string{"old", "changed"} {
			t.Run(kind+"/"+value, func(t *testing.T) {
				root := t.TempDir()
				name := filepath.Join(root, "item")
				req := RemoveRequest{Kind: RemoveFile, Location: PathLocation(name)}
				read := os.Readlink
				checked := false
				if kind == "link" {
					testutil.FailErr(t, "create link", os.Symlink(value, name))
					req.Kind = RemoveLink
					req.LinkSHA256 = linkDigestHex("old")
				} else {
					testutil.FailErr(t, "create file", os.WriteFile(name, []byte(value), 0o600))
					read = func(name string) (string, error) {
						body, err := os.ReadFile(name)
						return string(body), err
					}
					req.BeforeCommit = func(target Target) error {
						checked = true
						info, err := target.Lstat()
						if err != nil {
							return err
						}
						if info.Size() != 3 {
							return ErrPostcondition
						}
						return nil
					}
				}
				_, err := Remove(req)
				if kind == "file" && !checked {
					t.Fatalf("file was not checked: %v", err)
				}
				if value == "old" {
					testutil.FailErr(t, "remove matching entry", err)
					if _, err := os.Lstat(name); !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("matching entry still present: %v", err)
					}
				} else if got, readErr := read(name); err == nil || got != value || readErr != nil {
					t.Fatalf("changed entry = %q, %v after removal returned %v", got, readErr, err)
				}
			})
		}
	}
}
