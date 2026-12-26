//go:build darwin

package declindex

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"golang.org/x/sys/unix"
)

func TestDarwinRootLstat(t *testing.T) {
	d := filepath.Join(t.TempDir(), "root")
	testutil.FailErr(t, "mkdir root", os.Mkdir(d, 0o700))
	testutil.FailErr(t, "mkdir subdirectory", os.Mkdir(filepath.Join(d, "sub"), 0o700))
	path := filepath.Join(d, "sub", "f")
	testutil.FailErr(t, "write source", os.WriteFile(path, []byte("payload"), 0o640))
	testutil.FailErr(t, "set permissions", os.Chmod(path, os.ModeSticky|os.ModeSetuid|os.ModeSetgid|0o711))
	testutil.FailErr(t, "add hard link", os.Link(path, filepath.Join(d, "hard")))
	testutil.FailErr(t, "create FIFO", unix.Mkfifo(filepath.Join(d, "pipe"), 0o600))
	testutil.FailErr(t, "make parent symlink", os.Symlink("sub", filepath.Join(d, "parentlink")))
	testutil.FailErr(t, "make leaf symlink", os.Symlink("sub/f", filepath.Join(d, "leaflink")))
	testutil.FailErr(t, "link outside root", os.Symlink(t.TempDir(), filepath.Join(d, "outside")))
	root, err := os.OpenRoot(d)
	testutil.FailErr(t, "open root", err)
	defer func() { testutil.FailErr(t, "close root", root.Close()) }()
	o := newRootFileOpener(root)
	defer func() { testutil.FailErr(t, "close opener", o.Close()) }()
	for _, rel := range []string{"sub", "sub/f", "hard", "leaflink", "pipe"} {
		want, e := root.Lstat(rel)
		testutil.FailErr(t, "portable lstat", e)
		got, e := lstatInRoot(root, o, rel)
		testutil.FailErr(t, "anchored lstat", e)
		if darwinNoFollowStat && o.rootFD >= 0 {
			if _, ok := got.(*rootStatInfo); !ok {
				t.Fatalf("%s: did not use descriptor", rel)
			}
		}
		if got.Mode() != want.Mode() || got.Size() != want.Size() || got.Name() != want.Name() ||
			got.IsDir() != want.IsDir() || got.ModTime() != want.ModTime() ||
			!sameRootFile(got, want) || !reflect.DeepEqual(got.Sys(), want.Sys()) {
			t.Errorf("%s: got %+v want %+v", rel, got.Sys(), want.Sys())
		}
	}
	if darwinNoFollowStat && o.rootFD >= 0 {
		for _, rel := range []string{"parentlink/f", "outside/f"} {
			if _, e := lstatInRoot(root, o, rel); !errors.Is(e, syscall.ELOOP) {
				t.Errorf("%s: got %v", rel, e)
			}
		}
	}
	for _, rel := range []string{"../f", "sub/../sub/f", "/etc/passwd", "sub//f", "sub/./f", "sub/f\x00"} {
		if _, e := lstatInRoot(root, o, rel); !errors.Is(e, os.ErrInvalid) {
			t.Errorf("%q: got %v", rel, e)
		}
	}
	orig, e := lstatInRoot(root, o, "hard")
	testutil.FailErr(t, "snapshot original", e)
	testutil.FailErr(t, "move original", os.Rename(path, path+".moved"))
	testutil.FailErr(t, "create replacement", os.WriteFile(path, []byte("payload"), 0o640))
	fresh, e := lstatInRoot(root, o, "sub/f")
	testutil.FailErr(t, "snapshot replacement", e)
	if sameRootFile(orig, fresh) {
		t.Fatal("replaced file identity matched")
	}
	// Replacing the root path must never redirect the held descriptor.
	testutil.FailErr(t, "move root", os.Rename(d, d+"-held"))
	testutil.FailErr(t, "replace root", os.Mkdir(d, 0o700))
	held, e := lstatInRoot(root, o, "sub/f")
	testutil.FailErr(t, "snapshot through held root", e)
	if !sameRootFile(held, fresh) {
		t.Fatal("held descriptor identity changed")
	}
	o.fallback.Store(true)
	fb, e := lstatInRoot(root, o, "sub/f")
	testutil.FailErr(t, "fallback snapshot", e)
	if _, ok := fb.(*rootStatInfo); ok || !sameRootFile(fb, fresh) {
		t.Fatal("root fallback failed")
	}
	if _, e := lstatInRoot(root, o, "parentlink/f"); !errors.Is(e, syscall.ELOOP) {
		t.Errorf("fallback parentlink/f: got %v, want ELOOP", e)
	}
	if _, e := lstatInRoot(root, o, "sub/f/child"); !errors.Is(e, syscall.ENOTDIR) {
		t.Errorf("fallback sub/f/child: got %v, want ENOTDIR", e)
	}
	if statModeToFileMode(syscall.S_IFWHT) != os.ModeDevice {
		t.Fatal("whiteout must not appear regular")
	}
}
