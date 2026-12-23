//go:build darwin || linux

package fseffect

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"golang.org/x/sys/unix"
)

func TestReadPathOperationsUseTheSameContainedWalk(t *testing.T) {
	dir := t.TempDir()
	testutil.FailErr(t, "create directory", os.Mkdir(filepath.Join(dir, "inside"), 0700))
	testutil.FailErr(t, "seed target", os.WriteFile(filepath.Join(dir, "inside", "target"), []byte("ok"), 0600))
	testutil.FailErr(t, "create directory alias", os.Symlink("inside", filepath.Join(dir, "alias")))
	testutil.FailErr(t, "create leaf link", os.Symlink("target", filepath.Join(dir, "inside", "link")))
	root, err := OpenReadRoot(dir)
	testutil.FailErr(t, "open contained root", err)
	defer func() { _ = root.Close() }()
	canonical, err := root.Canonical("alias/link")
	testutil.FailErr(t, "resolve contained canonical name", err)
	if canonical != filepath.Join(root.Path(), "inside", "target") {
		t.Fatalf("canonical=%q", canonical)
	}
	target, err := root.Readlink("alias/link", nil)
	testutil.FailErr(t, "read contained link metadata", err)
	if target != "target" {
		t.Fatalf("link text=%q", target)
	}
	testutil.FailErr(t, "create escaping parent link", os.Symlink(t.TempDir(), filepath.Join(dir, "outside")))
	if _, err := root.Readlink("outside/link", nil); !errors.Is(err, ErrSymlink) {
		t.Fatalf("escaping link metadata=%v", err)
	}
	if _, err := root.Canonical("outside/target"); !errors.Is(err, ErrSymlink) {
		t.Fatalf("escaping canonical path=%v", err)
	}
}

func TestReadRootOpenCanonicalEntry(t *testing.T) {
	dir := t.TempDir()
	testutil.FailErr(t, "create directory", os.Mkdir(filepath.Join(dir, "inside"), 0o700))
	testutil.FailErr(t, "seed target", os.WriteFile(filepath.Join(dir, "inside", "target"), []byte("ok"), 0o600))
	testutil.FailErr(t, "create directory alias", os.Symlink("inside", filepath.Join(dir, "alias")))
	testutil.FailErr(t, "create leaf link", os.Symlink("target", filepath.Join(dir, "inside", "link")))
	testutil.FailErr(t, "create fifo", unix.Mkfifo(filepath.Join(dir, "pipe"), 0o600))

	root, err := OpenReadRoot(dir)
	testutil.FailErr(t, "open contained root", err)
	defer func() { _ = root.Close() }()

	for _, rootRel := range []string{"", "."} {
		if file, identity, isDir, err := root.OpenCanonicalEntry(rootRel); err != nil || !isDir || file != nil || identity != "" {
			t.Fatalf("root entry %q=(%v, %q, %v, %v)", rootRel, file, identity, isDir, err)
		}
	}
	if file, identity, isDir, err := root.OpenCanonicalEntry("inside"); err != nil || !isDir || file != nil || identity != "" {
		t.Fatalf("directory entry=(%v, %q, %v, %v)", file, identity, isDir, err)
	}

	opensBefore := root.DescriptorOpens()
	file, identity, isDir, err := root.OpenCanonicalEntry("inside/target")
	testutil.FailErr(t, "open canonical regular file", err)
	defer func() { _ = file.Close() }()
	if isDir || identity == "" || root.DescriptorOpens() <= opensBefore {
		t.Fatalf("regular file=(isDir=%v identity=%q opens=%d->%d)", isDir, identity, opensBefore, root.DescriptorOpens())
	}
	body, err := io.ReadAll(file)
	testutil.FailErr(t, "read opened file", err)
	if string(body) != "ok" {
		t.Fatalf("body=%q", string(body))
	}

	for _, bad := range []string{"../escape", "/abs", "bad\x00name", "inside/./target", "inside/../inside/target", "pipe"} {
		if f, identity, isDir, err := root.OpenCanonicalEntry(bad); !errors.Is(err, ErrInvalidPath) || f != nil || identity != "" || isDir {
			if f != nil {
				_ = f.Close()
			}
			t.Fatalf("invalid path %q=(%v, %q, %v, %v) want ErrInvalidPath", bad, f, identity, isDir, err)
		}
	}
	for _, link := range []string{"inside/link", "alias/target"} {
		if f, identity, isDir, err := root.OpenCanonicalEntry(link); !errors.Is(err, ErrSymlink) || f != nil || identity != "" || isDir {
			if f != nil {
				_ = f.Close()
			}
			t.Fatalf("symlink path %q=(%v, %q, %v, %v) want ErrSymlink", link, f, identity, isDir, err)
		}
	}
	if f, identity, isDir, err := root.OpenCanonicalEntry("inside/missing"); !errors.Is(err, os.ErrNotExist) || f != nil || identity != "" || isDir {
		if f != nil {
			_ = f.Close()
		}
		t.Fatalf("missing path=(%v, %q, %v, %v) want os.ErrNotExist", f, identity, isDir, err)
	}
}
