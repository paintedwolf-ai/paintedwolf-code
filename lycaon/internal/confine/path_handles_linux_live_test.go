//go:build linux

package confine_test

import (
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
)

// openPathHandles makes one entry of each kind and opens it with openat2 as a
// handle that only names it, then uses the handle.
const openPathHandles = `
import ctypes, errno, os, socket
libc = ctypes.CDLL(None, use_errno=True)
def handle(path, flags=0, resolve=0):
    how = (ctypes.c_uint64 * 3)(os.O_PATH | os.O_CLOEXEC | flags, 0, resolve)
    fd = libc.syscall(437, -100, path.encode(), how, 24)
    if fd < 0: raise OSError(ctypes.get_errno(), path)
    return fd
os.makedirs("folder/inner"); open("file", "w").write("content"); os.symlink("file", "link"); os.mkfifo("fifo")
s = socket.socket(socket.AF_UNIX); s.bind("socket")
BENEATH = 8
for path, flags, resolve in (("folder", 0, 0), ("folder/", os.O_DIRECTORY | os.O_NOFOLLOW, BENEATH), ("folder/inner", os.O_DIRECTORY, 0)):
    fd = handle(path, flags, resolve)
    os.mkdir("made", dir_fd=fd)
    assert os.listdir(path) and os.fstat(fd).st_ino == os.stat(path).st_ino, path
    os.rmdir("made", dir_fd=fd)
for path in ("file", "link"):
    fd = handle(path)
    assert open("/proc/self/fd/%d" % fd).read() == "content", path
def refused(want, path, flags=0):
    try: handle(path, flags)
    except OSError as e: assert e.errno == want, (path, e)
    else: raise SystemExit(path + " was opened")
for path, flags in (("link", os.O_NOFOLLOW), ("fifo", 0), ("socket", 0)): refused(errno.ENOSYS, path, flags)
refused(errno.ENOENT, "missing")
print("done")
`

// A program may hold a folder or file by a handle that only names it, as tar
// does with each folder it unpacks. What cannot be handed over that way reads
// as a kernel without the call.
func TestConfinedProgramHoldsEntriesByPathHandle(t *testing.T) {
	self := requireLiveBoundary(t)
	project := resolvedDir(t)
	c := confine.Confinement{Roots: []string{project}, Network: confine.NetworkDeny}
	code, out := confinedRun(t, self, c, "/bin/sh", "-c", "cd '"+project+"' && python3 -I -c '"+openPathHandles+"'")
	if code != 0 || out != "done\n" {
		t.Fatalf("exit %d: %s", code, out)
	}
}

func TestConfinedTarUnpacksFolders(t *testing.T) {
	self := requireLiveBoundary(t)
	project := resolvedDir(t)
	c := confine.Confinement{Roots: []string{project}, Network: confine.NetworkDeny}
	code, out := confinedRun(t, self, c, "/bin/sh", "-c", "cd '"+project+"' && mkdir -p from/a/b to && echo one > from/a/b/file && tar -C from -cf - . | tar -C to -xf - && cat to/a/b/file")
	if code != 0 || out != "one\n" {
		t.Fatalf("exit %d: %s", code, out)
	}
}

func resolvedDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}
