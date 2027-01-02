package portablepython

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/bundledpython"
)

func openWorkspaceBootstrapGuest(t *testing.T) (*Service, string, func(string) *ToolResponse) {
	t.Helper()
	image, err := DiscoverImageDir()
	if err != nil {
		bundledpython.Missing(t, false, err)
	}
	svc, err := NewService(context.Background(), ServiceConfig{ImageDir: image, ScratchRoot: t.TempDir()})
	testutil.FailErr(t, "open guest", err)
	t.Cleanup(func() { testutil.FailErr(t, "close guest", svc.Close(context.Background())) })

	rootDir := t.TempDir()
	run := func(code string) *ToolResponse {
		t.Helper()
		p := &deviceProbe{budget: 64 << 20, entered: make(chan struct{})}
		resp, err := svc.ExecuteTool(t.Context(), ToolRequest{
			RawArgs: map[string]any{"code": code},
			Caller: Caller{
				CallID:  "paths",
				Actor:   "agent",
				View:    "primary",
				Surface: "agent",
			},
			Roots: []pythondocuments.HostRootConfig{{ID: "r1", Dir: rootDir}},
			Databases: DatabaseAccess{Open: func(context.Context, string) Databases {
				return Databases{
					Namespace: "db",
					Order:     []string{"App.db"},
					Roots:     map[string]string{"App.db": "private"},
					Broker:    p,
					Budget:    p,
					Validate:  func(ctx context.Context, _ ...string) error { return ctx.Err() },
					Refusal:   func(err error) (string, string) { return string(shell.Kind(err)), string(shell.Kind(err)) },
				}
			}},
		})
		testutil.FailErr(t, "execute", err)
		return resp
	}
	return svc, rootDir, run
}

// Every wrapped path API in the guest bootstrap must preserve both positional
// and keyword CPython signatures for ordinary files (producing real effects)
// while latching StopDatabaseProtected for managed $db/@db paths in every
// supported position and keyword.
func TestWorkspaceBootstrapPathWrappers(t *testing.T) {
	_, rootDir, run := openWorkspaceBootstrapGuest(t)

	// 1. Ordinary positional & keyword forms keep working with real effects.
	ordinary := `
import io, os
with open("a.txt", "w") as f:
    f.write("one")
with open(file="b.txt", mode="w") as f:
    f.write("two")
with io.open(file="b.txt", mode="r") as f:
    assert f.read() == "two"
fd = os.open(path="a.txt", flags=os.O_RDONLY)
assert os.read(fd, 10) == b"one"
os.close(fd)
os.mkdir(path="d1")
os.rmdir(path="d1")
os.rename(src="a.txt", dst="a2.txt")
os.replace(src="a2.txt", dst="a3.txt")
for fn in (
    lambda: os.chmod(path="a3.txt", mode=0o600),
    lambda: os.link(src="a3.txt", dst="a3.link"),
    lambda: os.symlink(src="a3.txt", dst="a3.sym"),
):
    try:
        fn()
    except (NotImplementedError, OSError):
        pass
for extra in ("a3.link", "a3.sym"):
    try:
        os.unlink(path=extra)
    except FileNotFoundError:
        pass
os.unlink(path="a3.txt")
os.remove(path="b.txt")
print("ordinary-ok")
`
	out := run(ordinary)
	if out.ExitCode != 0 || out.Stop != nil || strings.TrimSpace(out.Stdout) != "ordinary-ok" {
		t.Fatalf("ordinary path forms failed: exit=%d stop=%+v stdout=%q stderr=%q", out.ExitCode, out.Stop, out.Stdout, out.Stderr)
	}
	for _, removed := range []string{"a.txt", "a2.txt", "a3.txt", "b.txt", "d1"} {
		if _, err := os.Stat(filepath.Join(rootDir, removed)); !os.IsNotExist(err) {
			t.Fatalf("ordinary cleanup left %s: %v", removed, err)
		}
	}

	// 2. Managed paths in every supported positional and keyword slot latch StopDatabaseProtected.
	managedCases := []struct {
		name string
		code string
	}{
		{"open-pos", `open("$db/App.db", "rb")`},
		{"open-kw", `open(file="$db/App.db", mode="rb")`},
		{"io-open-kw", `import io; io.open(file="$db/App.db", mode="rb")`},
		{"os-open-pos", `import os; os.open("$db/App.db", os.O_RDONLY)`},
		{"os-open-kw", `import os; os.open(path="$db/App.db", flags=os.O_RDONLY)`},
		{"remove-pos", `import os; os.remove("$db/App.db")`},
		{"remove-kw", `import os; os.remove(path="$db/App.db")`},
		{"unlink-pos", `import os; os.unlink("$db/App.db")`},
		{"unlink-kw", `import os; os.unlink(path="$db/App.db")`},
		{"rmdir-pos", `import os; os.rmdir("$db")`},
		{"rmdir-kw", `import os; os.rmdir(path="$db")`},
		{"rename-pos-src", `import os; os.rename("$db/App.db", "out.db")`},
		{"rename-pos-dst", `import os; os.rename("in.db", "$db/App.db")`},
		{"rename-kw-src", `import os; os.rename(src="$db/App.db", dst="out.db")`},
		{"rename-kw-dst", `import os; os.rename(src="in.db", dst="$db/App.db")`},
		{"replace-kw-src", `import os; os.replace(src="$db/App.db", dst="out.db")`},
		{"replace-kw-dst", `import os; os.replace(src="in.db", dst="$db/App.db")`},
		{"link-kw-src", `import os; os.link(src="$db/App.db", dst="out.db")`},
		{"link-kw-dst", `import os; os.link(src="in.db", dst="$db/App.db")`},
		{"symlink-kw-src", `import os; os.symlink(src="$db/App.db", dst="out.db")`},
		{"symlink-kw-dst", `import os; os.symlink(src="in.db", dst="$db/App.db")`},
		{"chmod-pos", `import os; os.chmod("$db/App.db", 0o600)`},
		{"chmod-kw", `import os; os.chmod(path="$db/App.db", mode=0o600)`},
		{"mkdir-pos", `import os; os.mkdir("$db/sub")`},
		{"mkdir-kw", `import os; os.mkdir(path="$db/sub")`},
	}
	for _, tc := range managedCases {
		t.Run(tc.name, func(t *testing.T) {
			resp := run(tc.code)
			if resp.Stop == nil || resp.Stop.Code != policycode.PythonDatabaseProtected {
				t.Fatalf("%s: want StopDatabaseProtected, got stop=%+v exit=%d stderr=%q", tc.name, resp.Stop, resp.ExitCode, resp.Stderr)
			}
		})
	}
}

// stat/lstat must match authorized names case-insensitively through the host,
// and list errors must propagate as OSError instead of returning an empty
// inventory.
func TestWorkspaceBootstrapStatAndListErrors(t *testing.T) {
	svc, rootDir, run := openWorkspaceBootstrapGuest(t)

	statCode := `
import os, stat
s1 = os.stat("$db/app.db")
s2 = os.lstat(path="$db/APP.DB")
s3 = os.stat("$db")
assert stat.S_ISREG(s1.st_mode) and stat.S_ISREG(s2.st_mode) and stat.S_ISDIR(s3.st_mode)
try:
    os.stat("$db/missing.db")
    raise AssertionError("missing succeeded")
except FileNotFoundError:
    print("stat-ok")
`
	statOut := run(statCode)
	if statOut.ExitCode != 0 || statOut.Stop != nil || strings.TrimSpace(statOut.Stdout) != "stat-ok" {
		t.Fatalf("case-insensitive stat failed: exit=%d stop=%+v stdout=%q stderr=%q", statOut.ExitCode, statOut.Stop, statOut.Stdout, statOut.Stderr)
	}

	// Positive controls & error semantics:
	// - text and bytes roots return matching str/bytes names and DirEntry fields
	// - missing database names raise FileNotFoundError (not NotADirectoryError)
	// - existing database files raise NotADirectoryError
	listOkOut := run(`
import os
text_names = os.listdir("$db")
assert text_names == ["App.db"] and all(isinstance(n, str) for n in text_names), text_names
byte_names = os.listdir(b"$db")
assert byte_names == [b"App.db"] and all(isinstance(n, bytes) for n in byte_names), byte_names
with os.scandir("$db") as it:
    ents = list(it)
assert len(ents) == 1 and ents[0].name == "App.db" and isinstance(ents[0].name, str) and isinstance(ents[0].path, str)
with os.scandir(b"$db") as it:
    bents = list(it)
assert len(bents) == 1 and bents[0].name == b"App.db" and isinstance(bents[0].name, bytes) and isinstance(bents[0].path, bytes)
for fn in (os.listdir, os.scandir):
    try:
        fn("$db/missing.db")
        raise AssertionError("missing succeeded")
    except FileNotFoundError:
        pass
    try:
        fn("$db/App.db")
        raise AssertionError("file listing succeeded")
    except NotADirectoryError:
        pass
print("list-ok")
`)
	if listOkOut.ExitCode != 0 || listOkOut.Stop != nil || strings.TrimSpace(listOkOut.Stdout) != "list-ok" {
		t.Fatalf("authorized listdir/scandir checks failed: exit=%d stop=%+v stdout=%q stderr=%q", listOkOut.ExitCode, listOkOut.Stop, listOkOut.Stdout, listOkOut.Stderr)
	}

	// The host takes the database away on the first request, and the program reads the host's own reason.
	const revoked = "the database is no longer available to this run"
	listErrCode := `
import os
try:
    got = os.listdir("$db")
    print("unexpected:", got)
except OSError as e:
    print(type(e).__name__, e)
`
	var calls atomic.Int32
	p := &deviceProbe{budget: 64 << 20, entered: make(chan struct{})}
	resp, err := svc.ExecuteTool(t.Context(), ToolRequest{
		RawArgs: map[string]any{"code": listErrCode},
		Caller: Caller{
			CallID:  "list-err",
			Actor:   "agent",
			View:    "primary",
			Surface: "agent",
		},
		Roots: []pythondocuments.HostRootConfig{{ID: "r1", Dir: rootDir}},
		Databases: DatabaseAccess{Open: func(context.Context, string) Databases {
			return Databases{
				Namespace: "db",
				Order:     []string{"App.db"},
				Roots:     map[string]string{"App.db": "private"},
				Broker:    p,
				Budget:    p,
				Validate: func(ctx context.Context, _ ...string) error {
					if calls.Add(1) > 1 {
						return errors.New("revoked")
					}
					return ctx.Err()
				},
				Refusal: func(err error) (string, string) { return string(shell.Kind(err)), revoked },
			}
		}},
	})
	testutil.FailErr(t, "list error execute", err)
	if resp.ExitCode != 0 || strings.TrimSpace(resp.Stdout) != "OSError "+revoked {
		t.Fatalf("list error did not propagate as OSError: exit=%d stdout=%q stderr=%q", resp.ExitCode, resp.Stdout, resp.Stderr)
	}
}

// A run whose databases could not be opened has the refusal on every form of
// their name and for every use, and nothing else changes for it.
func TestUnreadDatabasesAnswerUnderEveryName(t *testing.T) {
	svc, rootDir, _ := openWorkspaceBootstrapGuest(t)
	const code = `
import os, sqlite3
print(os.environ.get("other"), "other" in os.environ)
for name in ("db", "db_2", "db_19"):
    assert os.environ[name] == "@" + name
    for prefix in ("@", "$"):
        for use in (sqlite3.connect, open, os.stat, os.remove):
            try:
                use(prefix + name + "/app.db")
                print("opened", prefix, name, use)
            except (sqlite3.DatabaseError, OSError) as e:
                assert "REFUSED unreadable" in str(e), (use, repr(e))
        for form in ("", "/"):
            try:
                os.listdir(prefix + name + form)
                print("listed", prefix, name)
            except OSError as e:
                assert "REFUSED unreadable" in str(e), repr(e)
open("db.txt", "w").write("plain")
print(open("db.txt").read())
os.remove("db.txt")
`
	resp, err := svc.ExecuteTool(t.Context(), ToolRequest{
		RawArgs: map[string]any{"code": code},
		Caller: Caller{
			CallID:  "unread",
			Actor:   "agent",
			View:    "primary",
			Surface: "agent",
		},
		Roots: []pythondocuments.HostRootConfig{{ID: "r1", Dir: rootDir}},
		Databases: DatabaseAccess{Open: func(context.Context, string) Databases {
			return Databases{Fault: workspace.ErrUnreadable, Refusal: func(err error) (code, text string) {
				return "REFUSED", "REFUSED " + string(shell.Kind(err))
			}}
		}},
	})
	testutil.FailErr(t, "execute", err)
	if resp.ExitCode != 0 || resp.Stop != nil || resp.Stdout != "None False\nplain\n" {
		t.Fatalf("exit=%d stop=%+v stdout=%q stderr=%q", resp.ExitCode, resp.Stop, resp.Stdout, resp.Stderr)
	}
}
