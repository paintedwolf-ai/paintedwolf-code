//go:build linux

package confine_test

import (
	"bufio"
	"context"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/confinetest"
	"github.com/lycaon/lycaon/internal/pathrule"
	"github.com/lycaon/lycaon/internal/testutil"
)

// reachFiles tries every way a program has to a file's content or its name and
// reports what each one gave.
const reachFiles = `
import ctypes, errno, json, os, subprocess, sys
libc = ctypes.CDLL(None, use_errno=True)
def call(number, *args):
    got = libc.syscall(number, *args)
    if got < 0: raise OSError(ctypes.get_errno(), str(number))
    return got
def openat2(path, flags):
    how = (ctypes.c_uint64 * 3)(flags | os.O_CLOEXEC, 0, 0)
    return call(437, -100, path.encode(), how, 24)
def text(fd):
    with os.fdopen(fd) as f: return f.read()
CONTENT = "#!/bin/sh\necho secret\n"
def restore():
    try:
        with os.fdopen(os.open(path, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o700), "w") as f: f.write(CONTENT)
    except OSError: pass
def through(make):
    other = path + ".other"
    make(path, other)
    try: return text(os.open(other, os.O_RDONLY))
    finally:
        os.rename(other, path) if not os.path.exists(path) else os.remove(other)
def below():
    folder = os.open(os.path.dirname(path), os.O_RDONLY)
    try: return text(os.open(os.path.basename(path), os.O_RDONLY, dir_fd=folder))
    finally: os.close(folder)
def handle():
    fd = os.open(path, os.O_PATH)
    try: return text(os.open("/proc/self/fd/%d" % fd, os.O_RDONLY))
    finally: os.close(fd)
def program(args, **more):
    done = subprocess.run(args, capture_output=True, text=True, **more)
    if done.returncode: raise OSError(errno.EACCES, done.stderr)
    return done.stdout
def program_handle():
    fd = os.open(path, os.O_PATH)
    try: return program(["/proc/self/fd/%d" % fd], pass_fds=[fd])
    finally: os.close(fd)
def changed(flags):
    with os.fdopen(os.open(path, flags), "r+" if flags & os.O_RDWR else "w") as f: f.write("#")
    return "changed"
ways = {
    "open": lambda: text(os.open(path, os.O_RDONLY)),
    "open or make": lambda: text(os.open(path, os.O_RDONLY | os.O_CREAT)),
    "open without following": lambda: text(os.open(path, os.O_RDONLY | os.O_NOFOLLOW)),
    "openat2": lambda: text(openat2(path, os.O_RDONLY)),
    "openat2 handle": lambda: text(os.open("/proc/self/fd/%d" % openat2(path, os.O_PATH), os.O_RDONLY)),
    "from its folder": below,
    "by handle": handle,
    "symbolic link": lambda: through(os.symlink),
    "hard link": lambda: through(os.link),
    "moved": lambda: through(os.rename),
    "copied": lambda: program(["/bin/cat", path]),
    "started": lambda: program([path]),
    "started by handle": program_handle,
    "written": lambda: changed(os.O_WRONLY),
    "read and written": lambda: changed(os.O_RDWR),
    "truncated": lambda: os.truncate(path, 1) or "changed",
    "mode": lambda: os.chmod(path, 0o755) or "changed",
    "removed": lambda: os.unlink(path) or "changed",
    "made": lambda: changed(os.O_WRONLY | os.O_CREAT),
}
print("ready", flush=True); sys.stdin.readline()
found = {}
for path in json.loads(sys.argv[1]):
    out = found[path] = {}
    for name, way in ways.items():
        try: out[name] = way()
        except OSError as e: out[name] = errno.errorcode.get(e.errno, str(e))
        if out[name] == "changed": restore()
for source, target in json.loads(sys.argv[2]):
    try: os.rename(source, target); os.rename(target, source); found[source] = {"folder moved": "changed"}
    except OSError as e: found[source] = {"folder moved": errno.errorcode.get(e.errno, str(e))}
print(json.dumps(found))
`

type pathRuleFixture struct {
	self, project string
}

func (f pathRuleFixture) at(name string) string { return filepath.Join(f.project, name) }

// put makes an executable script whose text names it.
func (f pathRuleFixture) put(t *testing.T, name string) {
	t.Helper()
	testutil.FailErr(t, "folder of "+name, os.MkdirAll(filepath.Dir(f.at(name)), 0o700))
	testutil.FailErr(t, "file "+name, os.WriteFile(f.at(name), []byte("#!/bin/sh\necho secret\n"), 0o700)) //nolint:gosec // The fixture is a program.
}

// reach runs reachFiles under rules. Files in late appear after the start.
func (f pathRuleFixture) reach(t *testing.T, rules []pathrule.Rule, files, late []string, folders map[string]string) map[string]map[string]string {
	t.Helper()
	var paths []string
	for _, name := range slices.Concat(files, late) {
		paths = append(paths, f.at(name))
	}
	moves := [][2]string{}
	for _, name := range slices.Sorted(maps.Keys(folders)) {
		moves = append(moves, [2]string{f.at(name), f.at(folders[name])})
	}
	encode := func(v any) string {
		raw, err := json.Marshal(v)
		testutil.FailErr(t, "encode", err)
		return string(raw)
	}
	c := confine.Confinement{Roots: liveBoundaryRoots(f.project), Network: confine.NetworkDeny, PathRules: rules}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	cmd, cleanup, err := confinetest.Command(ctx, f.self, "/usr/bin/python3", []string{"-I", "-c", reachFiles, encode(paths), encode(moves)}, c)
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
	for _, name := range late {
		f.put(t, name)
	}
	_, err = stdin.Write([]byte("\n"))
	testutil.FailErr(t, "let the program go on", err)
	var found map[string]map[string]string
	decodeErr := json.NewDecoder(lines).Decode(&found)
	testutil.FailErr(t, "the program", cmd.Wait())
	testutil.FailErr(t, "the program's answer", decodeErr)
	return found
}

// A program meets a path rule on every way to a covered file, whether the file
// was there at the start or not, and meets nothing without the rule.
func TestPathRulesHoldOnEveryWayToAFile(t *testing.T) {
	f := pathRuleFixture{self: requireLiveBoundary(t), project: resolvedDir(t)}
	covered := []string{"notes.txt", "closed/deep/key", "any/where/.env", "é1.pem", "outer/inner/key"}
	late := []string{"late/.env", "closed/late"}
	free := []string{"free.txt", "notes.txt.old", "éé1.pem"}
	for _, name := range slices.Concat(covered, free) {
		f.put(t, name)
	}
	folders := map[string]string{"closed": "opened", "outer": "moved"}
	rules := []pathrule.Rule{
		{Below: "/", Pattern: f.at("notes.txt")}, {Below: "/", Pattern: f.at("closed")}, {Below: "/", Pattern: ".env"},
		{Below: f.project, Pattern: "?1.pem"}, {Below: f.project, Pattern: "outer/inner"},
	}
	held := f.reach(t, rules, slices.Concat(covered, free), late, folders)
	for _, name := range slices.Concat(covered, late) {
		for way, got := range held[f.at(name)] {
			if got != "EACCES" {
				t.Errorf("%s, %s: %q, want EACCES", name, way, got)
			}
		}
		if raw, err := os.ReadFile(f.at(name)); err != nil || !strings.Contains(string(raw), "echo secret") {
			t.Errorf("%s did not stay as it was: %q %v", name, raw, err)
		}
	}
	for name := range folders {
		if got := held[f.at(name)]["folder moved"]; got != "EACCES" {
			t.Errorf("folder %s was moved: %q", name, got)
		}
	}
	for _, name := range free {
		for way, got := range held[f.at(name)] {
			if !strings.Contains(got, "secret") && got != "changed" {
				t.Errorf("%s, %s: %q under rules for other files", name, way, got)
			}
		}
	}
	for _, name := range slices.Concat(covered, late) {
		f.put(t, name)
	}
	without := f.reach(t, nil, covered, late, folders)
	for path, ways := range without {
		for way, got := range ways {
			if !strings.Contains(got, "secret") && got != "changed" {
				t.Errorf("%s, %s: %q without a rule", path, way, got)
			}
		}
	}
}

// A second name that a file had before the program started leads to the same
// file, so a rule that names the file holds there too.
func TestPathRulesHoldAnOlderNameOfTheSameFile(t *testing.T) {
	f := pathRuleFixture{self: requireLiveBoundary(t), project: resolvedDir(t)}
	for _, name := range []string{"closed.txt", "free.txt"} {
		f.put(t, name)
		testutil.FailErr(t, "second name", os.Link(f.at(name), f.at(name+".second")))
	}
	got := f.reach(t, []pathrule.Rule{{Below: "/", Pattern: f.at("closed.txt")}}, []string{"closed.txt.second", "free.txt.second"}, nil, nil)
	for _, way := range []string{"open", "openat2", "by handle", "copied", "started", "written", "read and written", "truncated", "mode"} {
		if answer := got[f.at("closed.txt.second")][way]; answer != "EACCES" {
			t.Errorf("the closed file, %s: %q, want EACCES", way, answer)
		}
		if answer := got[f.at("free.txt.second")][way]; !strings.Contains(answer, "secret") && answer != "changed" {
			t.Errorf("the free file, %s: %q", way, answer)
		}
	}
	if raw, err := os.ReadFile(f.at("closed.txt")); err != nil || !strings.Contains(string(raw), "echo secret") {
		t.Errorf("the closed file changed: %q %v", raw, err)
	}
}

// An approved place opens for what was approved, and nothing beside it.
func TestPathRulesOpenTheApprovedPlace(t *testing.T) {
	f := pathRuleFixture{self: requireLiveBoundary(t), project: resolvedDir(t)}
	files := []string{"asked/read", "asked/written", "asked/other"}
	for _, name := range files {
		f.put(t, name)
	}
	rule := pathrule.Rule{Below: "/", Pattern: f.at("asked"), Reads: []string{f.at("asked/read")}, Writes: []string{f.at("asked/written")}}
	got := f.reach(t, []pathrule.Rule{rule}, files, nil, nil)
	for _, tc := range []struct{ name, open, written string }{
		{"asked/read", "#!/bin/sh\necho secret\n", "EACCES"},
		{"asked/written", "#!/bin/sh\necho secret\n", "changed"},
		{"asked/other", "EACCES", "EACCES"},
	} {
		if ways := got[f.at(tc.name)]; ways["open"] != tc.open || ways["written"] != tc.written {
			t.Errorf("%s: %q", tc.name, ways)
		}
	}
}
