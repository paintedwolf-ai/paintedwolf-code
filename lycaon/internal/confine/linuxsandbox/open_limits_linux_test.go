//go:build linux

package linuxsandbox

import (
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/lycaon/lycaon/internal/testutil"
)

// linkedTree makes a folder to open from, a folder outside it, and links of
// every kind between them, and returns the paths to open.
func linkedTree(t *testing.T) (string, []string) {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve the fixture folder", err)
	root, outside := filepath.Join(base, "root"), filepath.Join(base, "outside")
	for _, dir := range []string{filepath.Join(root, "sub"), outside} {
		testutil.FailErr(t, "make "+dir, os.MkdirAll(dir, 0o700))
	}
	for _, file := range []string{filepath.Join(root, "file"), filepath.Join(root, "sub", "file"), filepath.Join(outside, "file")} {
		testutil.FailErr(t, "make "+file, os.WriteFile(file, nil, 0o600))
	}
	paths := []string{"file", "new", "sub/file", "sub/new"}
	for name, target := range map[string]string{
		"to-file":          "file",
		"to-new":           "new",
		"to-sub":           "sub/file",
		"sub/up":           "../file",
		"sub/up-to-new":    "../new",
		"up-and-back":      "../root/file",
		"out":              "../outside/file",
		"out-to-new":       "../outside/new",
		"absolute-in":      filepath.Join(root, "file"),
		"absolute-out":     filepath.Join(outside, "file"),
		"absolute-to-new":  filepath.Join(outside, "new"),
		"absolute-in-root": "/file",
		"chain":            "to-sub",
		"chain-out":        "sub/chain-out",
		"sub/chain-out":    "../out-to-new",
		"loop":             "loop",
		"to-folder":        "sub",
		"to-parent":        "..",
	} {
		testutil.FailErr(t, "link "+name, os.Symlink(target, filepath.Join(root, name)))
		paths = append(paths, name)
	}
	return root, paths
}

// A performed open answers what the kernel would have answered the caller,
// whatever limits the caller put on how its path may resolve.
func TestPerformedOpensKeepTheCallersLimits(t *testing.T) {
	limits := []uint64{unix.RESOLVE_NO_XDEV, unix.RESOLVE_NO_MAGICLINKS, unix.RESOLVE_NO_SYMLINKS, unix.RESOLVE_BENEATH, unix.RESOLVE_IN_ROOT}
	ways := []uint64{unix.O_WRONLY, unix.O_WRONLY | unix.O_CREAT, unix.O_WRONLY | unix.O_CREAT | unix.O_EXCL, unix.O_WRONLY | unix.O_NOFOLLOW, unix.O_RDONLY | unix.O_TRUNC}
	f := newCreationFloors(Filesystem{WriteRoots: []string{"/"}})
	// Both sides open the same tree, which each attempt leaves as it was.
	root, paths := linkedTree(t)
	dir := openFolder(t, root)
	defer func() { _ = unix.Close(dir) }()
	handle, err := os.Open(filepath.Join(root, "file"))
	testutil.FailErr(t, "hold a file", err)
	defer func() { _ = handle.Close() }()
	magic := "/proc/self/fd/" + strconv.Itoa(int(handle.Fd()))
	testutil.FailErr(t, "link to a held file", os.Symlink(magic, filepath.Join(root, "to-magic")))
	paths = append(paths, "to-magic", magic)
	before := treeOf(t, filepath.Dir(root))

	reached := func(fd int, errno unix.Errno) string {
		if fd < 0 {
			return errno.Error()
		}
		defer func() { _ = unix.Close(fd) }()
		where, err := objectPath(fd)
		testutil.FailErr(t, "name what was opened", err)
		return where
	}
	restore := func() {
		_ = filepath.WalkDir(filepath.Dir(root), func(path string, _ fs.DirEntry, _ error) error {
			if filepath.Base(path) == "new" {
				return os.Remove(path)
			}
			return nil
		})
	}
	refused := 0
	for mask := range 1 << len(limits) {
		var resolve uint64
		for i, limit := range limits {
			if mask&(1<<i) != 0 {
				resolve |= limit
			}
		}
		for _, flags := range ways {
			for _, path := range paths {
				spellings := []string{path}
				if !filepath.IsAbs(path) {
					spellings = append(spellings, "./"+path, "sub/../"+path)
				}
				for _, spelled := range spellings {
					call := pathCall{Op: callOpen, Path: spelled, Flags: flags, Resolve: resolve}
					if flags&unix.O_CREAT != 0 {
						call.Mode = 0o600
					}
					fd, err := unix.Openat2(dir, spelled, &unix.OpenHow{Flags: flags, Mode: uint64(call.Mode), Resolve: resolve})
					if err != nil {
						fd = -1
						refused++
					}
					want := reached(fd, errnoOf(err, 0))
					restore()
					result, opened := f.perform(call, []int{dir})
					got := reached(opened, unix.Errno(result.Errno))
					restore()
					if got != want {
						t.Errorf("open %q flags %#x limits %#x: got %s, want %s", spelled, flags, resolve, got, want)
					}
				}
			}
		}
	}
	if refused == 0 {
		t.Error("the kernel refused nothing: the limits were not tried")
	}
	if after := treeOf(t, filepath.Dir(root)); len(after) != len(before) {
		t.Errorf("the tree holds %q, want %q", after, before)
	}
}
