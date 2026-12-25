package confine_test

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/confinetest"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestBoundaryProtectedReadApprovalScope(t *testing.T) {
	self := requireLiveBoundary(t)
	parent := t.TempDir()
	configDir := filepath.Join(parent, "control")
	t.Setenv("LYCAON_CONFIG_DIR", configDir)
	data := filepath.Join(parent, "data")
	certificate := filepath.Join(data, "cacert.pem")
	credential := filepath.Join(data, "credentials")
	control := filepath.Join(configDir, "api.token")
	for _, path := range []string{certificate, credential, control} {
		testutil.FailErr(t, "create fixture directory", os.MkdirAll(filepath.Dir(path), 0o700))
		testutil.FailErr(t, "write synthetic protected fixture", os.WriteFile(path, []byte("synthetic fixture\n"), 0o600))
	}
	for _, tc := range []struct {
		name               string
		grant              string
		certificateAllowed bool
		credentialAllowed  bool
		dirStatAllowed     bool
		dirListAllowed     bool
	}{
		{name: "unapproved"},
		{name: "certificate", grant: certificate, certificateAllowed: true, dirStatAllowed: true},
		{name: "credential", grant: credential, credentialAllowed: true, dirStatAllowed: true},
		{name: "directory", grant: parent + string(filepath.Separator), certificateAllowed: true, credentialAllowed: true, dirStatAllowed: true, dirListAllowed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			boundary := confine.Confinement{Roots: []string{t.TempDir()}, ReadDenyPaths: []string{data}}
			if tc.grant != "" {
				boundary.ProtectedReadGrants = []confine.ProtectedPathGrant{confine.NewProtectedPathGrant(tc.grant)}
			}
			for _, probe := range []struct {
				prog    string
				path    string
				allowed bool
			}{
				{"/bin/cat", certificate, tc.certificateAllowed},
				{"/bin/cat", credential, tc.credentialAllowed},
				{"/bin/cat", control, false},
				{"/usr/bin/stat", data, tc.dirStatAllowed || deniedDirectoryIsMasked},
				{"/bin/ls", data, tc.dirListAllowed || deniedDirectoryIsMasked},
			} {
				code, output := confinedRun(t, self, boundary, probe.prog, probe.path)
				if (code == 0) != probe.allowed {
					t.Fatalf("%s %s exit=%d allowed=%v output=%s", probe.prog, probe.path, code, probe.allowed, output)
				}
				// A masked directory exists, and lists only what a grant opened.
				if probe.prog == "/bin/ls" && code == 0 {
					for name, visible := range map[string]bool{filepath.Base(certificate): tc.certificateAllowed, filepath.Base(credential): tc.credentialAllowed} {
						if strings.Contains(output, name) != visible {
							t.Fatalf("ls %s = %q, want %s visible=%v", probe.path, output, name, visible)
						}
					}
				}
			}
		})
	}
}

// openEveryWay takes handles on the folders, waits until another program has
// changed what lies at the paths, and prints what each way of opening yields.
const openEveryWay = `
import ctypes, json, os, subprocess, sys
paths, scratch = json.loads(sys.argv[1]), sys.argv[2]
folders = {p: os.open(os.path.dirname(p), os.O_RDONLY) for p in paths}
print("ready", flush=True)
sys.stdin.readline()
def content(fd):
    with os.fdopen(fd, "rb") as f: return f.read().decode()
def names(p): return " ".join(open(os.path.join(p, n)).read() for n in os.listdir(p))
def linked(p, make):
    other = os.path.join(scratch, "other"); make(p, other)
    try: return names(other) if os.path.isdir(other) else open(other).read()
    finally: os.path.isdir(other) and not os.path.islink(other) or os.unlink(other)
def handle(p):
    fd = os.open(p, os.O_PATH)
    return names("/proc/self/fd/%d" % fd) if os.path.isdir(p) else open("/proc/self/fd/%d" % fd).read()
def openat2(p):
    how = (ctypes.c_uint64 * 3)(0, 0, 0)
    libc = ctypes.CDLL(None, use_errno=True)
    fd = libc.syscall(437, -100, p.encode(), how, 24)
    if fd < 0: raise OSError(ctypes.get_errno(), "openat2")
    return content(fd)
ways = {
    "path": lambda p: names(p) if os.path.isdir(p) else open(p).read(),
    "read and write": lambda p: content(os.open(p, os.O_RDWR)),
    "folder handle": lambda p: content(os.open(os.path.basename(p), os.O_RDONLY, dir_fd=folders[p])),
    "new folder handle": lambda p: content(os.open(os.path.basename(p), os.O_RDONLY, dir_fd=os.open(os.path.dirname(p), os.O_RDONLY))),
    "symbolic link": lambda p: linked(p, os.symlink),
    "child": lambda p: subprocess.run(["/bin/cat", p], capture_output=True).stdout.decode(),
}
if sys.platform == "linux": ways.update({"object handle": handle, "openat2": openat2})
ways["hard link"] = lambda p: linked(p, os.link)
ways["other name"] = lambda p: linked(p, os.rename)
found = {}
for p in paths:
    found[p] = {}
    for name, way in ways.items():
        try: found[p][name] = way(p)
        except OSError as e: found[p][name] = "error %d" % e.errno
print(json.dumps(found))
`

// arrivals are the ways another program puts new content at a name.
func arrivals(t *testing.T) map[string]func(path, next string) {
	out := map[string]func(path, next string){
		"saved by rename": func(path, next string) {
			_ = os.Rename(path, path+".old")
			testutil.FailErr(t, "rename into place", os.Rename(next, path))
		},
		"replaced by rename": func(path, next string) {
			if info, err := os.Stat(path); err == nil && info.IsDir() {
				testutil.FailErr(t, "empty the folder", os.RemoveAll(path))
			}
			testutil.FailErr(t, "rename over", os.Rename(next, path))
		},
		"deleted and made anew": func(path, next string) {
			testutil.FailErr(t, "delete", os.RemoveAll(path))
			testutil.FailErr(t, "copy", copyFixture(next, path))
		},
	}
	if exchangeNames != nil {
		out["exchanged"] = func(path, next string) {
			if _, err := os.Lstat(path); err != nil {
				testutil.FailErr(t, "rename into place", os.Rename(next, path))
				return
			}
			testutil.FailErr(t, "exchange", exchangeNames(path, next))
		}
	}
	return out
}

// exchangeNames swaps two names in one step.
var exchangeNames func(a, b string) error

func resolvedTempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve the fixture folder", err)
	return dir
}

func copyFixture(from, to string) error {
	if info, err := os.Stat(from); err != nil || !info.IsDir() {
		raw, readErr := os.ReadFile(from)
		if err != nil || readErr != nil {
			return errFirst(err, readErr)
		}
		return os.WriteFile(to, raw, 0o600)
	}
	return os.CopyFS(to, os.DirFS(from))
}

func errFirst(errs ...error) error {
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

const lateSecret = "late-secret"

// Outside the folders an action may write, a read floor holds a name: whatever
// another program puts there while the action runs stays closed to it, however
// it opens it. What lay beside the name when it started stays readable.
func TestReadFloorOutsideWriteRootsHoldsItsNamesWhileOtherProgramsChangeThem(t *testing.T) {
	self := requireLiveBoundary(t)
	for arrival := range arrivals(t) {
		t.Run(arrival, func(t *testing.T) {
			project, other := resolvedTempDir(t), outsideTemporaryWriteRoots(t)
			c := confine.Confinement{Roots: liveBoundaryRoots(project), ReadRoots: []string{other}, Network: confine.NetworkDeny, EgressOff: confine.EgressOffOverride}
			var denied []string
			for _, name := range []string{"file", "folder", "absent-file", "absent-folder", "in/a/file", "in/a/folder"} {
				path := filepath.Join(other, name)
				denied = append(denied, path)
				testutil.FailErr(t, "parent", os.MkdirAll(filepath.Dir(path), 0o700))
				switch filepath.Base(name) {
				case "file":
					testutil.FailErr(t, "seed file", os.WriteFile(path, []byte("early-secret"), 0o600))
				case "folder":
					testutil.FailErr(t, "seed folder", os.Mkdir(path, 0o700))
					testutil.FailErr(t, "seed content", os.WriteFile(filepath.Join(path, "content"), []byte("early-secret"), 0o600))
				}
			}
			c.ReadDenyPaths = denied
			beside := []string{filepath.Join(other, "beside"), filepath.Join(other, "in", "a", "beside")}
			for _, path := range beside {
				testutil.FailErr(t, "seed file beside", os.WriteFile(path, []byte(lateSecret), 0o600))
			}
			paths, err := json.Marshal(append(beside, denied...))
			testutil.FailErr(t, "encode paths", err)
			scratch := filepath.Join(project, "scratch")
			testutil.FailErr(t, "scratch", os.Mkdir(scratch, 0o700))

			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			cmd, cleanup, err := confinetest.Command(ctx, self, "/usr/bin/python3", []string{"-I", "-c", openEveryWay, string(paths), scratch}, c)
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
			staged := filepath.Join(other, "staged")
			testutil.FailErr(t, "staging folder", os.Mkdir(staged, 0o700))
			for i, path := range denied {
				next := filepath.Join(filepath.Dir(path), "next-"+filepath.Base(path))
				if base := filepath.Base(path); base == "folder" || base == "absent-folder" {
					testutil.FailErr(t, "next folder", os.Mkdir(next, 0o700))
					testutil.FailErr(t, "next content", os.WriteFile(filepath.Join(next, "content"), []byte(lateSecret), 0o600))
				} else {
					testutil.FailErr(t, "next file", os.WriteFile(next, []byte(lateSecret), 0o600))
				}
				if filepath.Base(filepath.Dir(path)) == "a" && i%2 == 0 {
					// The folder above moves away and comes back with new content.
					parent, away := filepath.Dir(path), filepath.Join(staged, "away")
					testutil.FailErr(t, "move the parent away", os.Rename(parent, away))
					arrivals(t)[arrival](filepath.Join(away, filepath.Base(path)), filepath.Join(away, filepath.Base(next)))
					testutil.FailErr(t, "move the parent back", os.Rename(away, parent))
					continue
				}
				arrivals(t)[arrival](path, next)
			}
			_, err = io.WriteString(stdin, "go\n")
			testutil.FailErr(t, "go on", err)
			var found map[string]map[string]string
			decodeErr := json.NewDecoder(lines).Decode(&found)
			testutil.FailErr(t, "the program", errFirst(decodeErr, cmd.Wait()))
			for _, path := range denied {
				if len(found[path]) == 0 {
					t.Errorf("nothing was tried on %s", path)
				}
				for way, got := range found[path] {
					if len(got) >= 6 && got[:6] == "error " || got == "" {
						continue
					}
					t.Errorf("%s by %s yields %q", path, way, got)
				}
			}
			for _, path := range beside {
				for _, way := range []string{"path", "folder handle", "symbolic link", "child"} {
					if got := found[path][way]; got != lateSecret {
						t.Errorf("a file beside the names by %s yields %q", way, got)
					}
				}
			}
		})
	}
}
