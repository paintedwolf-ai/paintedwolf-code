//go:build darwin || linux

package gitrepo_test

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/testutil"
	"golang.org/x/sys/unix"
)

func TestDirectFileKeepsTheHeldParent(t *testing.T) {
	parent := t.TempDir()
	dir := filepath.Join(parent, "repo")
	testutil.FailErr(t, "make repository folder", os.Mkdir(dir, 0o700))
	root, err := os.OpenRoot(dir)
	testutil.FailErr(t, "hold folder", err)
	t.Cleanup(func() { _ = root.Close() })
	testutil.FailErr(t, "write published file", root.WriteFile("index", []byte("old"), 0o600))
	testutil.FailErr(t, "add in-folder link", root.Symlink("index", "link"))
	testutil.FailErr(t, "make pipe", unix.Mkfifo(filepath.Join(dir, "pipe"), 0o600))
	testutil.FailErr(t, "move folder", os.Rename(dir, filepath.Join(parent, "held")))
	testutil.FailErr(t, "replace folder", os.Mkdir(dir, 0o700))
	testutil.FailErr(t, "write new file", os.WriteFile(filepath.Join(dir, "index"), []byte("new"), 0o600))

	f, err := gitrepo.OpenDirectFileIn(root, "index")
	testutil.FailErr(t, "open published file", err)
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(f)
	testutil.FailErr(t, "read published file", err)
	if string(data) != "old" {
		t.Fatalf("read %q from a different folder", data)
	}
	for _, name := range []string{"link", "pipe", ".", "..", "./index", "../repo/index", filepath.Join(dir, "index")} {
		file, err := gitrepo.OpenDirectFileIn(root, name)
		if file != nil {
			_ = file.Close()
			t.Fatalf("opened %q", name)
		}
		if !errors.Is(err, gitrepo.ErrNotAFile) {
			t.Fatalf("refused %q with %v", name, err)
		}
	}
}
