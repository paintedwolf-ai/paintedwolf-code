//go:build linux

package confine_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/confinetest"
	pwexec "github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestLinuxDeniedFileMasksPreserveAllowedIO(t *testing.T) {
	self := requireLinuxSandbox(t)
	for _, mode := range []string{"writable", "read-only temporary root"} {
		t.Run(mode, func(t *testing.T) {
			project := t.TempDir()
			first, second := filepath.Join(project, "first-secret"), filepath.Join(project, "second-secret")
			for _, path := range []string{first, second} {
				testutil.FailErr(t, "seed exact denied file", os.WriteFile(path, []byte("private-original"), 0o600))
			}
			allowed := filepath.Join(project, "allowed")
			testutil.FailErr(t, "seed allowed input", os.WriteFile(allowed, []byte("allowed-input"), 0o600))
			box := denyConfinement(project)
			box.ReadDenyPaths = []string{first, second}
			if mode != "writable" {
				box.ReadRoots = []string{"/tmp"}
			}
			status, output := linuxConfinedRun(t, self, box, nil, "/bin/sh", "-c", `
for path in "$1" "$2"; do
 if cat "$path"; then exit 41; fi
 if printf changed > "$path"; then exit 42; fi
done
cat "$3" || exit 43
if [ "$4" = writable ]; then printf written > "$3.out" || exit 44; fi
printf mask-applied
`, "file-mask-control", first, second, allowed, mode)
			if status.ExitStatus() != 0 || !strings.Contains(output, "mask-applied") || !strings.Contains(output, "allowed-input") || strings.Contains(output, "private-original") {
				t.Fatalf("file masks did not preserve the applied boundary: status=%v output=%s", status, output)
			}
			for _, path := range []string{first, second} {
				data, err := os.ReadFile(path)
				testutil.FailErr(t, "inspect original denied file", err)
				if string(data) != "private-original" {
					t.Fatal("file mask changed the original host file")
				}
			}
			if mode == "writable" {
				data, err := os.ReadFile(allowed + ".out")
				testutil.FailErr(t, "read allowed masked-command output", err)
				if string(data) != "written" {
					t.Fatal("file masking lost the allowed write")
				}
			}
		})
	}
}

// A program gets the same answer for a file whether it names it from the root
// or from the folder it starts in, however it was started.
func TestLinuxStartFolderFollowsTheBoundary(t *testing.T) {
	self := requireLinuxSandbox(t)
	home := t.TempDir()
	project := filepath.Join(home, "git", "project")
	t.Setenv("HOME", home)
	t.Setenv("LYCAON_CONFIG_DIR", filepath.Join(home, ".config", "paintedwolf-fixture"))
	account, err := user.Current()
	testutil.FailErr(t, "current user", err)
	outside, err := os.MkdirTemp(account.HomeDir, ".pwc-confine-test-") //nolint:usetesting // Must lie outside every write root.
	testutil.FailErr(t, "outside dir", err)
	t.Cleanup(func() { _ = os.RemoveAll(outside) })
	seed := func(path string) string {
		testutil.FailErr(t, "create folder", os.MkdirAll(filepath.Dir(path), 0o700))
		testutil.FailErr(t, "seed "+path, os.WriteFile(path, []byte("FIXTURE-CONTENT"), 0o600))
		return path
	}
	hiddenFolder, hiddenFile := seed(filepath.Join(project, "hidden", "token")), seed(filepath.Join(project, "hidden.txt"))
	hiddenOutside := seed(filepath.Join(outside, "hidden", "token"))
	readOnly, foreign, policy := seed(filepath.Join(project, "vendor", "lib.txt")), seed(filepath.Join(outside, "file.txt")), seed(filepath.Join(project, "AGENTS.md"))
	ordinary := seed(filepath.Join(project, "open.txt"))
	c := denyConfinement(liveBoundaryRoots(project)...)
	c.ReadDenyPaths = []string{filepath.Dir(hiddenFolder), hiddenFile, filepath.Dir(hiddenOutside)}
	c.ReadRoots = []string{filepath.Dir(readOnly)}
	helper := helperBinary(t, self)
	const read, change, mode = `grep -q FIXTURE "$1"`, `echo changed >> "$1"`, `chmod 640 "$1"`
	// A link never crosses a mount, so the folder and its path have to be on one.
	const link = `ln "$1" "$PWD/by-path" && ln "$1" by-name && rm "$PWD/by-path" by-name`
	type attempt struct {
		name, path, script string
		allowed            bool
	}
	attempts := []attempt{
		{"read an ordinary file", ordinary, read, true},
		{"change an ordinary file", ordinary, change, true},
		{"read a hidden folder", hiddenFolder, read, false},
		{"read a hidden file", hiddenFile, read, false},
		{"read a hidden folder elsewhere", hiddenOutside, read, false},
		{"read a read-only file", readOnly, read, true},
		{"change a read-only file", readOnly, change, false},
		{"create in a read-only folder", filepath.Join(filepath.Dir(readOnly), "new"), change, false},
		{"change a file elsewhere", foreign, change, false},
		{"change the mode of an ordinary file", ordinary, mode, true},
		{"link an ordinary file", ordinary, link, true},
		{"change the mode of a read-only file", readOnly, mode, false},
		{"change the mode of a policy file", policy, mode, false},
	}
	for _, name := range []string{
		".ssh/id_ed25519", ".gnupg/key", ".age/key", ".password-store/entry",
		".config/sops/age/keys.txt", ".docker/trust/key", ".local/share/keyrings/login.keyring",
		".config/paintedwolf-fixture/api.token", ".config/paintedwolf-fixture/sessions/other/chat",
	} {
		path := seed(filepath.Join(home, name))
		attempts = append(attempts, attempt{"read ~/" + name, path, read, false}, attempt{"change the mode of ~/" + name, path, mode, false})
	}
	argv := []string{"-c", `n=0
while [ $# -gt 0 ]; do
 act=$1; shift
 if ( eval "$act" ) 2>&1; then echo "attempt $n worked"; else echo "attempt $n refused"; fi
 shift; n=$((n+1))
done`, "sh"}
	paths := make([][2]string, len(attempts))
	for i, attempt := range attempts {
		relative, err := filepath.Rel(project, attempt.path)
		testutil.FailErr(t, "relative path", err)
		paths[i] = [2]string{attempt.path, relative}
		argv = append(argv, attempt.script, attempt.path, attempt.script, relative)
	}
	for name, start := range startsIn(project, helper, c) {
		t.Run(name, func(t *testing.T) {
			out, err := start(t, argv)
			testutil.FailErr(t, "run the attempts", err)
			lines := strings.Split(strings.ReplaceAll(out, "\r\n", "\n"), "\n")
			for i, attempt := range attempts {
				for spelling, path := range paths[i] {
					want := map[bool]string{true: "worked", false: "refused"}[attempt.allowed]
					if !slices.Contains(lines, fmt.Sprintf("attempt %d %s", 2*i+spelling, want)) {
						t.Errorf("%s as %s: not %s; attempt %d in\n%s", attempt.name, path, want, 2*i+spelling, out)
					}
				}
			}
		})
	}
}

// startsIn is every way the product starts a program in dir, and the helper
// alone, whose own folder the program keeps.
func startsIn(dir, helper string, c confine.Confinement) map[string]func(t *testing.T, argv []string) (string, error) {
	opts := pwexec.ExecOpts{
		Launch: pwexec.AgentLaunch(pwexec.LaunchAgentCommand, "start folder probe", &c).WithPathAuthority(confine.NativeLaunchPaths(dir)),
		Dir:    dir, Timeout: time.Minute,
	}
	const shell = "/bin/sh"
	return map[string]func(t *testing.T, argv []string) (string, error){
		"command": func(t *testing.T, argv []string) (string, error) {
			out, _, err := pwexec.Run(t.Context(), shell, argv, opts)
			return string(out), err
		},
		"pipeline": func(t *testing.T, argv []string) (string, error) {
			res, err := pwexec.RunPipeline(t.Context(), []pwexec.Stage{{Name: shell, Args: argv}}, opts)
			if err != nil {
				return "", err
			}
			return string(res.Output), nil
		},
		"own group": func(t *testing.T, argv []string) (string, error) {
			cmd, cleanup, err := pwexec.PrepareCommand(t.Context(), shell, argv, opts)
			testutil.FailErr(t, "prepare the command", err)
			defer cleanup()
			var out strings.Builder
			cmd.Stdout = &out
			err = pwexec.RunInOwnGroup(t.Context(), cmd)
			return out.String(), err
		},
		"terminal": func(t *testing.T, argv []string) (string, error) {
			session, err := pwexec.StartPTY(t.Context(), shell, argv, pwexec.PTYOpts{Launch: opts.Launch, Dir: dir, Timeout: opts.Timeout})
			testutil.FailErr(t, "start the command", err)
			defer func() { _ = session.Close() }()
			out, _ := io.ReadAll(session) // Its end is reported as an error on Linux.
			return string(out), session.Wait()
		},
		"helper alone": func(t *testing.T, argv []string) (string, error) {
			cmd, cleanup, err := confinetest.Command(t.Context(), helper, shell, argv, c)
			testutil.FailErr(t, "build confined command", err)
			defer cleanup()
			cmd.Dir = dir
			out, err := cmd.Output()
			return string(out), err
		},
	}
}

// A program starts in the folder it was given, as the sandbox mounts it, or not
// at all; the host then learns that the folder is the reason.
func TestLinuxStartIsRefusedWithoutItsFolder(t *testing.T) {
	helper := helperBinary(t, requireLinuxSandbox(t))
	base := t.TempDir()
	project := filepath.Join(base, "project")
	started := filepath.Join(project, "started")
	c := denyConfinement(liveBoundaryRoots(project)...)
	hidden, readOnly := filepath.Join(project, "hidden"), filepath.Join(project, "vendor")
	ordinary, removed, replaced := filepath.Join(project, "ordinary"), filepath.Join(project, "removed"), filepath.Join(project, "replaced")
	for _, folder := range []string{hidden, readOnly, ordinary, removed, replaced} {
		testutil.FailErr(t, "create folder", os.MkdirAll(folder, 0o700))
	}
	c.ReadDenyPaths, c.ReadRoots = []string{hidden}, []string{readOnly}
	remove := func(folder string) { testutil.FailErr(t, "remove folder", os.Remove(folder)) }
	for name, start := range map[string]struct {
		folder  string
		before  func(string)
		refused bool
		cause   error
	}{
		"ordinary":  {folder: ordinary},
		"read-only": {folder: readOnly},
		"hidden":    {folder: hidden, refused: true},
		"removed":   {folder: removed, before: remove, refused: true, cause: fs.ErrNotExist},
		"replaced": {folder: replaced, refused: true, cause: confine.ErrLaunchIdentityChanged, before: func(folder string) {
			testutil.FailErr(t, "move folder away", os.Rename(folder, filepath.Join(base, "elsewhere")))
			testutil.FailErr(t, "put another folder in its place", os.Mkdir(folder, 0o700))
		}},
	} {
		t.Run(name, func(t *testing.T) {
			_ = os.Remove(started)
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			argv := []string{"-c", `echo started > "$1"`, "sh", started}
			cmd, cleanup, err := confinetest.Command(ctx, helper, "/bin/sh", argv, c)
			testutil.FailErr(t, "build confined command", err)
			defer cleanup()
			defer bindStart(ctx, t, cmd, start.folder, argv)()
			if start.before != nil {
				start.before(start.folder)
			}
			testutil.FailErr(t, "start helper", cmd.Start())
			refusal := confine.ConfirmProcessLaunch(ctx, cmd)
			if refusal != nil {
				cancel() // A helper that reported ready still waits for its release.
			}
			_ = cmd.Wait()
			_, statErr := os.Stat(started)
			if ran := statErr == nil; ran == start.refused {
				t.Errorf("the program ran = %v, want %v: %v", ran, !start.refused, refusal)
			}
			var folder *confine.StartFolderError
			if errors.As(refusal, &folder) != start.refused || folder != nil && !errors.Is(folder.Cause, start.cause) {
				t.Errorf("refusal = %v, want refused = %v for %v", refusal, start.refused, start.cause)
			}
		})
	}
}

// bindStart hands cmd its folder as every launch does.
func bindStart(ctx context.Context, t *testing.T, cmd *exec.Cmd, dir string, argv []string) func() {
	t.Helper()
	limits, err := confine.NativeVectorLimits()
	testutil.FailErr(t, "read launch limits", err)
	inputs, err := confine.CaptureProcessInputs(ctx, "/bin/sh", confine.NativeLaunchPaths(dir), limits)
	testutil.FailErr(t, "capture launch inputs", err)
	release, err := confine.BindProcessInputs(ctx, cmd, inputs, "/bin/sh", "/bin/sh", argv, os.Environ(), func(context.Context) error { return nil })
	testutil.FailErr(t, "bind launch inputs", err)
	return func() { release(); _ = inputs.Close() }
}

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
	testutil.FailErr(t, "filepath.EvalSymlinks failed", err)
	return dir
}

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
