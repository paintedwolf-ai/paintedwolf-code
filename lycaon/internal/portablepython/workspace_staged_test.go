package portablepython_test

import (
	"context"
	"crypto/sha256"
	"database/sql"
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

// refusalKind names a refusal by its kind, in place of the host's code.
func refusalKind(err error) string { return string(shell.Kind(err)) }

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
	registry  *stagedRegistry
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
	out := stagedDatabase{private: private, registry: reg, databases: portablepython.Databases{
		Namespace: frame.Namespace(), Roots: map[string]string{}, Writable: map[string]bool{}, Broker: b, Budget: budget, Refusal: func(err error) (string, string) { return "", refusalKind(err) },
	}}
	var keys []string
	named := map[string]string{}
	for i, e := range frame.Entries() {
		operand := filepath.Join(dir, e.Name)
		r, err := shell.Run(t.Context(), shell.Invocation{Args: []string{operand, seeds[i]}, Broker: b, Budget: budget, OperationID: "seed"})
		if err != nil || r.Status != 0 {
			t.Fatalf("seed %+v %v", r, err)
		}
		if i == 0 {
			out.committed = filepath.Join(private, e.Key+".sqlite")
		}
		keys = append(keys, e.Key)
		named[e.Name] = e.Key
		out.databases.Order = append(out.databases.Order, e.Name)
		out.databases.Roots[e.Name] = operand
		out.databases.Writable[e.Name] = writable
	}
	out.databases.Validate = func(ctx context.Context, used ...string) error {
		consumed := keys
		if len(used) != 0 {
			consumed = nil
			for _, name := range used {
				consumed = append(consumed, named[name])
			}
		}
		return frame.Guard(ctx, consumed, func() error { return nil })
	}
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
		Caller: portablepython.Caller{
			CallID:  "staged",
			Actor:   "coordinator",
			View:    "primary",
			Surface: "agent",
		},
		Roots: []pythondocuments.HostRootConfig{{ID: "visible", Dir: t.TempDir()}},
		Databases: portablepython.DatabaseAccess{Open: func(context.Context, string) portablepython.Databases {
			return s.databases
		}},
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
    assert exc.host_code == "busy" and b2.in_transaction, exc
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

// fullStore has no room for another private copy.
type fullStore struct{ shell.Broker }

func (fullStore) Stage(context.Context, string) (shell.Staging, error) { return nil, shell.ErrQuota }

// TestFullStorageKeepsReads proves a program can still read a database when
// there is no room for its changes, and that its write names the limit.
func TestFullStorageKeepsReads(t *testing.T) {
	s := newStagedDatabase(t, true, "CREATE TABLE notes(k INTEGER PRIMARY KEY, v); INSERT INTO notes VALUES(1,'a')")
	s.databases.Broker = fullStore{s.databases.Broker}
	resp := s.run(t, `
db = sqlite3.connect(PATH)
print(db.execute("SELECT v FROM notes").fetchall())
for write in (
    lambda: db.execute("INSERT INTO notes VALUES(2,'b')"),
    lambda: db.executemany("INSERT INTO notes VALUES(?,'b')", [(2,)]),
):
    try:
        write()
    except sqlite3.OperationalError as e:
        print(e.host_code, db.in_transaction)
print(db.execute("SELECT count(*) FROM notes").fetchall())
`)
	if want := "[('a',)]\nbudget_exceeded False\nbudget_exceeded False\n[(1,)]\n"; resp.ExitCode != 0 || resp.Stdout != want {
		t.Fatalf("exit=%d out=%q want %q err=%q", resp.ExitCode, resp.Stdout, want, resp.Stderr)
	}
}

// TestOversizedValuesNameTheLimit covers each way a value crosses to and from
// the program. Rows sent before the refused one stay in the transaction, as in
// sqlite3.
func TestOversizedValuesNameTheLimit(t *testing.T) {
	s := newStagedDatabase(t, true, "CREATE TABLE notes(k INTEGER PRIMARY KEY, v)")
	resp := s.run(t, `
db = sqlite3.connect(PATH)
big = b"x" * (256 << 10)
for step in (
    lambda: db.execute("INSERT INTO notes VALUES(1,?)", (big,)),
    lambda: db.executemany("INSERT INTO notes VALUES(?,?)", [(2, b"ok"), (3, big)]),
    lambda: db.execute("SELECT zeroblob(262144)").fetchall(),
):
    try:
        step()
        print("accepted")
    except sqlite3.OperationalError as e:
        print(type(e).__name__)
print(db.execute("SELECT k FROM notes").fetchall())
`)
	if want := "QuotaExceededError\nQuotaExceededError\nQuotaExceededError\n[(2,)]\n"; resp.ExitCode != 0 || resp.Stdout != want {
		t.Fatalf("exit=%d out=%q want %q err=%q", resp.ExitCode, resp.Stdout, want, resp.Stderr)
	}
}

type detachOnHold struct {
	shell.Broker
	shell.Stager
	shell.Holder
	registry *stagedRegistry
}

func (b detachOnHold) Hold(ctx context.Context, stages []shell.Staging) (shell.Held, error) {
	b.registry.Lock()
	b.registry.inv.Roots = b.registry.inv.Roots[:1]
	b.registry.Unlock()
	return b.Holder.Hold(ctx, stages)
}

// TestSettlementRestsOnConsumedRoots detaches the second root after the
// change is approved. Changes that never read it still publish; changes derived from
// it do not, however its rows reached the first database.
func TestSettlementRestsOnConsumedRoots(t *testing.T) {
	for _, tc := range []struct {
		name, code string
		published  bool
	}{
		{"unused", "c = sqlite3.connect(PATH)\nc.execute('INSERT INTO items VALUES(2)')\nc.commit()", true},
		{"attached", "c = sqlite3.connect(PATH)\nc.execute('ATTACH ? AS other', (PATHS[1],))\nc.execute('INSERT INTO items SELECT n FROM other.items')\nc.commit()", false},
		{"copied by the program", "rows = sqlite3.connect(PATHS[1]).execute('SELECT n FROM items').fetchall()\nc = sqlite3.connect(PATH)\nc.executemany('INSERT INTO items VALUES(?)', rows)\nc.commit()", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const seed = "CREATE TABLE items(n INTEGER);INSERT INTO items VALUES(1)"
			s := newStagedDatabase(t, true, seed, seed)
			b := s.databases.Broker
			s.databases.Broker = detachOnHold{b, b.(shell.Stager), b.(shell.Holder), s.registry}
			resp := s.run(t, tc.code)
			if resp.ExitCode != 0 || resp.Databases == nil || len(s.registry.inv.Roots) != 1 {
				t.Fatalf("program did not reach publication: %+v", resp)
			}
			rows := queryInt64(t, s.committed, "SELECT count(*) FROM items")
			if published := resp.Databases.Outcome == portablepython.DatabasePublished; published != tc.published || (rows == 2) != tc.published {
				t.Fatalf("outcome %s with %d rows, want published %t", resp.Databases.Outcome, rows, tc.published)
			}
		})
	}
}

func queryInt64(t *testing.T, path, query string) int64 {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	testutil.FailErr(t, "open database", err)
	defer func() { testutil.FailErr(t, "close database", db.Close()) }()
	var n int64
	testutil.FailErr(t, query, db.QueryRowContext(t.Context(), query).Scan(&n))
	return n
}
