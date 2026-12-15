package portablepython_test

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/relation"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonnative"
	"github.com/lycaon/lycaon/internal/pythonruntime"
)

type guestAuthority struct {
	revokeAfterLoad, failClose bool
	loaded                     atomic.Bool
	held                       int64
	leases                     int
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
	a.leases++
	return &shell.Lease{RootID: operand, New: true, Memory: true, ReadOnly: true, Source: a,
		Validate: func(ctx context.Context) error { return ctx.Err() }, Authorize: func(ctx context.Context, id string) error {
			return a.Guard(ctx, []string{id}, func() error { return nil })
		},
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
	return relation.Snapshot{ID: "epoch", Tables: map[string][][]driver.Value{
		"snapshot": {{int64(1), "epoch", "visible"}},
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
	svc := newRealPortablePythonService(t)
	if !svc.WorkspaceAvailable() {
		t.Fatal("missing verified importer")
	}

	resp, err := svc.ExecuteTool(t.Context(), portablepython.ToolRequest{
		RawArgs:  map[string]any{"code": code},
		ReadOnly: true, CallID: "workspace", Actor: "coordinator", View: "primary", Surface: "agent",
		Roots: []pythondocuments.HostRootConfig{{ID: "visible", Dir: dir}},
		Databases: func(ctx context.Context, id string) (portablepython.Databases, error) {
			return portablepython.Databases{Order: []string{"src", "other"}, Roots: map[string]string{"src": "private-a", "other": "private-b"}, Broker: h, Budget: h, Validate: func(ctx context.Context) error {
				if h.revokeAfterLoad && h.loaded.Load() {
					return errors.New("private-a")
				}
				return ctx.Err()
			}}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if h.held != 0 || h.leases != 0 {
		t.Fatalf("leaked %d bytes and %d leases", h.held, h.leases)
	}
	return resp
}
func TestWorkspaceGuest(t *testing.T) {
	resp := runWorkspaceGuest(t, t.TempDir(), `
import workspace, sqlite3
assert sqlite3.connect(":memory:").execute("select 3").fetchone() == (3,)
assert workspace.roots() == ("src", "other")
with workspace.connect("src") as db:
    db.attach("other", "peer")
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
    except workspace.PartialResultError:
        pass
    for sql in ["CREATE TABLE bad(x)", "SELECT 1; SELECT 2", "ATTACH ':memory:' AS other", "SELECT ?"]:
        try:
            db.execute(sql)
            raise AssertionError(sql)
        except workspace.Error:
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
import json, workspace
for payload in (b"{}", b"\xff", b'{"Action":"roots"}', b'{"action":"roots","sql":""}', b'{"action":"connect","action":"roots"}', b'{"action":"roots","authorized":true}', b'{"action":"roots"} {}', b'{"action":"connect","root":"private-a"}'):
    with open(workspace._device,"r+b",buffering=0) as f:
        f.write(payload)
        f.seek(0)
        assert set(json.loads(f.read())) == {"error"}
with workspace.connect("src") as db:
    assert db.execute("select 9").fetchone() == (9,)
    a = db.execute("values (1),(2)")
    key = a._id
    assert a.fetchone() == (1,)
    b = db.execute("values (3),(4)")
    try:
        a.fetchone()
        raise AssertionError("old cursor")
    except workspace.Error:
        pass
    try:
        workspace._request("fetch",connection=db._id,cursor=key,count=1)
        raise AssertionError("old handle")
    except workspace.Error:
        pass
    assert b.fetchall() == [(3,), (4,)]
    db.attach("other","p")
    db.detach("p")
    for sql,params in [("select ?",{}),("select ?",{"v":3}),("select :v", (3,)), ("select :v",{"v":3,"unused":3})]:
        try:
            db.execute(sql,params)
            raise AssertionError(sql)
        except workspace.Error:
            pass
    assert db.execute("select :v", {"v":2}).fetchall() == [(2,)]
    c = db.execute("WITH RECURSIVE n(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM n WHERE x < 65) SELECT x FROM n")
    assert c.fetchmany(33) + c.fetchall() == [(i,) for i in range(1,66)]
`)
	if !resp.CleanCompletion || resp.ExitCode != 0 || resp.Workspace.Refused != 13 || resp.Workspace.Rows != 70 || resp.Workspace.Statements != 11 {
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
import workspace
db = workspace.connect("src")
db.attach("other","p")
cur = db.execute("select caller from p.calls")
assert next(cur) == ("main",)
`+tc.suffix)
			if resp.CleanCompletion != tc.clean || resp.Workspace.Rows != 1 {
				t.Fatalf("clean=%v stderr=%q stop=%+v usage=%+v", resp.CleanCompletion, resp.Stderr, resp.Stop, resp.Workspace)
			}
		})
	}
}
func TestWorkspaceGuestImportPriority(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "workspace.py"), []byte("marker = 17\n"), 0600); err != nil {
		t.Fatal(err)
	}
	resp := runWorkspaceGuest(t, dir, `
import workspace
assert workspace.marker == 17
`)
	if !resp.CleanCompletion || resp.ExitCode != 0 || resp.Workspace.Requests != 0 {
		t.Fatalf("exit=%d stderr=%q stop=%+v usage=%+v", resp.ExitCode, resp.Stderr, resp.Stop, resp.Workspace)
	}
}

func TestWorkspaceImporterCoverage(t *testing.T) {
	resp := runWorkspaceGuest(t, t.TempDir(), `
import importlib.machinery as m, json
print(json.dumps(["workspace"] + ["workspace" + suffix for suffix in m.all_suffixes()]))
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
	if err != nil {
		t.Fatal(err)
	}
	art, err := m.ArtifactForCurrentPlatform()
	_, platformErr := pythonnative.ResolveTarget(runtime.GOOS, runtime.GOARCH)
	if (err == nil) != (platformErr == nil) {
		t.Fatal("manifest and shipping platform disagree")
	}
	required := os.Getenv("PW_REQUIRE_NATIVE_QUAL") == "1"
	if err != nil {
		if required {
			t.Fatal("native runtime requested on unsupported host")
		}
		t.Logf("workspace suppressed on %s/%s", runtime.GOOS, runtime.GOARCH)
		return
	}
	t.Logf("workspace %s/%s engine SHA256=%s", art.GOOS, art.GOARCH, art.SHA256)
	if os.Getenv("PW_CHECK_WORKSPACE_RUNTIME") == "1" && !required {
		t.Fatal("shipping target omitted native guest qualification")
	}
	if required && !newRealPortablePythonService(t).WorkspaceAvailable() {
		t.Fatal("no verified workspace runtime")
	}
}

func TestWorkspaceGuestRedaction(t *testing.T) {
	resp := runWorkspaceGuest(t, t.TempDir(), `
import workspace
with workspace.connect("src") as db:
    for sql,args in [("select secret_column_123", ()),("select ?",("secret_payload_456"*10000,))]:
        try:
            db.execute(sql,args)
            raise AssertionError()
        except workspace.Error as e:
            assert all(token not in str(e) for token in ("secret_", "private-a",workspace._device))
    assert db.execute("select 42").fetchall()==[(42,)]
`)
	if !resp.CleanCompletion || resp.ExitCode != 0 || resp.Workspace.Rows != 1 {
		t.Fatalf("guest exit %d stderr=%q usage=%+v", resp.ExitCode, resp.Stderr, resp.Workspace)
	}
}

func TestWorkspaceGuestRevocation(t *testing.T) {
	for _, failure := range []string{"query", "settlement"} {
		t.Run(failure, func(t *testing.T) {
			h := &guestAuthority{revokeAfterLoad: failure == "query", failClose: failure == "settlement"}
			resp := runAuthorizedGuest(t, t.TempDir(), `
import workspace
db=workspace.connect("src")
try:
    print(db.execute("SELECT path FROM calls").fetchall())
except workspace.Error as e:
    assert "private-a" not in str(e) and workspace._device not in str(e)
    print("denied")
`, h)
			if !h.loaded.Load() || resp.CleanCompletion || resp.ExitCode != 0 || (failure == "query" && resp.Stdout != "denied\n") || (failure == "settlement" && resp.Workspace.Rows != 1) {
				t.Fatalf("loaded=%v clean=%v exit=%d usage=%+v out=%q stderr=%q", h.loaded.Load(), resp.CleanCompletion, resp.ExitCode, resp.Workspace, resp.Stdout, resp.Stderr)
			}
		})
	}
}
