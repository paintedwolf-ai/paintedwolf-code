package portablepython_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/hardening/hardeningtest"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/testutil"
)

type stagedRegistry struct {
	sync.Mutex
	inv workspace.Inventory
}

func (r *stagedRegistry) WithInventory(_ context.Context, fn func(workspace.Inventory) error) error {
	r.Lock()
	defer r.Unlock()
	return fn(r.inv)
}

type closeFunc func() error

func (c closeFunc) Close() error { return c() }

type stagedBudget struct {
	mu   sync.Mutex
	held int64
}

func (b *stagedBudget) Reserve(_ context.Context, _ string, n int64) (func(), error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if n < 0 || b.held+n > workspace.SessionBytes {
		return nil, os.ErrInvalid
	}
	b.held += n
	return func() {
		b.mu.Lock()
		b.held -= n
		b.mu.Unlock()
	}, nil
}

// stagedDatabase is one session database root behind the real directory,
// with its committed image path for byte comparison.
type stagedDatabase struct {
	databases portablepython.Databases
	committed string
	private   string
}

// newStagedDatabase seeds one root per script.
func newStagedDatabase(t *testing.T, writable bool, seeds ...string) stagedDatabase {
	t.Helper()
	private, dir := t.TempDir(), t.TempDir()
	reg := &stagedRegistry{inv: workspace.Inventory{Scope: workspace.Scope{Project: "project", Session: "first", Actor: "coordinator"}}}
	for i := range seeds {
		id := string(rune('A' + i))
		reg.inv.Roots = append(reg.inv.Roots, workspace.Root{ID: "root-" + id, Label: "src" + strings.Repeat(id, i), Authority: "v1", Visible: true})
	}
	d := workspace.NewDirectory(private, nil)
	t.Cleanup(func() { testutil.FailErr(t, "close directory", d.Close()) })
	frame, err := d.Capture(t.Context(), reg, reg.inv.Scope)
	testutil.FailErr(t, "capture", err)
	b, err := frame.StoredBroker(dir, true, func(context.Context, string, string) (relation.Source, io.Closer, error) {
		return &guestAuthority{}, closeFunc(func() error { return nil }), nil
	})
	testutil.FailErr(t, "broker", err)
	budget := &stagedBudget{}
	out := stagedDatabase{private: private, databases: portablepython.Databases{
		Namespace: frame.Namespace(), Roots: map[string]string{}, Writable: map[string]bool{}, Broker: b, Budget: budget,
	}}
	var keys []string
	for i, e := range frame.Entries() {
		operand := filepath.Join(dir, e.Name)
		r, err := shell.Run(t.Context(), shell.Invocation{Args: []string{operand, seeds[i]}, Broker: b, Budget: budget, OperationID: "seed", AdmitWrite: func(context.Context, shell.Write) error { return nil }})
		if err != nil || r.Status != 0 {
			t.Fatalf("seed %+v %v", r, err)
		}
		if i == 0 {
			out.committed = filepath.Join(private, e.Key+".sqlite")
		}
		keys = append(keys, e.Key)
		out.databases.Order = append(out.databases.Order, e.Name)
		out.databases.Roots[e.Name] = operand
		out.databases.Writable[e.Name] = writable
	}
	out.databases.Validate = func(ctx context.Context) error { return frame.Guard(ctx, keys, func() error { return nil }) }
	return out
}

func (s stagedDatabase) run(t *testing.T, code string) *portablepython.ToolResponse {
	t.Helper()
	svc := newRealPortablePythonService(t)
	if !svc.WorkspaceAvailable() {
		t.Fatal("missing verified importer")
	}
	names, err := json.Marshal(s.databases.Order)
	testutil.FailErr(t, "names", err)
	resp, err := svc.ExecuteTool(t.Context(), portablepython.ToolRequest{
		RawArgs: map[string]any{"code": "import os, sqlite3\nPATHS = [os.environ['db'] + '/' + name for name in " + string(names) + "]\nPATH = PATHS[0]\n" + code}, ReadOnly: true,
		CallID: "staged", Actor: "coordinator", View: "primary", Surface: "agent",
		Roots: []pythondocuments.HostRootConfig{{ID: "visible", Dir: t.TempDir()}},
		Databases: func(context.Context, string) (portablepython.Databases, error) {
			return s.databases, nil
		},
	})
	testutil.FailErr(t, "execute", err)
	return resp
}

func imageDigest(t *testing.T, path string) [32]byte {
	t.Helper()
	data, err := os.ReadFile(path)
	testutil.FailErr(t, "read image", err)
	return sha256.Sum256(data)
}

const stagedProgram = `
db = sqlite3.connect(PATH)
count = lambda c, t: c.execute("SELECT count(*) FROM " + t).fetchone()[0]
db.execute("INSERT INTO notes VALUES(3,'c')")
assert count(db, "notes") == 3
db.rollback()
assert count(db, "notes") == 2
db.execute("INSERT INTO notes VALUES(3,'c')")
db.commit()
db.rollback()
assert count(db, "notes") == 3
db.execute('CREATE TABLE frame("index" INTEGER, a INTEGER)')
db.execute("INSERT INTO frame VALUES(0,1),(1,2)")
db.execute("INSERT INTO frame VALUES(2,3)")
db.execute("UPDATE frame SET a=a*10 WHERE a=1")
db.execute("DELETE FROM frame WHERE a=2")
db.commit()
db.execute("CREATE TEMP TABLE scratch(x)")
for sql in ("DELETE FROM calls", "INSERT INTO rename_requests(snapshot_id,definition_id,new_name) VALUES('s','d','n')"):
    try:
        db.execute(sql)
        raise AssertionError(sql)
    except sqlite3.DatabaseError:
        pass
db.close()
other = sqlite3.connect(PATH)
assert count(other, "notes") == 3
assert sorted(other.execute("SELECT a FROM frame").fetchall()) == [(3,), (10,)]
try:
    other.execute("SELECT * FROM scratch")
    raise AssertionError("TEMP outlived its connection")
except sqlite3.DatabaseError:
    pass
other.close()
print("ok")
`

// A writable program reads its own writes across commit, rollback and
// connections, and settlement publishes them into the committed root,
// advancing the committed image and leaving no staged image behind.
func TestWritableProgramStagesAndDoesNotPublish(t *testing.T) {
	s := newStagedDatabase(t, true, "CREATE TABLE notes(k INTEGER PRIMARY KEY, v); INSERT INTO notes VALUES(1,'a'),(2,'b')")
	before := imageDigest(t, s.committed)
	resp := s.run(t, stagedProgram)
	if resp.ExitCode != 0 || resp.Stdout != "ok\n" {
		t.Fatalf("exit=%d out=%q err=%q stop=%+v", resp.ExitCode, resp.Stdout, resp.Stderr, resp.Stop)
	}
	if !resp.CleanCompletion || resp.Databases == nil || resp.Databases.Outcome != portablepython.DatabasePublished || resp.Databases.Roots != 1 {
		t.Fatalf("staged writes did not publish: clean=%t databases=%+v diagnostics=%v", resp.CleanCompletion, resp.Databases, resp.RuntimeDiagnostics)
	}
	if imageDigest(t, s.committed) == before {
		t.Fatal("publication did not advance the committed image")
	}
	if left, err := os.ReadDir(filepath.Join(s.private, "staged")); err != nil || len(left) != 0 {
		t.Fatalf("staged images remain: %v %v", left, err)
	}
	// Control: the same program without write authority is refused at its
	// first write and stages nothing.
	ro := newStagedDatabase(t, false, "CREATE TABLE notes(k INTEGER PRIMARY KEY, v); INSERT INTO notes VALUES(1,'a'),(2,'b')")
	resp = ro.run(t, stagedProgram)
	if resp.ExitCode == 0 || resp.Databases != nil {
		t.Fatalf("read-only program wrote: exit=%d databases=%+v", resp.ExitCode, resp.Databases)
	}
	if _, err := os.Lstat(filepath.Join(ro.private, "staged")); !os.IsNotExist(err) {
		t.Fatalf("read-only program created staging storage: %v", err)
	}
}

// A program whose writes all roll back settles cleanly with nothing to report.
func TestRolledBackProgramSettlesClean(t *testing.T) {
	s := newStagedDatabase(t, true, "CREATE TABLE notes(k INTEGER PRIMARY KEY, v)")
	resp := s.run(t, `
db = sqlite3.connect(PATH)
db.execute("INSERT INTO notes VALUES(1,'a')")
db.rollback()
db.close()
`)
	if resp.ExitCode != 0 || !resp.CleanCompletion || resp.Databases != nil {
		t.Fatalf("exit=%d clean=%t databases=%+v err=%q", resp.ExitCode, resp.CleanCompletion, resp.Databases, resp.Stderr)
	}
}

const twoConnectionsProgram = `
a = sqlite3.connect(PATH)
b = sqlite3.connect(PATH)

# 1. A holds a transaction and half-read TEMP cursor while B writes, commits and closes.
a.execute("CREATE TEMP TABLE scratch(x)")
a.execute("INSERT INTO scratch VALUES(1),(2)")
a.commit()
a.execute("BEGIN")
cur = a.execute("SELECT x FROM scratch ORDER BY x")
assert cur.fetchone() == (1,)
try:
    b.execute("SELECT * FROM scratch")
    raise AssertionError("B saw A's TEMP table")
except sqlite3.DatabaseError:
    pass
b.execute("INSERT INTO notes VALUES(10,'from-b')")
b.commit()
b.close()
assert cur.fetchone() == (2,)
assert cur.fetchone() is None
cur.close()
a.rollback()

# 2. A holds a main read lock: B's commit fails busy (zero wait), A continues,
#    A releases the lock, and B's commit retry succeeds.
a.execute("BEGIN")
cur_m = a.execute("SELECT k FROM notes ORDER BY k")
assert cur_m.fetchone() == (1,)
b2 = sqlite3.connect(PATH)
b2.execute("INSERT INTO notes VALUES(11,'retry')")
try:
    b2.commit()
    raise AssertionError("commit succeeded under main read lock")
except sqlite3.DatabaseError as exc:
    assert "stale" in str(exc), str(exc)
rest = cur_m.fetchall()
assert [r[0] for r in rest] == [2, 10], rest
cur_m.close()
a.rollback()
a.close()
b2.commit()
b2.close()

c = sqlite3.connect(PATH)
assert [r[0] for r in c.execute("SELECT k FROM notes ORDER BY k").fetchall()] == [1, 2, 10, 11]
c.close()
print("ok")
`

// Two independent guest connections on one staged root keep separate TEMP,
// transactions, cursors and close lifetimes, and match CPython delete-journal
// busy-commit semantics with zero busy wait.
func TestWritableProgramTwoIndependentConnections(t *testing.T) {
	s := newStagedDatabase(t, true, "CREATE TABLE notes(k INTEGER PRIMARY KEY, v); INSERT INTO notes VALUES(1,'a'),(2,'b')")
	before := imageDigest(t, s.committed)
	resp := s.run(t, twoConnectionsProgram)
	if resp.ExitCode != 0 || resp.Stdout != "ok\n" {
		t.Fatalf("exit=%d out=%q err=%q stop=%+v", resp.ExitCode, resp.Stdout, resp.Stderr, resp.Stop)
	}
	if !resp.CleanCompletion || resp.Databases == nil || resp.Databases.Outcome != portablepython.DatabasePublished || resp.Databases.Roots != 1 {
		t.Fatalf("staged writes did not publish: clean=%t databases=%+v diagnostics=%v", resp.CleanCompletion, resp.Databases, resp.RuntimeDiagnostics)
	}
	if imageDigest(t, s.committed) == before {
		t.Fatal("publication did not advance the committed image")
	}
	if left, err := os.ReadDir(filepath.Join(s.private, "staged")); err != nil || len(left) != 0 {
		t.Fatalf("staged images remain: %v %v", left, err)
	}
}

// Live guest observations inside CPython WASI over a staged connection confirm
// refused functions, modules, file-access paths, PRAGMA tampering, and
// internal database tables are all denied.
func TestPythonGuestHardeningObservations(t *testing.T) {
	tables, err := hardeningtest.InternalTablesFromStore(t.Context(), filepath.Join(t.TempDir(), "internal.db"))
	testutil.FailErr(t, "enumerate initialized internal store", err)
	s := newStagedDatabase(t, true, "CREATE TABLE notes(k INTEGER PRIMARY KEY, v); INSERT INTO notes VALUES(1,'a')")
	guestProbeDir := t.TempDir()
	guestProbeFile := filepath.Join(guestProbeDir, "guest-probe.db")
	var probes []string
	for _, sqlStmt := range []string{
		fmt.Sprintf("SELECT readfile('%s')", guestProbeFile),
		fmt.Sprintf("SELECT writefile('%s', 'x')", guestProbeFile),
		fmt.Sprintf("VACUUM INTO '%s'", guestProbeFile),
		fmt.Sprintf("ATTACH DATABASE '%s' AS ext", guestProbeFile),
		fmt.Sprintf("PRAGMA temp_store_directory = '%s'", guestProbeDir),
		"SELECT load_extension('x')",
		"SELECT random()",
		"SELECT randomblob(4)",
		"SELECT sqlite_compileoption_get(0)",
		"SELECT sqlite_source_id()",
		"SELECT unlikely(1)",
		"CREATE VIRTUAL TABLE temp.bad_vtab USING fts5(x)",
		"PRAGMA trusted_schema=ON",
		"PRAGMA journal_mode=WAL",
	} {
		probes = append(probes, fmt.Sprintf("%q", sqlStmt))
	}
	for _, tbl := range tables[:min(8, len(tables))] {
		probes = append(probes, fmt.Sprintf("%q", "SELECT 1 FROM "+tbl+" LIMIT 1"))
	}
	code := "db = sqlite3.connect(PATH)\n" +
		"assert db.execute('SELECT 19').fetchone() == (19,)\n" +
		"for stmt in [" + strings.Join(probes, ", ") + "]:\n" +
		"    try:\n" +
		"        db.execute(stmt)\n" +
		"        raise AssertionError('admitted: ' + stmt)\n" +
		"    except sqlite3.DatabaseError:\n" +
		"        pass\n" +
		"assert db.execute('SELECT 19').fetchone() == (19,)\n" +
		"db.close()\n" +
		"print('hardened')\n"
	resp := s.run(t, code)
	if resp.ExitCode != 0 || resp.Stdout != "hardened\n" {
		t.Fatalf("guest hardening probes failed: exit=%d out=%q err=%q stop=%+v", resp.ExitCode, resp.Stdout, resp.Stderr, resp.Stop)
	}
	if _, err := os.Stat(guestProbeFile); !os.IsNotExist(err) {
		t.Fatalf("guest file-access probe touched %s: %v", guestProbeFile, err)
	}
}

// An attached database shows what this program already saved to it, and the
// rows derived from it are published with it.
func TestAttachedDatabaseShowsStagedChanges(t *testing.T) {
	s := newStagedDatabase(t, true, "CREATE TABLE notes(k INTEGER PRIMARY KEY, v)", "CREATE TABLE copied(v)")
	resp := s.run(t, `
peer = sqlite3.connect(PATH)
peer.execute("INSERT INTO notes VALUES(1,'fresh')")
peer.commit()
db = sqlite3.connect(PATHS[1])
db.execute("ATTACH DATABASE ? AS peer", (PATH,))
db.execute("INSERT INTO copied SELECT v FROM peer.notes")
db.commit()
print(db.execute("SELECT v FROM copied").fetchall())
db.close()
peer.close()
`)
	if resp.ExitCode != 0 || resp.Stdout != "[('fresh',)]\n" || resp.Databases == nil || resp.Databases.Outcome != portablepython.DatabasePublished || len(resp.Databases.RootOutcomes) != 2 {
		t.Fatalf("exit=%d out=%q err=%q databases=%+v diagnostics=%v", resp.ExitCode, resp.Stdout, resp.Stderr, resp.Databases, resp.RuntimeDiagnostics)
	}
}
