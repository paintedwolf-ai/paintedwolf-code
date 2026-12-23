package git

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/go-git/go-billy/v5"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

// The object reader's filesystem grants reads of regular metadata files and
// nothing else: every write, link, temporary file, lock or rebase fails.
func TestLocalStoreGrantsOnlyRegularReads(t *testing.T) {
	root := t.TempDir()
	gittest.Init(t, root)
	store, err := openStore(root)
	testutil.FailErr(t, "open store", err)
	defer func() { _ = store.root.Close() }()
	f, err := store.OpenFile("HEAD", os.O_RDONLY, 0)
	testutil.FailErr(t, "read HEAD", err)
	if err := f.Lock(); !errors.Is(err, fs.ErrPermission) {
		t.Errorf("lock = %v", err)
	}
	if err := f.Unlock(); !errors.Is(err, fs.ErrPermission) {
		t.Errorf("unlock = %v", err)
	}
	testutil.FailErr(t, "close", f.Close())
	if entries, err := store.ReadDir("refs"); err != nil || len(entries) == 0 {
		t.Fatalf("refs = %d entries, %v", len(entries), err)
	}
	if _, err := store.Open("refs"); !errors.Is(err, fs.ErrPermission) {
		t.Errorf("opened a directory as a file: %v", err)
	}
	_, create := store.Create("x")
	_, temp := store.TempFile("", "x")
	_, link := store.Readlink("HEAD")
	_, chroot := store.Chroot("refs")
	_, write := store.OpenFile("HEAD", os.O_RDWR, 0)
	for name, err := range map[string]error{
		"create": create, "temp": temp, "readlink": link, "chroot": chroot, "write": write,
		"symlink": store.Symlink("HEAD", "x"), "mkdir": store.MkdirAll("x", 0o700),
		"remove": store.Remove("HEAD"), "rename": store.Rename("HEAD", "x"),
	} {
		if !errors.Is(err, fs.ErrPermission) {
			t.Errorf("%s = %v, want permission refused", name, err)
		}
	}
	if store.Capabilities()&^(billy.ReadCapability|billy.SeekCapability) != 0 {
		t.Errorf("capabilities = %v beyond read and seek", store.Capabilities())
	}
	if _, err := os.Lstat(filepath.Join(root, ".git", "x")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("store wrote metadata: %v", err)
	}
}
