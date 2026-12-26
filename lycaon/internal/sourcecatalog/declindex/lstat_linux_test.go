//go:build linux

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

func TestLinuxRootLstat(t *testing.T) {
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
		if o.rootFD >= 0 && !o.fallback.Load() {
			if _, ok := got.(*rootStatInfo); !ok {
				t.Fatalf("%s: did not use openat2 descriptor", rel)
			}
		}
		if got.Mode() != want.Mode() || got.Size() != want.Size() || got.Name() != want.Name() ||
			got.IsDir() != want.IsDir() || !got.ModTime().Equal(want.ModTime()) ||
			!sameRootFile(got, want) || !reflect.DeepEqual(got.Sys(), want.Sys()) {
			t.Errorf("%s: got %+v want %+v", rel, got.Sys(), want.Sys())
		}
	}

	for _, rel := range []string{"parentlink/f", "outside/f"} {
		if _, e := lstatInRoot(root, o, rel); !errors.Is(e, syscall.ELOOP) {
			t.Errorf("%s: got %v, want ELOOP", rel, e)
		}
	}
	if _, e := lstatInRoot(root, o, "sub/f/child"); !errors.Is(e, syscall.ENOTDIR) {
		t.Errorf("sub/f/child: got %v, want ENOTDIR", e)
	}
	for _, rel := range []string{"../f", "sub/../sub/f", "/etc/passwd", "sub//f", "sub/./f", "sub/f\x00"} {
		if _, e := lstatInRoot(root, o, rel); !errors.Is(e, os.ErrInvalid) {
			t.Errorf("%q: got %v, want ErrInvalid", rel, e)
		}
	}

	// Exported LstatInRoot and fallback walk must enforce the same no-parent-symlink guarantee.
	if _, e := LstatInRoot(root, "parentlink/f"); !errors.Is(e, syscall.ELOOP) {
		t.Errorf("LstatInRoot(parentlink/f): got %v, want ELOOP", e)
	}
	o.fallback.Store(true)
	fb, e := lstatInRoot(root, o, "sub/f")
	testutil.FailErr(t, "fallback snapshot", e)
	if _, ok := fb.(*rootStatInfo); ok {
		t.Fatal("fallback unexpectedly returned rootStatInfo")
	}
	if _, e := lstatInRoot(root, o, "parentlink/f"); !errors.Is(e, syscall.ELOOP) {
		t.Errorf("fallback parentlink/f: got %v, want ELOOP", e)
	}
	if _, e := lstatInRoot(root, o, "sub/f/child"); !errors.Is(e, syscall.ENOTDIR) {
		t.Errorf("fallback sub/f/child: got %v, want ENOTDIR", e)
	}
	if _, e := lstatInRoot(root, o, "."); e != nil {
		t.Errorf("lstatInRoot(.): got %v", e)
	}
	if _, e := LstatInRoot(nil, "sub/f"); !errors.Is(e, os.ErrInvalid) {
		t.Errorf("LstatInRoot(nil): got %v, want ErrInvalid", e)
	}
	if sameRootFile(nil, fb) {
		t.Error("sameRootFile(nil, fb) = true, want false")
	}
	for _, tc := range []struct {
		raw  uint32
		want os.FileMode
	}{
		{syscall.S_IFBLK | 0o600, os.ModeDevice | 0o600},
		{syscall.S_IFCHR | 0o600, os.ModeDevice | os.ModeCharDevice | 0o600},
		{syscall.S_IFSOCK | 0o600, os.ModeSocket | 0o600},
		{0o600, os.ModeIrregular | 0o600},
	} {
		if got := statModeToFileMode(tc.raw); got != tc.want {
			t.Errorf("statModeToFileMode(%#x) = %v, want %v", tc.raw, got, tc.want)
		}
	}
}
