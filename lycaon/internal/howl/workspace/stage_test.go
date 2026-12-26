package workspace

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/internal/admit"
	"github.com/lycaon/lycaon/internal/howl/internal/sqlconn"
	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/testutil"
	"modernc.org/sqlite"
	lib "modernc.org/sqlite/lib"
)

type stageRegistry struct {
	sync.Mutex
	inv Inventory
}

func (r *stageRegistry) WithInventory(_ context.Context, fn func(Inventory) error) error {
	r.Lock()
	defer r.Unlock()
	return fn(r.inv)
}

type stageBudget struct{ held int64 }

func (b *stageBudget) Reserve(_ context.Context, _ string, n int64) (func(), error) {
	if n <= 0 || b.held+n > 256<<20 {
		return nil, errors.New("budget")
	}
	b.held += n
	return func() { b.held -= n }, nil
}

type noSource struct{}

func (noSource) Load(context.Context, []string) (relation.Snapshot, error) {
	return relation.Snapshot{ID: "epoch", Tables: map[string][][]any{"snapshot": {{int64(1), "epoch", "visible", nil, int64(0)}}}}, nil
}
func (noSource) Close() error { return nil }

// stagedBroker gives one staged connection its staged lease and opens
// everything else read-only, as the Python bridge does.
type stagedBroker struct {
	shell.Broker
	st shell.Staging
}

func (b stagedBroker) Open(ctx context.Context, operand string, readonly bool) (*shell.Lease, error) {
	if readonly {
		return b.Broker.Open(ctx, operand, true)
	}
	return b.st.Lease(ctx)
}

type stageFixture struct {
	t                *testing.T
	d                *Directory
	reg              *stageRegistry
	broker           *broker
	private, operand string
	committed        string
	budget           *stageBudget
	ops              int
}

func newStageFixture(t *testing.T) *stageFixture {
	t.Helper()
	private, dir := t.TempDir(), t.TempDir()
	reg := &stageRegistry{inv: Inventory{Scope: Scope{Project: "project", Session: "first", Actor: "writer"}, Roots: []Root{{ID: "root-A", Label: "src", Authority: "v1", Visible: true}}}}
	d := NewDirectory(private, nil)
	f, err := d.Capture(t.Context(), reg, reg.inv.Scope)
	testutil.FailErr(t, "capture", err)
	b, err := f.StoredBroker(dir, true, func(context.Context, string, string) (relation.Source, io.Closer, error) {
		return noSource{}, noSource{}, nil
	})
	testutil.FailErr(t, "broker", err)
	e := f.Entries()[0]
	fx := &stageFixture{t: t, d: d, reg: reg, broker: b.(*broker), private: private, operand: filepath.Join(dir, e.Name), committed: filepath.Join(private, e.Key+".sqlite"), budget: new(stageBudget)}
	t.Cleanup(func() {
		if err := d.Close(); err != nil || fx.budget.held != 0 {
			t.Errorf("directory close %v, held %d", err, fx.budget.held)
		}
	})
	return fx
}

// command runs statements through the managed command's committed write path.
func (fx *stageFixture) command(statements string) string {
	fx.t.Helper()
	fx.ops++
	var out bytes.Buffer
	r, err := shell.Run(fx.t.Context(), shell.Invocation{Args: []string{fx.operand, statements}, Broker: fx.broker, Budget: fx.budget, Stdout: &out, OperationID: fmt.Sprintf("op-%d", fx.ops), AdmitWrite: func(context.Context, shell.Write) error { return nil }})
	if err != nil || r.Status != 0 {
		fx.t.Fatalf("command %q: %+v %v", statements, r, err)
	}
	return out.String()
}

func (fx *stageFixture) stage(ctx context.Context) *Stage {
	fx.t.Helper()
	st, err := fx.broker.Stage(ctx, fx.operand)
	testutil.FailErr(fx.t, "stage", err)
	fx.t.Cleanup(func() { _ = st.Close() })
	return st.(*Stage)
}

func (fx *stageFixture) connect(ctx context.Context, st *Stage) *shell.Reader {
	fx.t.Helper()
	r, err := shell.OpenStaged(ctx, shell.Invocation{Args: []string{fx.operand}, Broker: stagedBroker{fx.broker, st}, Budget: fx.budget})
	testutil.FailErr(fx.t, "open staged", err)
	return r
}

func run(r *shell.Reader, q string) ([][]any, error) {
	c, err := r.Execute(q, shell.Parameters{})
	if err != nil {
		return nil, err
	}
	var rows [][]any
	for {
		row, err := c.Next()
		if err != nil {
			return rows, err
		}
		if row == nil {
			return rows, c.Close()
		}
		rows = append(rows, row)
	}
}

func mustRun(t *testing.T, r *shell.Reader, q string) [][]any {
	t.Helper()
	rows, err := run(r, q)
	if err != nil {
		t.Fatalf("%q: %v", q, err)
	}
	return rows
}

func digestFile(t *testing.T, path string) [32]byte {
	t.Helper()
	data, err := os.ReadFile(path)
	testutil.FailErr(t, "read image", err)
	return sha256.Sum256(data)
}

var hostPolicy = sync.OnceValue(func() admit.Policy {
	objects, err := schema.Objects()
	if err != nil {
		panic(err)
	}
	p := admit.Policy{Objects: map[string]schema.Object{}}
	for _, o := range objects {
		p.Objects[o.Qualified()] = o
	}
	return p
})

// dump renders an image's objects and rows. agent selects the objects the
// authorizer lets an agent write; otherwise the host-owned tables.
func dump(t *testing.T, path string, agent bool) string {
	t.Helper()
	uri, err := sqlconn.FileURI(path)
	testutil.FailErr(t, "uri", err)
	uri.RawQuery = "mode=ro"
	db, err := sql.Open("sqlite", uri.String())
	testutil.FailErr(t, "open dump", err)
	defer db.Close()
	rows, err := db.QueryContext(t.Context(), "SELECT type,name,tbl_name,coalesce(sql,''),rootpage FROM sqlite_schema ORDER BY type,name")
	testutil.FailErr(t, "schema", err)
	defer rows.Close()
	var out strings.Builder
	var tables []string
	for rows.Next() {
		var kind, name, table, ddl string
		var page int64
		testutil.FailErr(t, "scan schema", rows.Scan(&kind, &name, &table, &ddl, &page))
		if reserved := hostPolicy().Reserved(name) || hostPolicy().Reserved(table); reserved == agent {
			continue
		}
		fmt.Fprintf(&out, "%s %s %s\n", kind, name, ddl)
		// Virtual tables have no root page and hold no stored rows.
		if kind == "table" && page != 0 {
			tables = append(tables, name)
		}
	}
	testutil.FailErr(t, "schema rows", rows.Err())
	for _, table := range tables {
		dumpTable(t, db, table, &out)
	}
	return out.String()
}

func dumpTable(t *testing.T, db *sql.DB, table string, out *strings.Builder) {
	t.Helper()
	data, err := db.QueryContext(t.Context(), `SELECT * FROM "`+table+`" ORDER BY rowid`)
	testutil.FailErr(t, "rows", err)
	defer data.Close()
	cols, _ := data.Columns()
	for data.Next() {
		values := make([]any, len(cols))
		args := make([]any, len(cols))
		for i := range values {
			args[i] = &values[i]
		}
		testutil.FailErr(t, "scan", data.Scan(args...))
		fmt.Fprintf(out, "%s %v\n", table, values)
	}
	testutil.FailErr(t, "table rows", data.Err())
}

// applyTo copies the base image and applies a staged changeset to it.
func applyTo(t *testing.T, base []byte, changeset []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "applied.sqlite")
	testutil.FailErr(t, "write base", os.WriteFile(path, base, 0o600))
	db, err := sql.Open("sqlite", path)
	testutil.FailErr(t, "open applied", err)
	defer db.Close()
	c, err := db.Conn(t.Context())
	testutil.FailErr(t, "conn", err)
	defer c.Close()
	testutil.FailErr(t, "apply", c.Raw(func(raw any) error {
		return raw.(interface{ ApplyChangeset([]byte) error }).ApplyChangeset(changeset)
	}))
	return path
}

const stageSeed = `BEGIN;
CREATE TABLE notes(k INTEGER PRIMARY KEY, v);
INSERT INTO notes VALUES(1,'a'),(2,'b');
CREATE TABLE log(n, label);
INSERT INTO log VALUES(1,'x'),(2,'y');
CREATE INDEX log_n ON log(n);
CREATE VIEW seen AS SELECT n FROM log;
CREATE TRIGGER tidy AFTER INSERT ON notes WHEN new.v IS NULL BEGIN DELETE FROM notes WHERE k=new.k; END;
COMMIT`

// stagedWrites names at least one statement for every write action the
// authorizer admits. DML runs on a keyed and a keyless table.
var stagedWrites = map[sqlite.AuthorizerActionCode][]string{
	sqlite.AuthInsert:        {"INSERT INTO notes(k,v) VALUES(3,'c')", "INSERT INTO log VALUES(3,'z')"},
	sqlite.AuthUpdate:        {"UPDATE notes SET v='u' WHERE k=1", "UPDATE log SET label='u' WHERE n=2"},
	sqlite.AuthDelete:        {"DELETE FROM notes WHERE k=2", "DELETE FROM log WHERE n=1"},
	sqlite.AuthCreateTable:   {"CREATE TABLE extra(a, b)", "CREATE TABLE copied AS SELECT * FROM log"},
	sqlite.AuthDropTable:     {"DROP TABLE notes"},
	sqlite.AuthCreateIndex:   {"CREATE INDEX notes_v ON notes(v)"},
	sqlite.AuthDropIndex:     {"DROP INDEX log_n"},
	sqlite.AuthCreateView:    {"CREATE VIEW recent AS SELECT k FROM notes"},
	sqlite.AuthDropView:      {"DROP VIEW seen"},
	sqlite.AuthAlterTable:    {"ALTER TABLE notes ADD COLUMN w", "ALTER TABLE log RENAME TO journal"},
	sqlite.AuthCreateTrigger: {"CREATE TRIGGER copy AFTER INSERT ON log BEGIN INSERT INTO notes(v) VALUES(new.label); END"},
	sqlite.AuthDropTrigger:   {"DROP TRIGGER tidy"},
}

// For every write the command accepts, staging leaves the committed image
// byte-identical, the staged view equals what the command commits, and the
// recorded change set reproduces the staged rows on the base without
// touching a host-owned table.
func TestStagedWritesMatchTheCommandAndLeaveTheCommittedImage(t *testing.T) {
	for _, code := range admit.WriteActions() {
		statements := stagedWrites[code]
		if len(statements) == 0 {
			t.Fatalf("authorizer write action %d has no staged statement", code)
		}
		for _, q := range statements {
			t.Run(q, func(t *testing.T) {
				fx := newStageFixture(t)
				fx.command(stageSeed)
				base, err := os.ReadFile(fx.committed)
				testutil.FailErr(t, "read base", err)
				before := sha256.Sum256(base)
				st := fx.stage(t.Context())
				r := fx.connect(t.Context(), st)
				mustRun(t, r, q)
				closeReader(t, r)
				staged := dump(t, st.path, true)
				changes, err := st.Changes()
				testutil.FailErr(t, "changes", err)
				testutil.FailErr(t, "discard", st.Close())
				if digestFile(t, fx.committed) != before {
					t.Fatal("staging changed the committed image")
				}
				if _, err := os.Lstat(st.path); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("staged image kept after discard: %v", err)
				}
				if changes.Empty() || changes.Generation != 1 {
					t.Fatalf("change not reported: %+v", changes)
				}
				fx.command(q)
				if committed := dump(t, fx.committed, true); committed != staged {
					t.Fatalf("staged view differs from the command\nstaged:\n%s\ncommand:\n%s", staged, committed)
				}
				if changes.SchemaChanged {
					return
				}
				applied := applyTo(t, base, changes.Changeset)
				if got := dump(t, applied, true); got != staged {
					t.Fatalf("change set does not reproduce the staged rows\napplied:\n%s\nstaged:\n%s", got, staged)
				}
				if dump(t, applied, false) != dumpBytes(t, base, false) {
					t.Fatal("change set touched a host-owned table")
				}
			})
		}
	}
}

func dumpBytes(t *testing.T, image []byte, agent bool) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "image.sqlite")
	testutil.FailErr(t, "write image", os.WriteFile(path, image, 0o600))
	return dump(t, path, agent)
}

// The program reads its own writes through commit, savepoints, rollback and
// the implicit transaction, across connections of one invocation. TEMP stays
// with its connection and never enters the change set; graph tables stay
// read-only; edit requests are refused until they can be staged.
func TestStagedConnectionReadsItsOwnWrites(t *testing.T) {
	fx := newStageFixture(t)
	fx.command(stageSeed)
	before := digestFile(t, fx.committed)
	st := fx.stage(t.Context())
	r := fx.connect(t.Context(), st)
	count := func(want int64) {
		t.Helper()
		if rows := mustRun(t, r, "SELECT count(*) FROM log"); rows[0][0] != want {
			t.Fatalf("rows %v, want %d", rows, want)
		}
	}
	mustRun(t, r, "INSERT INTO log VALUES(3,'c')")
	count(3)
	testutil.FailErr(t, "implicit begin", r.BeginImplicit("INSERT INTO log VALUES(4,'d')"))
	mustRun(t, r, "INSERT INTO log VALUES(4,'d')")
	count(4)
	testutil.FailErr(t, "rollback", r.Rollback())
	count(3)
	testutil.FailErr(t, "implicit begin", r.BeginImplicit("  INSERT INTO log VALUES(5,'e')"))
	mustRun(t, r, "INSERT INTO log VALUES(5,'e')")
	testutil.FailErr(t, "commit", r.Commit())
	testutil.FailErr(t, "rollback after commit", r.Rollback())
	count(4)
	mustRun(t, r, "BEGIN")
	mustRun(t, r, "SAVEPOINT a")
	mustRun(t, r, "INSERT INTO log VALUES(6,'f')")
	mustRun(t, r, "ROLLBACK TO a")
	mustRun(t, r, "RELEASE a")
	mustRun(t, r, "INSERT INTO log VALUES(7,'g')")
	testutil.FailErr(t, "commit", r.Commit())
	count(5)
	mustRun(t, r, "CREATE TEMP TABLE scratch(x)")
	mustRun(t, r, "INSERT INTO scratch VALUES(1)")
	testutil.FailErr(t, "begin for select", r.BeginImplicit("SELECT 1"))
	for q, kind := range map[string]shell.ErrorKind{
		"DELETE FROM calls": shell.Admission,
		"INSERT INTO rename_requests(snapshot_id,definition_id,new_name) VALUES('s','d','n')": shell.Admission,
	} {
		if _, err := run(r, q); shell.Kind(err) != kind {
			t.Errorf("%q: %s, want %s", q, chain(err), kind)
		}
	}
	mustRun(t, r, "BEGIN")
	mustRun(t, r, "INSERT INTO log VALUES(8,'uncommitted')")
	closeReader(t, r)
	r = fx.connect(t.Context(), st)
	count(5)
	if _, err := run(r, "SELECT * FROM scratch"); err == nil {
		t.Fatal("TEMP outlived its connection")
	}
	mustRun(t, r, "DELETE FROM log WHERE n=3")
	closeReader(t, r)
	staged := dump(t, st.path, true)
	changes, err := st.Changes()
	testutil.FailErr(t, "changes", err)
	base, err := os.ReadFile(fx.committed)
	testutil.FailErr(t, "read base", err)
	if got := dump(t, applyTo(t, base, changes.Changeset), true); got != staged {
		t.Fatalf("connections' change sets do not combine\napplied:\n%s\nstaged:\n%s", got, staged)
	}
	testutil.FailErr(t, "discard", st.Close())
	if digestFile(t, fx.committed) != before {
		t.Fatal("staging changed the committed image")
	}
}

// A keyless table, as pandas to_sql creates, is recorded by rowid when it is
// created, appended to, updated and deleted from in place. Publication
// creates the object first, then applies the rows.
func TestKeylessTableChangesAreRecorded(t *testing.T) {
	const create = `CREATE TABLE frame("index" INTEGER, a TEXT, b REAL)`
	fx := newStageFixture(t)
	fx.command("CREATE TABLE seed(k INTEGER PRIMARY KEY)")
	base, err := os.ReadFile(fx.committed)
	testutil.FailErr(t, "read base", err)
	st := fx.stage(t.Context())
	r := fx.connect(t.Context(), st)
	mustRun(t, r, create)
	mustRun(t, r, "INSERT INTO frame VALUES(0,'x',1.5),(1,'y',2.5)")
	closeReader(t, r)
	r = fx.connect(t.Context(), st)
	mustRun(t, r, "INSERT INTO frame VALUES(2,'z',3.5)")
	mustRun(t, r, "UPDATE frame SET b=b*2 WHERE a='y'")
	mustRun(t, r, "DELETE FROM frame WHERE a='x'")
	closeReader(t, r)
	staged := dump(t, st.path, true)
	changes, err := st.Changes()
	testutil.FailErr(t, "changes", err)
	testutil.FailErr(t, "discard", st.Close())
	if !changes.SchemaChanged || len(changes.Changeset) == 0 {
		t.Fatalf("keyless changes missing: %+v", changes)
	}
	path := filepath.Join(t.TempDir(), "published.sqlite")
	testutil.FailErr(t, "write base", os.WriteFile(path, base, 0o600))
	db, err := sql.Open("sqlite", path)
	testutil.FailErr(t, "open", err)
	defer db.Close()
	c, err := db.Conn(t.Context())
	testutil.FailErr(t, "conn", err)
	defer c.Close()
	_, err = c.ExecContext(t.Context(), create)
	testutil.FailErr(t, "create object", err)
	testutil.FailErr(t, "apply", c.Raw(func(raw any) error {
		return raw.(interface{ ApplyChangeset([]byte) error }).ApplyChangeset(changes.Changeset)
	}))
	if got := dump(t, path, true); got != staged {
		t.Fatalf("keyless rows not reproduced\npublished:\n%s\nstaged:\n%s", got, staged)
	}
}

// Adding a column after a table already has recorded changes in the same
// staged session and then writing again records both the schema change and
// the row changes cleanly.
func TestStagedAlterTableAddColumnThenWrite(t *testing.T) {
	fx := newStageFixture(t)
	fx.command(stageSeed)
	base, err := os.ReadFile(fx.committed)
	testutil.FailErr(t, "read base", err)
	before := sha256.Sum256(base)
	st := fx.stage(t.Context())
	r := fx.connect(t.Context(), st)
	mustRun(t, r, "INSERT INTO notes(k,v) VALUES(3,'c')")
	mustRun(t, r, "ALTER TABLE notes ADD COLUMN w TEXT DEFAULT 'd'")
	mustRun(t, r, "INSERT INTO notes(k,v,w) VALUES(4,'e','f')")
	mustRun(t, r, "UPDATE notes SET w='u' WHERE k=1")
	closeReader(t, r)
	staged := dump(t, st.path, true)
	changes, err := st.Changes()
	testutil.FailErr(t, "changes", err)
	testutil.FailErr(t, "discard", st.Close())
	if digestFile(t, fx.committed) != before {
		t.Fatal("staging changed the committed image")
	}
	if !changes.SchemaChanged || len(changes.Changeset) == 0 {
		t.Fatalf("alter+write changes missing: %+v", changes)
	}
	path := filepath.Join(t.TempDir(), "published.sqlite")
	testutil.FailErr(t, "write base", os.WriteFile(path, base, 0o600))
	db, err := sql.Open("sqlite", path)
	testutil.FailErr(t, "open", err)
	defer db.Close()
	c, err := db.Conn(t.Context())
	testutil.FailErr(t, "conn", err)
	defer c.Close()
	_, err = c.ExecContext(t.Context(), "ALTER TABLE notes ADD COLUMN w TEXT DEFAULT 'd'")
	testutil.FailErr(t, "alter", err)
	testutil.FailErr(t, "apply", c.Raw(func(raw any) error {
		return raw.(interface{ ApplyChangeset([]byte) error }).ApplyChangeset(changes.Changeset)
	}))
	if got := dump(t, path, true); got != staged {
		t.Fatalf("alter+write rows not reproduced\npublished:\n%s\nstaged:\n%s", got, staged)
	}
}

func TestCopyImageRefusesOverwrite(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src.sqlite")
	dst := filepath.Join(dir, "dst.sqlite")
	testutil.FailErr(t, "write src", os.WriteFile(src, []byte("source"), 0o600))
	testutil.FailErr(t, "copy fresh", copyImage(src, dst))
	got, err := os.ReadFile(dst)
	testutil.FailErr(t, "read dst", err)
	if string(got) != "source" {
		t.Fatalf("copied %q, want %q", got, "source")
	}
	if err := copyImage(src, dst); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("overwrite returned %v, want %v", err, ErrUnavailable)
	}
}

// Two open handles on one staged root keep independent transactions, TEMP
// objects, cursors and close lifetimes. A TEMP cursor never blocks another
// handle's commit; a main read lock produces a busy commit with zero busy
// wait, preserves the reader, and succeeds after the lock is released.
// Changes are recorded in commit order even when handles close out of order.
func TestStagedTwoConnectionsIsolationAndBusyCommit(t *testing.T) {
	fx := newStageFixture(t)
	fx.command(stageSeed)
	base, err := os.ReadFile(fx.committed)
	testutil.FailErr(t, "read base", err)
	before := sha256.Sum256(base)
	st := fx.stage(t.Context())

	// Part 1: TEMP cursor on A while B writes, commits and closes.
	rA := fx.connect(t.Context(), st)
	rB := fx.connect(t.Context(), st)
	mustRun(t, rA, "CREATE TEMP TABLE scratch(x)")
	mustRun(t, rA, "INSERT INTO scratch VALUES(1),(2)")
	mustRun(t, rA, "BEGIN")
	curA, err := rA.Execute("SELECT x FROM scratch ORDER BY x", shell.Parameters{})
	testutil.FailErr(t, "open temp cursor", err)
	row, err := curA.Next()
	testutil.FailErr(t, "first temp row", err)
	if len(row) != 1 || row[0] != int64(1) {
		t.Fatalf("first temp row = %v, want [1]", row)
	}
	if _, err := run(rB, "SELECT * FROM scratch"); err == nil {
		t.Fatal("B saw A's TEMP table")
	}
	mustRun(t, rB, "INSERT INTO notes(k,v) VALUES(10,'from-b')")
	closeReader(t, rB)
	row, err = curA.Next()
	testutil.FailErr(t, "second temp row", err)
	if len(row) != 1 || row[0] != int64(2) {
		t.Fatalf("second temp row = %v, want [2]", row)
	}
	row, err = curA.Next()
	testutil.FailErr(t, "temp eof", err)
	if row != nil {
		t.Fatalf("expected temp EOF, got %v", row)
	}
	testutil.FailErr(t, "close temp cursor", curA.Close())
	testutil.FailErr(t, "rollback A", rA.Rollback())
	mustRun(t, rA, "UPDATE notes SET v='from-a' WHERE k=10")
	closeReader(t, rA)

	// Part 2: Interleaved commits closed out of order (C commits first, D
	// updates C's row and closes before C closes).
	rC := fx.connect(t.Context(), st)
	rD := fx.connect(t.Context(), st)
	mustRun(t, rC, "INSERT INTO notes(k,v) VALUES(20,'from-c')")
	mustRun(t, rD, "UPDATE notes SET v='from-d' WHERE k=20")
	closeReader(t, rD)
	mustRun(t, rC, "BEGIN")
	mustRun(t, rC, "INSERT INTO notes(k,v) VALUES(21,'uncommitted')")
	closeReader(t, rC)

	// Part 3: Main read lock on A blocks B's commit with Busy (zero wait),
	// preserves A's cursor, and B's commit succeeds after A releases the lock.
	rE := fx.connect(t.Context(), st)
	rF := fx.connect(t.Context(), st)
	mustRun(t, rE, "BEGIN")
	curMain, err := rE.Execute("SELECT k FROM notes ORDER BY k", shell.Parameters{})
	testutil.FailErr(t, "open main cursor", err)
	row, err = curMain.Next()
	testutil.FailErr(t, "first main row", err)
	if len(row) != 1 || row[0] != int64(1) {
		t.Fatalf("first main row = %v, want [1]", row)
	}
	mustRun(t, rF, "BEGIN")
	mustRun(t, rF, "INSERT INTO notes(k,v) VALUES(30,'after-release')")
	if err := rF.Commit(); shell.Kind(err) != shell.Busy {
		t.Fatalf("commit under main read lock: %v (kind %s), want busy (SQLITE_BUSY)", err, shell.Kind(err))
	} else {
		var se *sqlite.Error
		if !errors.As(err, &se) || se.Code()&255 != lib.SQLITE_BUSY {
			t.Fatalf("commit under main read lock: %v, want SQLITE_BUSY", err)
		}
	}
	// A's cursor is preserved and can finish reading.
	var seen []int64
	seen = append(seen, row[0].(int64))
	for {
		row, err = curMain.Next()
		testutil.FailErr(t, "next main row", err)
		if row == nil {
			break
		}
		seen = append(seen, row[0].(int64))
	}
	testutil.FailErr(t, "close main cursor", curMain.Close())
	if len(seen) != 4 {
		t.Fatalf("main cursor saw %v, want 4 committed rows", seen)
	}
	testutil.FailErr(t, "release main read lock", rE.Rollback())
	testutil.FailErr(t, "retry commit after release", rF.Commit())
	closeReader(t, rF)
	closeReader(t, rE)

	staged := dump(t, st.path, true)
	changes, err := st.Changes()
	testutil.FailErr(t, "changes", err)
	testutil.FailErr(t, "discard", st.Close())
	if digestFile(t, fx.committed) != before {
		t.Fatal("staging changed the committed image")
	}
	if got := dump(t, applyTo(t, base, changes.Changeset), true); got != staged {
		t.Fatalf("interleaved change set does not match staged view\napplied:\n%s\nstaged:\n%s", got, staged)
	}
}

// Logical copy size is reserved against remaining staged-byte capacity before
// cloning or copying, with other staged work present. One byte over refuses
// with no staged image and no leaked reservation; exact limit succeeds.
func TestStagedCopyQuotaExactLimitAndOneByteOver(t *testing.T) {
	private, dir := t.TempDir(), t.TempDir()
	reg := &stageRegistry{inv: Inventory{
		Scope: Scope{Project: "project", Session: "first", Actor: "writer"},
		Roots: []Root{
			{ID: "root-A", Label: "alpha", Authority: "v1", Visible: true},
			{ID: "root-B", Label: "beta", Authority: "v1", Visible: true},
		},
	}}
	d := NewDirectory(private, nil)
	t.Cleanup(func() { testutil.FailErr(t, "close directory", d.Close()) })
	f, err := d.Capture(t.Context(), reg, reg.inv.Scope)
	testutil.FailErr(t, "capture", err)
	b, err := f.StoredBroker(dir, true, func(context.Context, string, string) (relation.Source, io.Closer, error) {
		return noSource{}, noSource{}, nil
	})
	testutil.FailErr(t, "broker", err)
	br := b.(*broker)
	budget := new(stageBudget)
	entries := f.Entries()
	opA := filepath.Join(dir, entries[0].Name)
	opB := filepath.Join(dir, entries[1].Name)
	committedB := filepath.Join(private, entries[1].Key+".sqlite")
	seed := func(op, id, stmt string) {
		t.Helper()
		var out bytes.Buffer
		r, err := shell.Run(t.Context(), shell.Invocation{Args: []string{op, stmt}, Broker: br, Budget: budget, Stdout: &out, OperationID: id, AdmitWrite: func(context.Context, shell.Write) error { return nil }})
		if err != nil || r.Status != 0 {
			t.Fatalf("seed %s: %+v %v", id, r, err)
		}
	}
	seed(opA, "seed-a", "CREATE TABLE a(b); INSERT INTO a VALUES(zeroblob(4096))")
	seed(opB, "seed-b", "CREATE TABLE b(b); INSERT INTO b VALUES(zeroblob(16384))")
	beforeB := digestFile(t, committedB)

	// Stage root-A and grow it so other staged copy + growth work is present.
	stA, err := br.Stage(t.Context(), opA)
	testutil.FailErr(t, "stage A", err)
	rA, err := shell.OpenStaged(t.Context(), shell.Invocation{Args: []string{opA}, Broker: stagedBroker{br, stA}, Budget: budget})
	testutil.FailErr(t, "open A", err)
	mustRun(t, rA, "INSERT INTO a VALUES(zeroblob(8192))")
	closeReader(t, rA)

	infoA, err := os.Lstat(filepath.Join(private, entries[0].Key+".sqlite"))
	testutil.FailErr(t, "stat A", err)
	infoB, err := os.Lstat(committedB)
	testutil.FailErr(t, "stat B", err)
	sizeB := infoB.Size()

	// Fill committed space so remaining capacity is exactly sizeB - 1.
	targetFiller := SessionBytes - infoA.Size() - sizeB - d.usage.stagedTotal - d.usage.stagedCopyTotal - (sizeB - 1)
	var fillers []string
	rem := targetFiller
	for i := 0; rem > 0; i++ {
		n := min(rem, shell.RootBytes)
		p := filepath.Join(private, fmt.Sprintf("filler-%d.sqlite", i))
		fl, err := os.Create(p)
		testutil.FailErr(t, "create filler", err)
		testutil.FailErr(t, "size filler", errors.Join(fl.Truncate(n), fl.Close()))
		fillers = append(fillers, p)
		rem -= n
	}
	d.usage.files = nil

	copyTotalBefore := d.usage.stagedCopyTotal
	stagedBefore, err := os.ReadDir(filepath.Join(private, stagedDir))
	testutil.FailErr(t, "list staged before", err)

	// One byte over limit: refused with ErrQuota, no staged file, no leaked reservation.
	if _, err := br.Stage(t.Context(), opB); !errors.Is(err, shell.ErrQuota) {
		t.Fatalf("one byte over limit: got %v, want %v", err, shell.ErrQuota)
	}
	stagedAfter, err := os.ReadDir(filepath.Join(private, stagedDir))
	testutil.FailErr(t, "list staged after", err)
	if len(stagedAfter) != len(stagedBefore) {
		t.Fatalf("over-quota stage created file: before=%d after=%d", len(stagedBefore), len(stagedAfter))
	}
	if d.usage.stagedCopyTotal != copyTotalBefore {
		t.Fatalf("over-quota stage leaked reservation: got %d, want %d", d.usage.stagedCopyTotal, copyTotalBefore)
	}
	if digestFile(t, committedB) != beforeB {
		t.Fatal("over-quota refusal modified committed image")
	}

	// Free exactly 1 byte: remaining capacity is now exactly sizeB.
	lastFiller := fillers[len(fillers)-1]
	linfo, err := os.Lstat(lastFiller)
	testutil.FailErr(t, "stat last filler", err)
	testutil.FailErr(t, "shrink filler by 1 byte", os.Truncate(lastFiller, linfo.Size()-1))
	d.usage.files = nil

	stB, err := br.Stage(t.Context(), opB)
	testutil.FailErr(t, "stage B at exact limit", err)
	if d.usage.stagedCopyTotal != copyTotalBefore+sizeB {
		t.Fatalf("exact-limit reservation = %d, want %d", d.usage.stagedCopyTotal, copyTotalBefore+sizeB)
	}
	testutil.FailErr(t, "close B", stB.Close())
	if d.usage.stagedCopyTotal != copyTotalBefore {
		t.Fatalf("reservation after B close = %d, want %d", d.usage.stagedCopyTotal, copyTotalBefore)
	}
	testutil.FailErr(t, "close A", stA.Close())
	if d.usage.stagedCopyTotal != 0 || d.usage.stagedTotal != 0 {
		t.Fatalf("charges after close: copy=%d growth=%d", d.usage.stagedCopyTotal, d.usage.stagedTotal)
	}
}

// Every writable root runs in delete journal mode (proved from SQLite), and
// staging refuses any -wal, -shm or -journal sidecar both with and without a
// main file.
func TestStagedDeleteJournalAndSidecarRefusal(t *testing.T) {
	// With a main file: prove delete journal mode and sidecar refusal.
	fx := newStageFixture(t)
	fx.command(stageSeed)
	before := digestFile(t, fx.committed)

	checkDeleteMode := func(path string) {
		t.Helper()
		uri, err := sqlconn.FileURI(path)
		testutil.FailErr(t, "uri", err)
		uri.RawQuery = "mode=ro"
		db, err := sql.Open("sqlite", uri.String())
		testutil.FailErr(t, "open", err)
		defer db.Close()
		var mode string
		testutil.FailErr(t, "journal_mode", db.QueryRowContext(t.Context(), "PRAGMA main.journal_mode").Scan(&mode))
		if mode != "delete" {
			t.Fatalf("%s journal_mode = %q, want delete", filepath.Base(path), mode)
		}
	}
	checkDeleteMode(fx.committed)

	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		sidecar := fx.committed + suffix
		testutil.FailErr(t, "write sidecar "+suffix, os.WriteFile(sidecar, []byte("x"), 0o600))
		if _, err := fx.broker.Stage(t.Context(), fx.operand); err == nil || (!errors.Is(err, ErrUnavailable) && !errors.Is(err, ErrStale) && !errors.Is(err, ErrBusy) && shell.Kind(err) != shell.Unreadable) {
			t.Fatalf("with main + %s: got %v, want unavailable, stale, busy, or unreadable", suffix, err)
		}
		if entries, err := os.ReadDir(filepath.Join(fx.private, stagedDir)); err == nil && len(entries) != 0 {
			t.Fatalf("with main + %s left %d staged files", suffix, len(entries))
		}
		if fx.d.usage.stagedCopyTotal != 0 {
			t.Fatalf("with main + %s leaked copy reservation %d", suffix, fx.d.usage.stagedCopyTotal)
		}
		testutil.FailErr(t, "remove sidecar "+suffix, os.Remove(sidecar))
	}
	if digestFile(t, fx.committed) != before {
		t.Fatal("sidecar refusal changed committed image")
	}
	st := fx.stage(t.Context())
	checkDeleteMode(st.path)
	testutil.FailErr(t, "close staged", st.Close())

	// Without a main file (fresh root): all three sidecars must also be refused.
	fresh := newStageFixture(t)
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		sidecar := fresh.committed + suffix
		testutil.FailErr(t, "write fresh sidecar "+suffix, os.WriteFile(sidecar, []byte("x"), 0o600))
		if _, err := fresh.broker.Stage(t.Context(), fresh.operand); err == nil || (!errors.Is(err, ErrUnavailable) && !errors.Is(err, ErrBusy) && shell.Kind(err) != shell.Unreadable) {
			t.Fatalf("without main + %s: got %v, want unavailable, busy, or unreadable", suffix, err)
		}
		if entries, err := os.ReadDir(filepath.Join(fresh.private, stagedDir)); err == nil && len(entries) != 0 {
			t.Fatalf("without main + %s left %d staged files", suffix, len(entries))
		}
		testutil.FailErr(t, "remove fresh sidecar "+suffix, os.Remove(sidecar))
	}
	stFresh := fresh.stage(t.Context())
	rFresh := fresh.connect(t.Context(), stFresh)
	mustRun(t, rFresh, "CREATE TABLE t(x)")
	closeReader(t, rFresh)
	checkDeleteMode(stFresh.path)
	testutil.FailErr(t, "close fresh staged", stFresh.Close())

	// Control: a root left in WAL mode is refused with nothing staged.
	walFx := newStageFixture(t)
	walFx.command(stageSeed)
	db, err := sql.Open("sqlite", walFx.committed)
	testutil.FailErr(t, "open wal control", err)
	var mode string
	testutil.FailErr(t, "set wal", db.QueryRowContext(t.Context(), "PRAGMA journal_mode=WAL").Scan(&mode))
	if mode != "wal" {
		t.Fatalf("control journal_mode = %q, want wal", mode)
	}
	_, err = db.ExecContext(t.Context(), "INSERT INTO notes VALUES(99,'wal')")
	testutil.FailErr(t, "write wal", err)
	if _, err := walFx.broker.Stage(t.Context(), walFx.operand); err == nil || (!errors.Is(err, ErrUnavailable) && !errors.Is(err, ErrStale) && !errors.Is(err, ErrUnreadable)) {
		_ = db.Close()
		t.Fatalf("WAL root staged: %v", err)
	}
	testutil.FailErr(t, "close wal db", db.Close())
}

// Staged growth is charged to the session limit with committed work. Running
// out is the statement's typed error and leaves that statement no effect;
// another root's publication sees the staged charge.
func TestStagedGrowthIsChargedAtTheStatement(t *testing.T) {
	fx := newStageFixture(t)
	fx.command("CREATE TABLE blobs(b)")
	info, err := os.Lstat(fx.committed)
	testutil.FailErr(t, "stat", err)
	free := SessionBytes - info.Size() - 1<<20
	for i := 0; free > 0; i++ {
		n := min(free, shell.RootBytes)
		f, err := os.Create(filepath.Join(fx.private, fmt.Sprintf("filler-%d.sqlite", i)))
		testutil.FailErr(t, "filler", err)
		testutil.FailErr(t, "size filler", errors.Join(f.Truncate(n), f.Close()))
		free -= n
	}
	fx.d.usage.files = nil
	st := fx.stage(t.Context())
	r := fx.connect(t.Context(), st)
	for _, implicit := range []bool{false, true} {
		if implicit {
			testutil.FailErr(t, "begin", r.BeginImplicit("INSERT INTO blobs VALUES(1)"))
		}
		mustRun(t, r, "INSERT INTO blobs VALUES(zeroblob(4096))")
		if _, err := run(r, "INSERT INTO blobs VALUES(zeroblob(2097152))"); shell.Kind(err) != shell.BudgetExceeded {
			t.Fatalf("implicit=%t: over-quota write %v", implicit, err)
		}
		if implicit {
			testutil.FailErr(t, "commit", r.Commit())
		}
	}
	if rows := mustRun(t, r, "SELECT count(*), sum(length(b)) FROM blobs"); rows[0][0] != int64(2) || rows[0][1] != int64(8192) {
		t.Fatalf("refused statements left rows: %v", rows)
	}
	closeReader(t, r)
	if fx.d.usage.stagedTotal <= 0 {
		t.Fatal("staged growth not charged")
	}
	// The staged growth is what its own root is about to save, so it leaves
	// that root the whole room and every other root only what remains.
	fits := errors.New("fits")
	own := fx.broker.frame.entries[0].Key
	for key, want := range map[string]error{own: fits, "another": shell.ErrQuota} {
		room := SessionBytes - fx.d.usage.total + fx.d.usage.files[key]
		release, err := fx.d.acquire(t.Context(), key)
		testutil.FailErr(t, "acquire "+key, err)
		if err := fx.d.publish(t.Context(), key, room, func() error { return fits }); !errors.Is(err, want) {
			t.Fatalf("publishing %d bytes to %s: %v, want %v", room, key, err, want)
		}
		release()
	}
	testutil.FailErr(t, "discard", st.Close())
	if fx.d.usage.stagedTotal != 0 {
		t.Fatalf("charge kept after discard: %d", fx.d.usage.stagedTotal)
	}
}

// Cancellation at each staged write boundary (copy, writer slot, charge and
// commit) returns the context error, commits nothing and charges nothing.
func TestStagedWriteBoundariesHonourCancellation(t *testing.T) {
	fx := newStageFixture(t)
	fx.command(stageSeed)
	before := digestFile(t, fx.committed)
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := fx.broker.Stage(cancelled, fx.operand); !errors.Is(err, context.Canceled) {
		t.Fatalf("stage after cancel: %v", err)
	}
	entries, err := os.ReadDir(filepath.Join(fx.private, stagedDir))
	if err == nil && len(entries) != 0 {
		t.Fatalf("cancelled stage left %d files", len(entries))
	}
	st := fx.stage(t.Context())
	if _, err := fx.d.acquireStaged(cancelled, st.id, st.path); !errors.Is(err, context.Canceled) {
		t.Fatalf("writer slot after cancel: %v", err)
	}
	release, err := fx.d.acquireStaged(t.Context(), st.id, st.path)
	testutil.FailErr(t, "acquire", err)
	if err := fx.d.publishStaged(cancelled, st.id, st.path, st.size, st.size+4096, func() error { t.Fatal("committed after cancel"); return nil }); !errors.Is(err, context.Canceled) {
		t.Fatalf("charge after cancel: %v", err)
	}
	release()
	ctx, stop := context.WithCancel(t.Context())
	r := fx.connect(ctx, st)
	mustRun(t, r, "BEGIN")
	mustRun(t, r, "INSERT INTO notes VALUES(9,'cancelled')")
	stop()
	if _, err := run(r, "INSERT INTO notes VALUES(10,'after')"); shell.Kind(err) != shell.Interrupted {
		t.Fatalf("statement after cancel: %v", err)
	}
	_ = r.Close()
	changes, err := st.Changes()
	testutil.FailErr(t, "changes", err)
	if !changes.Empty() || fx.d.usage.stagedTotal != 0 {
		t.Fatalf("cancelled transaction staged %+v, charged %d", changes, fx.d.usage.stagedTotal)
	}
	testutil.FailErr(t, "discard", st.Close())
	if digestFile(t, fx.committed) != before {
		t.Fatal("cancellation changed the committed image")
	}
}

// Read-only views never stage: a read-only broker, a read-only root and a
// handoff pairing all refuse, and nothing is created.
func TestReadOnlyViewsNeverStage(t *testing.T) {
	fx := newStageFixture(t)
	fx.command(stageSeed)
	ro := *fx.broker
	ro.disk = false
	if _, err := ro.Stage(t.Context(), fx.operand); !errors.Is(err, shell.ErrReadOnlyRoot) || shell.Kind(err) != shell.ReadOnly {
		t.Fatalf("read-only broker staged: %v", err)
	}
	fx.reg.Lock()
	fx.reg.inv.Roots[0].ReadOnly = true
	fx.reg.Unlock()
	f, err := fx.d.Capture(t.Context(), fx.reg, fx.reg.inv.Scope)
	testutil.FailErr(t, "capture", err)
	b, err := f.StoredBroker(filepath.Dir(fx.operand), true, func(context.Context, string, string) (relation.Source, io.Closer, error) {
		return noSource{}, noSource{}, nil
	})
	testutil.FailErr(t, "broker", err)
	if _, err := b.(shell.Stager).Stage(t.Context(), fx.operand); !errors.Is(err, shell.ErrReadOnlyRoot) {
		t.Fatalf("read-only root staged: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(fx.private, stagedDir)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("read-only view created staging storage: %v", err)
	}
}

// Opening a directory removes staged images an earlier process left and
// keeps every image a running invocation holds.
func TestDirectoryOpenSweepsOnlyUnheldStages(t *testing.T) {
	fx := newStageFixture(t)
	fx.command(stageSeed)
	held := fx.stage(t.Context())
	left := filepath.Join(fx.private, stagedDir, "0123456789abcdef0123456789abcdef.sqlite")
	for _, path := range []string{left, left + "-journal"} {
		testutil.FailErr(t, "leftover", os.WriteFile(path, []byte("left"), 0o600))
	}
	reopened := NewDirectory(fx.private, nil)
	_, err := reopened.Capture(t.Context(), fx.reg, fx.reg.inv.Scope)
	testutil.FailErr(t, "reopen", err)
	testutil.FailErr(t, "close reopened", reopened.Close())
	for _, path := range []string{left, left + "-journal"} {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("leftover %s kept: %v", filepath.Base(path), err)
		}
	}
	if _, err := os.Lstat(held.path); err != nil {
		t.Fatalf("held staged image removed: %v", err)
	}
	testutil.FailErr(t, "discard", held.Close())
}

// A connection that commits while alone and stays open must still preserve
// the original schema baseline and exact commit order when a later connection
// opens and closes before it. Any capture failure after commit invalidates
// the staged result.
func TestStagedLateOpenPreservesBaselineAndCommitOrder(t *testing.T) {
	t.Run("schema_change_then_late_open_closes_first", func(t *testing.T) {
		const create = "CREATE TABLE late_tbl(id INTEGER PRIMARY KEY, val TEXT)"
		fx := newStageFixture(t)
		fx.command(stageSeed)
		base, err := os.ReadFile(fx.committed)
		testutil.FailErr(t, "read base", err)
		st := fx.stage(t.Context())
		a := fx.connect(t.Context(), st)
		mustRun(t, a, create)
		mustRun(t, a, "INSERT INTO late_tbl VALUES(1,'from_a')")
		// B opens after A's committed schema change and closes before A.
		b := fx.connect(t.Context(), st)
		if rows := mustRun(t, b, "SELECT val FROM late_tbl WHERE id=1"); len(rows) != 1 || len(rows[0]) != 1 || rows[0][0] != "from_a" {
			t.Fatalf("late open read = %v, want [[from_a]]", rows)
		}
		closeReader(t, b)
		closeReader(t, a)
		staged := dump(t, st.path, true)
		changes, err := st.Changes()
		testutil.FailErr(t, "changes", err)
		testutil.FailErr(t, "discard", st.Close())
		if !changes.SchemaChanged || len(changes.Changeset) == 0 {
			t.Fatalf("schema change lost across late open: %+v", changes)
		}
		path := filepath.Join(t.TempDir(), "published.sqlite")
		testutil.FailErr(t, "write base", os.WriteFile(path, base, 0o600))
		db, err := sql.Open("sqlite", path)
		testutil.FailErr(t, "open", err)
		defer db.Close()
		c, err := db.Conn(t.Context())
		testutil.FailErr(t, "conn", err)
		defer c.Close()
		_, err = c.ExecContext(t.Context(), create)
		testutil.FailErr(t, "apply ddl", err)
		testutil.FailErr(t, "apply changeset", c.Raw(func(raw any) error {
			return raw.(interface{ ApplyChangeset([]byte) error }).ApplyChangeset(changes.Changeset)
		}))
		if got := dump(t, path, true); got != staged {
			t.Fatalf("published mismatch\npublished:\n%s\nstaged:\n%s", got, staged)
		}
	})

	t.Run("insert_then_late_open_updates_and_closes_first", func(t *testing.T) {
		fx := newStageFixture(t)
		fx.command(stageSeed)
		base, err := os.ReadFile(fx.committed)
		testutil.FailErr(t, "read base", err)
		st := fx.stage(t.Context())
		a := fx.connect(t.Context(), st)
		mustRun(t, a, "INSERT INTO notes(k,v) VALUES(9,'from_a')")
		// B opens after A's insert, updates row 9, and closes before A.
		b := fx.connect(t.Context(), st)
		mustRun(t, b, "UPDATE notes SET v='from_b' WHERE k=9")
		closeReader(t, b)
		closeReader(t, a)
		staged := dump(t, st.path, true)
		changes, err := st.Changes()
		testutil.FailErr(t, "changes", err)
		testutil.FailErr(t, "discard", st.Close())
		if changes.SchemaChanged || len(changes.Changeset) == 0 {
			t.Fatalf("unexpected changes flags: %+v", changes)
		}
		path := filepath.Join(t.TempDir(), "published.sqlite")
		testutil.FailErr(t, "write base", os.WriteFile(path, base, 0o600))
		db, err := sql.Open("sqlite", path)
		testutil.FailErr(t, "open", err)
		defer db.Close()
		c, err := db.Conn(t.Context())
		testutil.FailErr(t, "conn", err)
		defer c.Close()
		testutil.FailErr(t, "apply changeset", c.Raw(func(raw any) error {
			return raw.(interface{ ApplyChangeset([]byte) error }).ApplyChangeset(changes.Changeset)
		}))
		if got := dump(t, path, true); got != staged {
			t.Fatalf("commit order mismatch\npublished:\n%s\nstaged:\n%s", got, staged)
		}
	})

	t.Run("post_commit_capture_failure_invalidates_stage", func(t *testing.T) {
		fx := newStageFixture(t)
		fx.command(stageSeed)
		st := fx.stage(t.Context())
		a := fx.connect(t.Context(), st)
		mustRun(t, a, "INSERT INTO notes(k,v) VALUES(10,'first')")
		// Remove the staged file path before the next commit's capture records it.
		testutil.FailErr(t, "unlink staged image", os.Remove(st.path))
		c, err := a.Execute("INSERT INTO notes(k,v) VALUES(11,'second')", shell.Parameters{})
		if err == nil {
			_ = c.Close()
			t.Fatal("commit capture after unlinked staged image unexpectedly succeeded")
		}
		_ = a.Close()
		if _, err := st.Changes(); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("Changes() after post-commit capture failure = %v, want ErrUnavailable", err)
		}
		testutil.FailErr(t, "discard", st.Close())
	})
}

func closeReader(t *testing.T, r *shell.Reader) {
	t.Helper()
	if err := r.Close(); err != nil {
		t.Fatalf("close reader: %s", chain(err))
	}
}

// chain renders every cause, since shell errors print only their kind.
func chain(err error) string {
	if err == nil {
		return "<nil>"
	}
	var parts []string
	var walk func(error)
	walk = func(e error) {
		var joined interface{ Unwrap() []error }
		if errors.As(e, &joined) {
			for _, c := range joined.Unwrap() {
				walk(c)
			}
			return
		}
		for c := errors.Unwrap(e); c != nil; c = errors.Unwrap(e) {
			e = c
		}
		parts = append(parts, fmt.Sprintf("%T: %v", e, e))
	}
	walk(err)
	return strings.Join(parts, "; ")
}
