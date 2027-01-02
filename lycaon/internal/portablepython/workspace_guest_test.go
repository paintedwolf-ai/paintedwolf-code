package portablepython_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/pythoncatalog"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonnative"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/bundledpython"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
)

type guestAuthority struct {
	revokeAfterLoad, failClose bool
	writable                   bool
	namespace, basename        string
	loaded                     atomic.Bool
	cancelOnLoad               context.CancelFunc
	held                       int64
	leases                     int
	// stored is the file behind private-a, which is otherwise empty and in
	// memory. attached runs while the guest attaches private-b.
	stored   string
	attached func()
}

func (a *guestAuthority) Reserve(ctx context.Context, _ string, n int64) (func(), error) {
	if n < 0 || a.held+n > 64<<20 {
		return nil, errors.New("over budget")
	}
	a.held += n
	return func() { a.held -= n }, nil
}
func (a *guestAuthority) Guard(ctx context.Context, ids []string, publish func() error) error {
	for _, id := range ids {
		if id != "private-a" && id != "private-b" {
			return errors.New("unknown scope")
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return publish()
}
func (a *guestAuthority) Open(ctx context.Context, operand string, ro bool) (*shell.Lease, error) {
	if !ro || operand != "private-a" && operand != "private-b" {
		return nil, errors.New("invalid open")
	}
	if operand == "private-b" && a.attached != nil {
		a.attached()
	}
	a.leases++
	stored := operand == "private-a" && a.stored != ""
	path := ""
	if stored {
		path = a.stored
	}
	return &shell.Lease{RootID: operand, Path: path, New: !stored, Memory: !stored, ReadOnly: true, Source: a,
		Validate: func(ctx context.Context) error { return ctx.Err() },
		Close: func() error {
			a.leases--
			if a.failClose {
				return errors.New("private-a")
			}
			return nil
		}}, nil
}
func (a *guestAuthority) Load(ctx context.Context, names []string) (relation.Snapshot, error) {
	a.loaded.Store(true)
	if a.cancelOnLoad != nil {
		a.cancelOnLoad()
	}
	return relation.Snapshot{ID: "epoch", Tables: map[string][][]any{
		"snapshot": {{int64(relation.SchemaVersion), "epoch", "visible", nil, int64(0)}},
		"calls":    {{"main", "parse", "src.py", int64(7), int64(1), "site", "caller", "target", int64(4), "returned", "python"}},
		"coverage": {{"src.py", "calls", int64(1), int64(1), int64(0)}},
		"refs":     {},
	}}, ctx.Err()
}
func runWorkspaceGuest(t *testing.T, dir, code string) *portablepython.ToolResponse {
	t.Helper()
	return runAuthorizedGuest(t, dir, code, &guestAuthority{})
}
func runAuthorizedGuest(t *testing.T, dir, code string, h *guestAuthority) *portablepython.ToolResponse {
	t.Helper()
	return executeAuthorizedGuest(t, t.Context(), newRealPortablePythonService(t), dir, code, h)
}

func executeAuthorizedGuest(t *testing.T, ctx context.Context, svc *portablepython.Service, dir, code string, h *guestAuthority) *portablepython.ToolResponse {
	t.Helper()
	if !svc.WorkspaceAvailable() {
		t.Fatal("missing verified importer")
	}

	roots := []pythondocuments.HostRootConfig{{ID: "visible", Dir: dir}}
	var door pythondocuments.MutationDoor
	if h.writable {
		door = native.NewPythonMutationDoor(tools.ToolContext{}, roots)
	}
	resp, err := svc.ExecuteTool(ctx, portablepython.ToolRequest{
		RawArgs:  map[string]any{"code": code},
		ReadOnly: !h.writable, Caller: portablepython.Caller{
			CallID:  "workspace",
			Actor:   "coordinator",
			View:    "primary",
			Surface: "agent",
		},
		Roots: roots, MutationDoor: door,
		Databases: portablepython.DatabaseAccess{Open: func(ctx context.Context, id string) portablepython.Databases {
			namespace, basename := h.namespace, h.basename
			if namespace == "" {
				namespace = "db"
			}
			if basename == "" {
				basename = "src.db"
			}
			return portablepython.Databases{Namespace: namespace, Order: []string{basename, "other.db"}, Roots: map[string]string{basename: "private-a", "other.db": "private-b"}, Broker: h, Budget: h, Validate: func(ctx context.Context, _ ...string) error {
				if h.revokeAfterLoad && h.loaded.Load() {
					return errors.New("private-a")
				}
				return ctx.Err()
			}, Refusal: func(err error) (code, text string) {
				return "TEST_REFUSED", "TEST_REFUSED: " + string(shell.Kind(err))
			}}
		}},
	})
	testutil.FailErr(t, "svc.ExecuteTool failed", err)
	if h.held != 0 || h.leases != 0 {
		t.Fatalf("leaked %d bytes and %d leases", h.held, h.leases)
	}
	return resp
}
func TestWorkspaceGuest(t *testing.T) {
	resp := runWorkspaceGuest(t, t.TempDir(), `
import sqlite3, os
assert sqlite3.connect(":memory:").execute("select 3").fetchone() == (3,)
from pathlib import Path
assert os.environ["db"] == "@db"
with sqlite3.connect(Path(os.environ["db"]) / "src.db") as db:
    db.execute("ATTACH DATABASE ? AS peer", ("@db/other.db",))
    db.execute("create temp table wanted(name)")
    db.execute("insert into wanted values (:name)", {"name":"parse"})
    with db.execute("SELECT c.path,p.line FROM calls c JOIN peer.calls p ON c.callee=p.callee JOIN wanted w ON w.name=c.callee WHERE p.line=?", (7,)) as cur:
        assert cur.fetchall() == [("src.py", 7)]
    data = (None, -(2**63), 2**63-1, 1.0, "n\x00ul", b"\x00\xff")
    cur = db.execute("select ? as x,? as x,?,?,?,?",data)
    assert [c[0] for c in cur.description[:2]] == ["x","x"]
    assert cur.fetchmany(1) == [data]
    assert cur.fetchone() is None
    try:
        db.execute("select count(*) from refs where 0")
        raise AssertionError("uncertain count")
    except sqlite3.PartialResultError:
        pass
    for sql in ["CREATE TABLE bad(x)", "SELECT 1; SELECT 2", "ATTACH ':memory:' AS other", "SELECT ?"]:
        try:
            db.execute(sql)
            raise AssertionError(sql)
        except sqlite3.Error:
            pass
    for row in db.execute("WITH RECURSIVE n(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM n) SELECT x FROM n"):
        assert row == (1,)
        break
print("ok")
`)
	if resp.ExitCode != 0 || !resp.CleanCompletion || resp.Stdout != "ok\n" || resp.Workspace.Rows != 3 || resp.Workspace.Partial != 1 {
		t.Fatalf("exit=%d clean=%v out=%q err=%q stop=%+v usage=%+v", resp.ExitCode, resp.CleanCompletion, resp.Stdout, resp.Stderr, resp.Stop, resp.Workspace)
	}
}

func TestWorkspaceFrameAuthority(t *testing.T) {
	resp := runWorkspaceGuest(t, t.TempDir(), `
import json, sqlite3
for payload in (b"{}", b"\xff", b'{"Action":"roots"}', b'{"action":"roots","sql":""}', b'{"action":"connect","action":"roots"}', b'{"action":"roots","authorized":true}', b'{"action":"roots"} {}', b'{"action":"connect","root":"private-a"}'):
    with open("/.pw_workspace/query","r+b",buffering=0) as f:
        f.write(payload)
        f.seek(0)
        assert set(json.loads(f.read())) == {"error", "code"}
with sqlite3.connect("$db/src.db") as db:
    assert db.execute("select 9").fetchone() == (9,)
    a = db.execute("values (1),(2)")
    key = a._id
    assert a.fetchone() == (1,)
    b = db.execute("values (3),(4)")
    try:
        a.fetchone()
        raise AssertionError("old cursor")
    except sqlite3.Error:
        pass
    try:
        db._call("fetch", connection=db._id, cursor=key, count=1)
        raise AssertionError("old handle")
    except sqlite3.Error:
        pass
    assert b.fetchall() == [(3,), (4,)]
    db.execute("ATTACH DATABASE :operand AS p", {"operand":"$db/other.db"})
    db.execute("DETACH DATABASE p")
    for sql,params in [("select ?",{}),("select ?",{"v":3}),("select :v", (3,)), ("select :v",{"v":3,"unused":3})]:
        try:
            db.execute(sql,params)
            raise AssertionError(sql)
        except sqlite3.Error:
            pass
    assert db.execute("select :v", {"v":2}).fetchall() == [(2,)]
    c = db.execute("WITH RECURSIVE n(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM n WHERE x < 65) SELECT x FROM n")
    assert c.fetchmany(33) + c.fetchall() == [(i,) for i in range(1,66)]
`)
	if !resp.CleanCompletion || resp.ExitCode != 0 || resp.Workspace.Refused != 13 || resp.Workspace.Rows != 70 || resp.Workspace.Statements != 12 {
		t.Fatalf("exit=%d stop=%+v stderr=%q usage=%+v", resp.ExitCode, resp.Stop, resp.Stderr, resp.Workspace)
	}
}

func TestWorkspaceGuestCleanup(t *testing.T) {
	for _, tc := range []struct {
		name, suffix string
		clean        bool
	}{
		{"abandoned", "", true}, {"exception", "raise RuntimeError()", false}, {"exit", "import os; os._exit(4)", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := runWorkspaceGuest(t, t.TempDir(), `
import sqlite3
db = sqlite3.connect("$db/src.db")
db.execute("ATTACH DATABASE :operand AS p", {"operand":"$db/other.db"})
cur = db.execute("select caller from p.calls")
assert next(cur) == ("main",)
`+tc.suffix)
			if resp.CleanCompletion != tc.clean || resp.Workspace.Rows != 1 {
				t.Fatalf("clean=%v stderr=%q stop=%+v usage=%+v", resp.CleanCompletion, resp.Stderr, resp.Stop, resp.Workspace)
			}
		})
	}
}

// Deliver cancellation at a deterministic operation boundary in the real
// guest. The service and caller survive, the interrupted frame must retire.
func TestWorkspaceGuestCancellation(t *testing.T) {
	svc := newRealPortablePythonService(t)
	dir := t.TempDir()
	const code = `
import os, sqlite3
from pathlib import Path
with sqlite3.connect(Path(os.environ["db"]) / "src.db") as db:
    print(db.execute("SELECT caller FROM calls").fetchone()[0])
`
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	h := &guestAuthority{cancelOnLoad: cancel}
	stop := executeAuthorizedGuest(t, ctx, svc, dir, code, h)
	if !h.loaded.Load() || stop.Stop == nil || stop.Stop.Code != policycode.PythonCancelled || stop.CleanCompletion || stop.Stdout != "" || stop.Workspace.Rows != 0 {
		t.Fatalf("cancelled guest clean=%v stop=%+v stdout=%q usage=%+v", stop.CleanCompletion, stop.Stop, stop.Stdout, stop.Workspace)
	}
	fresh := executeAuthorizedGuest(t, t.Context(), svc, dir, code, &guestAuthority{})
	if !fresh.CleanCompletion || fresh.Stdout != "main\n" || fresh.Workspace.Rows != 1 || fresh.ExecutionID == stop.ExecutionID {
		t.Fatalf("fresh execution clean=%v stdout=%q usage=%+v", fresh.CleanCompletion, fresh.Stdout, fresh.Workspace)
	}
}

func TestWorkspaceGuestImportPriority(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "sqlite3.py"), []byte("marker = 17\n"), 0600); err != nil {
		testutil.FailErr(t, "write file", err)
	}
	resp := runWorkspaceGuest(t, dir, `
import sqlite3
import os
assert sqlite3.marker == 17 and "db" not in os.environ
`)
	if !resp.CleanCompletion || resp.ExitCode != 0 || resp.Workspace.Requests != 0 {
		t.Fatalf("exit=%d stderr=%q stop=%+v usage=%+v", resp.ExitCode, resp.Stderr, resp.Stop, resp.Workspace)
	}
}

func TestWorkspaceImporterCoverage(t *testing.T) {
	resp := runWorkspaceGuest(t, t.TempDir(), `
import importlib.machinery as m, json
print(json.dumps([name+suffix for name in ("sqlite3","os","pathlib") for suffix in [""]+m.all_suffixes()]))
`)
	var actual []string
	if !resp.CleanCompletion || resp.ExitCode != 0 || json.Unmarshal([]byte(resp.Stdout), &actual) != nil {
		t.Fatalf("exit=%d out=%q stderr=%q stop=%+v", resp.ExitCode, resp.Stdout, resp.Stderr, resp.Stop)
	}
	want := pythonruntime.WorkspaceImportCandidates()
	slices.Sort(actual)
	slices.Sort(want)
	if !slices.Equal(actual, want) {
		t.Fatalf("interpreter import choices %q, host checks %q", actual, want)
	}
}

func TestWorkspaceRuntimeInventory(t *testing.T) {
	var unavailable portablepython.Service
	if unavailable.WorkspaceAvailable() || (*pythonruntime.NativeEngineRuntime)(nil).WorkspaceAvailable() {
		t.Fatal("unverified service offers workspace")
	}
	m, err := pythonruntime.LoadBundledEngineManifest()
	testutil.FailErr(t, "pythonruntime.LoadBundledEngineManifest failed", err)
	art, err := m.ArtifactForCurrentPlatform()
	_, platformErr := pythonnative.ResolveTarget(runtime.GOOS, runtime.GOARCH)
	if (err == nil) != (platformErr == nil) {
		t.Fatal("manifest and shipping platform disagree")
	}
	required := bundledpython.Required()
	if err != nil {
		if required {
			t.Fatal("native runtime requested on unsupported host")
		}
		t.Logf("workspace suppressed on %s/%s", runtime.GOOS, runtime.GOARCH)
		return
	}
	t.Logf("workspace %s/%s engine SHA256=%s", art.GOOS, art.GOARCH, art.SHA256)
	if required && !newRealPortablePythonService(t).WorkspaceAvailable() {
		t.Fatal("no verified workspace runtime")
	}
}

func TestWorkspaceGuestRedaction(t *testing.T) {
	resp := runWorkspaceGuest(t, t.TempDir(), `
import sqlite3
with sqlite3.connect("$db/src.db") as db:
    for sql,args in [("select secret_column_123", ()),("select ?",("secret_payload_456"*10000,))]:
        try:
            db.execute(sql,args)
            raise AssertionError()
        except sqlite3.Error as e:
            assert all(token not in str(e) for token in ("secret_", "private-a","/.pw_workspace/query"))
    assert db.execute("select 42").fetchall()==[(42,)]
`)
	if !resp.CleanCompletion || resp.ExitCode != 0 || resp.Workspace.Rows != 1 {
		t.Fatalf("guest exit %d stderr=%q usage=%+v", resp.ExitCode, resp.Stderr, resp.Workspace)
	}
}

func TestWorkspaceGuestRevocation(t *testing.T) {
	for _, failure := range []string{"query", "settlement"} {
		t.Run(failure, func(t *testing.T) {
			// A program that lost no change ends as it did. One whose file was not saved fails and says so.
			exit, stdout, stderr := 0, "denied\n", ""
			if failure == "settlement" {
				exit, stdout, stderr = 1, "[('src.py',)]\n", pythoncatalog.ChangesNotSaved([]string{"staged.txt"}, nil, "")+"\n"
			}
			rootDir := t.TempDir()
			h := &guestAuthority{writable: true, revokeAfterLoad: failure == "query", failClose: failure == "settlement"}
			resp := runAuthorizedGuest(t, rootDir, `
import sqlite3
db=sqlite3.connect("$db/src.db")
try:
    print(db.execute("SELECT path FROM calls").fetchall())
    open("staged.txt", "w").write("unsettled")
except sqlite3.Error as e:
    assert "private-a" not in str(e) and "/.pw_workspace/query" not in str(e)
    print("denied")
`, h)
			if !h.loaded.Load() || resp.CleanCompletion || resp.ExitCode != exit || resp.Stderr != stderr || resp.Stdout != stdout || (failure == "settlement" && resp.Workspace.Rows != 1) {
				t.Fatalf("loaded=%v clean=%v exit=%d usage=%+v out=%q stderr=%q", h.loaded.Load(), resp.CleanCompletion, resp.ExitCode, resp.Workspace, resp.Stdout, resp.Stderr)
			}
			if _, statErr := os.Stat(filepath.Join(rootDir, "staged.txt")); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("%s: staged file leaked to host root on revoked/failed close: err=%v", failure, statErr)
			}
		})
	}
}

func TestWorkspaceGuestBindings(t *testing.T) {
	resp := runWorkspaceGuest(t, t.TempDir(), `
import sqlite3, os
from pathlib import Path
for path in ("$db/src.db", "@db/src.db", os.path.join(os.environ["db"], "src.db"), os.path.expandvars("$db/src.db"), os.path.expandvars("${db}/src.db"), Path(os.environ["db"]) / "src.db"):
    with sqlite3.connect(path) as db:
        db.row_factory=sqlite3.Row
        cursor=db.cursor()
        row=cursor.execute("select caller as A,callee as a,? AS extra from calls;  ", ("a;b",)).fetchone()
        assert row.keys()==["A","a","extra"] and row["a"]==row[0]=="main"
        assert tuple(row)==("main","parse","a;b") and row["EXTRA"]==row[-1]
        assert cursor.fetchone() is None
    db.close()
os.environ["db"]="@db_2"
for path in ("$db", "@db/../src.db", "@db/src.db-wal", "@db/hidden.db", "file:%40db/src.db", Path(os.environ["db"])/"src.db"):
    try:
        sqlite3.connect(path)
    except sqlite3.Error:
        continue
    raise AssertionError(path)
`)
	if !resp.CleanCompletion || resp.ExitCode != 0 || resp.Workspace.Rows != 6 {
		t.Fatalf("exit=%d stop=%+v stderr=%q usage=%+v", resp.ExitCode, resp.Stop, resp.Stderr, resp.Workspace)
	}
}

func TestWorkspaceGuestPandas(t *testing.T) {
	resp := runWorkspaceGuest(t, t.TempDir(), `
import sqlite3, os, pandas as pd
from pathlib import Path
with sqlite3.connect(Path(os.environ["db"]) / "src.db") as db:
    df=pd.read_sql_query("SELECT caller FROM calls WHERE callee=?",db,params=("parse",))
    assert list(df.caller)==["main"]
    chunks=pd.read_sql_query("SELECT 1 AS n UNION ALL SELECT 2",db,chunksize=1)
    assert list(next(chunks).n)==[1]
    chunks.close()
    try:
        pd.read_sql_query("SELECT count(*) FROM refs WHERE 0",db)
        raise AssertionError("uncertain count")
    except sqlite3.PartialResultError:
        pass
    except pd.errors.DatabaseError as e:
        assert isinstance(e.__cause__,sqlite3.PartialResultError)
`)
	if !resp.CleanCompletion || resp.ExitCode != 0 || resp.Workspace.Rows != 2 || resp.Workspace.Partial != 1 {
		t.Fatalf("exit=%d stop=%+v stderr=%q usage=%+v", resp.ExitCode, resp.Stop, resp.Stderr, resp.Workspace)
	}
}

// A refused managed name never reaches an ordinary open, even where the guest
// may create files. The guest's own view includes staged writes, and the
// ordinary control proves that capability and publishes through the door.
func TestWorkspaceGuestRefusalCreatesNothing(t *testing.T) {
	dir := t.TempDir()
	resp := runAuthorizedGuest(t, dir, `
import os, sqlite3
before = sorted(os.listdir("."))
for path in ("$db", "@db/../src.db", "@db/src.db-wal", "@db/src.db-journal", "@db/hidden.db", "@db_2/src.db"):
    try:
        sqlite3.connect(path)
    except sqlite3.Error:
        continue
    raise AssertionError(path)
assert sorted(os.listdir(".")) == before
with sqlite3.connect("plain.db") as db:
    db.execute("CREATE TABLE t(v)")
db.close()
assert sorted(os.listdir(".")) == sorted(before + ["plain.db"])
`, &guestAuthority{writable: true})
	files, err := os.ReadDir(dir)
	testutil.FailErr(t, "inspect guest files", err)
	var names []string
	for _, f := range files {
		names = append(names, f.Name())
	}
	if !resp.CleanCompletion || resp.ExitCode != 0 || resp.Workspace.Requests != 6 || resp.Workspace.Refused != 6 || !slices.Equal(names, []string{"plain.db"}) {
		t.Fatalf("exit=%d stderr=%q stop=%+v usage=%+v files=%v", resp.ExitCode, resp.Stderr, resp.Stop, resp.Workspace, names)
	}
}

// A row factory that raises costs its own row and nothing else, wherever the
// row stands in a page the host sent. CPython's own cursor is the reference.
func TestWorkspaceGuestKeepsRowsWhenAFactoryRaises(t *testing.T) {
	resp := runWorkspaceGuest(t, t.TempDir(), `
import sqlite3
QUERY = "WITH RECURSIVE n(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM n WHERE x < 70) SELECT x FROM n"
class Refused(Exception):
    pass
def trace(db, bad, fetch, error):
    def factory(cursor, row):
        if row[0] == bad:
            raise error(bad)
        return row[0]
    cursor = db.execute(QUERY)
    cursor.row_factory = factory
    seen = []
    while True:
        try:
            got = fetch(cursor)
        except error as e:
            seen.append((type(e).__name__, e.args))
            seen.append(cursor.fetchone())
            continue
        seen.append(got)
        if not got:
            return seen
def step(cursor):
    for row in cursor:
        return row
fetches = {"one": lambda c: c.fetchone(), "many": lambda c: c.fetchmany(40), "all": lambda c: c.fetchall(), "iteration": step}
with sqlite3.connect(":memory:") as plain, sqlite3.connect("$db/src.db") as managed:
    for name, fetch in fetches.items():
        # The host sends pages of 32 and 8 for 40 rows, and of 32, 32 and 6 for all.
        for bad in (1, 2, 32, 33, 40, 41, 65, 69, 70):
            want = trace(plain, bad, fetch, Refused)
            assert trace(managed, bad, fetch, Refused) == want, (name, bad)
    want = trace(plain, 2, fetches["one"], StopIteration)
    assert trace(managed, 2, fetches["one"], StopIteration) == want
`)
	if !resp.CleanCompletion || resp.ExitCode != 0 {
		t.Fatalf("exit=%d stop=%+v stderr=%q usage=%+v", resp.ExitCode, resp.Stop, resp.Stderr, resp.Workspace)
	}
}

// storedWriter is another program's write access to private-a.
type storedWriter struct {
	*guestAuthority
	path   string
	create bool
}

func (w storedWriter) Open(context.Context, string, bool) (*shell.Lease, error) {
	return &shell.Lease{RootID: "private-a", Path: w.path, New: w.create, Source: w,
		Initialized: func(context.Context) error { return nil },
		Validate:    func(ctx context.Context) error { return ctx.Err() },
		Acquire:     func(ctx context.Context) (func(), error) { return func() {}, ctx.Err() },
		Publish:     func(_ context.Context, _ int64, commit func() error) error { return commit() },
		Close:       func() error { return nil }}, nil
}

func (w storedWriter) run(ctx context.Context, operation, sql string) error {
	_, err := shell.Run(ctx, shell.Invocation{Args: []string{"private-a", sql}, Broker: w, Budget: w, OperationID: operation})
	return err
}

// A query that fails ends its own transaction: another program can write, and
// the connection is as usable as one whose queries all succeeded.
func TestWorkspaceGuestFailedQueryHoldsNothing(t *testing.T) {
	for name, query := range map[string]string{
		"error":      "SELECT abs(-9223372036854775807 - 1)",
		"row limit":  "SELECT zeroblob(1 << 20)",
		"work limit": "WITH RECURSIVE n(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM n) SELECT count(*) FROM n",
		"schema":     "SELECT abs(-9223372036854775807 - 1) FROM sqlite_schema",
	} {
		t.Run(name, func(t *testing.T) {
			writer := storedWriter{guestAuthority: &guestAuthority{}, path: filepath.Join(t.TempDir(), "stored.db"), create: true}
			testutil.FailErr(t, "create the database", writer.run(t.Context(), "create", "CREATE TABLE saved(n); INSERT INTO saved VALUES(1)"))
			writer.create = false
			written := errors.New("no other program wrote")
			h := &guestAuthority{stored: writer.path, attached: func() {
				written = writer.run(t.Context(), "add", "INSERT INTO saved VALUES(2)")
			}}
			resp := runAuthorizedGuest(t, t.TempDir(), `
import sqlite3
QUERY = `+strconv.Quote(query)+`
def fails(db):
    try:
        db.execute(QUERY).fetchall()
    except sqlite3.DatabaseError:
        return
    raise AssertionError("the query succeeded")
db = sqlite3.connect("$db/src.db")
db.execute("CREATE TEMP TABLE kept(n)")
fails(db)
db.execute("BEGIN")
db.execute("INSERT INTO kept VALUES(1)")
fails(db)
assert db.execute("SELECT n FROM kept").fetchall() == [(1,)]
db.rollback()
assert db.execute("SELECT n FROM kept").fetchall() == []
assert db.execute("SELECT n FROM saved").fetchall() == [(1,)]
fails(db)
db.execute("ATTACH DATABASE ? AS peer", ("$db/other.db",))
# A connection reads one state of the database. It says so when that has passed.
try:
    db.execute("SELECT n FROM saved").fetchall()
    raise AssertionError("read a state that has passed")
except sqlite3.DatabaseError as e:
    assert e.args == ("TEST_REFUSED: stale",), e
db.close()
with sqlite3.connect("$db/src.db") as db:
    assert db.execute("SELECT n FROM saved ORDER BY n").fetchall() == [(1,), (2,)]
`, h)
			if !resp.CleanCompletion || resp.ExitCode != 0 || written != nil {
				t.Fatalf("other program: %v; exit=%d stop=%+v stderr=%q usage=%+v", written, resp.ExitCode, resp.Stop, resp.Stderr, resp.Workspace)
			}
		})
	}
}
