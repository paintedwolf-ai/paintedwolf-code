//go:build linux

package confine_test

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/confinetest"
	"github.com/lycaon/lycaon/internal/testutil"
)

// openPathHandles makes one entry of each kind and opens it with openat2 as a
// handle that only names it, then uses the handle.
const openPathHandles = `
import ctypes, errno, os
libc = ctypes.CDLL(None, use_errno=True)
def handle(path, flags=0, resolve=0):
    how = (ctypes.c_uint64 * 3)(os.O_PATH | os.O_CLOEXEC | flags, 0, resolve)
    fd = libc.syscall(437, -100, path.encode(), how, 24)
    if fd < 0: raise OSError(ctypes.get_errno(), path)
    return fd
os.makedirs("folder/inner"); open("file", "w").write("content"); os.symlink("file", "link"); os.mkfifo("fifo")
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
	listener, err := net.Listen("unix", filepath.Join(project, "socket"))
	testutil.FailErr(t, "socket", err)
	defer func() { _ = listener.Close() }()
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

// readThroughHandles opens each path as tar does and by plain listing, and
// reports every content it reaches: the folder's listing and the files below it.
const readThroughHandles = `
import ctypes, json, os, sys
libc = ctypes.CDLL(None, use_errno=True)
def handle(path, resolve):
    how = (ctypes.c_uint64 * 3)(os.O_PATH | os.O_CLOEXEC | os.O_NOFOLLOW, 0, resolve)
    parent = os.open(os.path.dirname(path), os.O_PATH)
    try:
        fd = libc.syscall(437, parent, os.path.basename(path).encode(), how, 24)
    finally:
        os.close(parent)
    if fd < 0: raise OSError(ctypes.get_errno(), path)
    return fd
def attempt(out, name, do):
    try: out[name] = do()
    except OSError as e: out[name] = None
def read(fd):
    with os.fdopen(fd) as f: return f.read()
print("ready", flush=True); sys.stdin.readline()
found = {}
for path in json.loads(sys.argv[1]):
    out = found[path] = {}
    attempt(out, "listed path", lambda: " ".join(os.listdir(path)))
    for resolve in (0, 8):
        try: fd = handle(path, resolve)
        except OSError: continue
        attempt(out, "listed %d" % resolve, lambda: " ".join(os.listdir(fd)))
        attempt(out, "below %d" % resolve, lambda: read(os.open("content", os.O_RDONLY, dir_fd=fd)))
        attempt(out, "read %d" % resolve, lambda: read(os.dup(fd)))
        attempt(out, "opened again %d" % resolve, lambda: open("/proc/self/fd/%d" % fd).read())
print(json.dumps(found))
`

// A handle reads only what the program may read: nothing of a protected
// folder or file, whether it was there at the start or appeared since.
func TestPathHandleReadsNothingProtected(t *testing.T) {
	self := requireLiveBoundary(t)
	home, project := outsideTemporaryWriteRoots(t), resolvedDir(t)
	const secret = "secret"
	put := func(path string, folder bool) {
		if folder {
			testutil.FailErr(t, "folder", os.Mkdir(path, 0o700))
			path = filepath.Join(path, "content")
		}
		testutil.FailErr(t, "content", os.WriteFile(path, []byte(secret), 0o600))
	}
	at := func(name string) string { return filepath.Join(home, name) }
	protected := map[string]bool{at("folder"): true, at("file"): false}
	late := map[string]bool{at("late-folder"): true, at("late-file"): false}
	open := map[string]bool{at("open-folder"): true, at("open-file"): false}
	c := confine.Confinement{Roots: liveBoundaryRoots(project), Network: confine.NetworkDeny}
	var paths []string
	for _, group := range []map[string]bool{protected, late, open} {
		for path := range group {
			paths = append(paths, path)
		}
	}
	for path, folder := range protected {
		put(path, folder)
		c.ReadDenyPaths = append(c.ReadDenyPaths, path)
	}
	for path := range late {
		c.ReadDenyPaths = append(c.ReadDenyPaths, path)
	}
	for path, folder := range open {
		put(path, folder)
	}
	paths = append(paths, home)
	encoded, err := json.Marshal(paths)
	testutil.FailErr(t, "encode paths", err)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	cmd, cleanup, err := confinetest.Command(ctx, self, "/usr/bin/python3", []string{"-I", "-c", readThroughHandles, string(encoded)}, c)
	testutil.FailErr(t, "confine the program", err)
	defer cleanup()
	stdin, err := cmd.StdinPipe()
	testutil.FailErr(t, "stdin", err)
	stdout, err := cmd.StdoutPipe()
	testutil.FailErr(t, "stdout", err)
	cmd.Stderr = os.Stderr
	testutil.FailErr(t, "start the program", cmd.Start())
	lines := bufio.NewReader(stdout)
	if line, err := lines.ReadString('\n'); line != "ready\n" {
		t.Fatalf("the program said %q: %v", line, err)
	}
	for path, folder := range late {
		put(path, folder)
	}
	_, err = io.WriteString(stdin, "go\n")
	testutil.FailErr(t, "go on", err)
	var found map[string]map[string]string
	testutil.FailErr(t, "decode", json.NewDecoder(lines).Decode(&found))
	testutil.FailErr(t, "the program", cmd.Wait())
	for _, group := range []map[string]bool{protected, late} {
		for path := range group {
			for way, got := range found[path] {
				if got != "" {
					t.Errorf("%s, %s: %q", path, way, got)
				}
			}
		}
	}
	if got := found[home]["listed path"]; got == "" {
		t.Errorf("parent %s was not listable", home)
	}
	for path, folder := range open {
		ways := map[string]string{"read 0": secret, "read 8": secret}
		if folder {
			ways = map[string]string{"listed path": "content", "listed 0": "content", "listed 8": "content", "below 0": secret, "below 8": secret}
		}
		for way, want := range ways {
			if got := found[path][way]; got != want {
				t.Errorf("%s, %s: %q, want %q", path, way, got, want)
			}
		}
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
