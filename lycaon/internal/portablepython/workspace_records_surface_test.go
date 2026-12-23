package portablepython_test

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil/recordcommitstest"
)

// recordsDatabase is a staged database beside a record database whose
// findings accept every kind of change.
type recordsDatabase struct {
	stagedDatabase
	bench *recordcommitstest.Bench
}

type recordsBroker struct {
	shell.Broker
	bench *recordcommitstest.Bench
}

func (b recordsBroker) Open(ctx context.Context, operand string, readonly bool) (*shell.Lease, error) {
	lease, err := b.Broker.Open(ctx, operand, readonly)
	if err == nil && lease.Records {
		lease.RecordReaders = b.bench.Readers()
	}
	return lease, err
}

func (b recordsBroker) Stage(ctx context.Context, operand string) (shell.Staging, error) {
	return b.Broker.(shell.Stager).Stage(ctx, operand)
}

func newRecordsDatabase(t *testing.T, seed string) recordsDatabase {
	t.Helper()
	s := recordsDatabase{newStagedDatabase(t, true, seed), recordcommitstest.New(t, "s")}
	d := &s.databases
	d.Order = append(d.Order, workspace.RecordsName)
	d.Roots[workspace.RecordsName] = filepath.Join(filepath.Dir(d.Roots[d.Order[0]]), workspace.RecordsName)
	d.Broker = recordsBroker{d.Broker, s.bench}
	d.OperationID, d.ToolCallID = "op", "call"
	findings := recordcommitstest.Specs()[string(recordrelations.SharedFindings)]
	findings.PermanentRows = false
	findings.Forms = append(slices.Clone(findings.Forms), recordrelations.WriteFormUpdate, recordrelations.WriteFormDelete)
	d.RecordRequests = &shell.RecordRequestHost{
		Store: s.bench.Store, SessionID: "s", Principal: "worker", IDMinter: s.bench.Mint,
		WritableRecords: map[string]recordrelations.WriteSpec{string(recordrelations.SharedFindings): findings},
	}
	return s
}

// The program reads saved findings only at the end, because a run that has read
// them may not write their text again. lastrowid is left out: a finding is
// identified by finding_id, and its rowid belongs to one connection.
const recordTransactionOracleProgram = `
import tempfile

INSERT = "INSERT INTO shared_findings(summary, body, ref) VALUES (?, ?, 'r')"

def run_modes(connect, committed):
    obs = {}
    for tag, kw in (
        ("legacy", {}),
        ("immediate", {"isolation_level": "immediate"}),
        ("iso_none", {"isolation_level": None}),
        ("ac_false", {"autocommit": False}),
        ("ac_true", {"autocommit": True}),
    ):
        db = connect(**kw)
        def note(step, *extra):
            committed()
            obs[f"{tag}:{step}"] = (db.in_transaction, *extra)
        def refused(step, sql, *args):
            try:
                db.execute(sql, *args)
                raise AssertionError(f"accepted {step}")
            except sqlite3.Error as exc:
                note(step, type(exc).__name__)

        note("connect")
        note("first insert", db.execute(INSERT, (f"{tag} undone", "b")).rowcount)
        db.rollback()
        note("rollback")
        db.execute(INSERT, (f"{tag} kept", "b"))
        note("insert after rollback")
        note("update", db.execute("UPDATE shared_findings SET body='b2' WHERE summary=?", (f"{tag} kept",)).rowcount)
        db.execute(INSERT, (f"{tag} removed", "b"))
        note("second insert")
        note("delete", db.execute("DELETE FROM shared_findings WHERE summary=?", (f"{tag} removed",)).rowcount)
        db.commit()
        note("commit")
        note("update saved row", db.execute("UPDATE shared_findings SET body='b3' WHERE summary=?", (f"{tag} kept",)).rowcount)
        db.rollback()
        note("rollback update")
        refused("missing table", "INSERT INTO absent VALUES (1)")
        refused("missing column", "INSERT INTO shared_findings(nope) VALUES (1)")
        refused("syntax", "INSERT INTO shared_findings VALUES (")
        db.execute(INSERT, (f"{tag} after refusals", "b"))
        note("insert after refusals")
        db.commit()
        note("commit after refusals")
        refused("no summary", INSERT, (None, "b"))
        db.rollback()
        note("rollback after a failed row")
        with db:
            db.execute(INSERT, (f"{tag} with", "b"))
        note("with")
        try:
            with db:
                db.execute(INSERT, (f"{tag} with error", "b"))
                raise ValueError
        except ValueError:
            note("with error")
        def rows():
            yield (f"{tag} many", "b")
            raise RuntimeError
        try:
            db.executemany(INSERT, rows())
        except RuntimeError:
            note("executemany stopped")
        db.rollback()
        note("rollback executemany")
        db.executemany(INSERT, [(f"{tag} many two", "b")])
        note("executemany")
        db.commit()
        note("commit executemany")
        db.execute(INSERT, (f"{tag} open at close", "b"))
        note("open at close")
        db.close()
        committed()
    db = connect()
    obs["rows"] = db.execute("SELECT summary, body, ref FROM shared_findings ORDER BY summary").fetchall()
    db.close()
    return obs

oracle = os.path.join(tempfile.gettempdir(), "oracle_records.db")
setup = sqlite3.connect(oracle)
setup.execute("CREATE TABLE shared_findings(finding_id TEXT PRIMARY KEY, summary TEXT NOT NULL, body TEXT, ref TEXT NOT NULL)")
setup.close()
# The file header counts commits. Another connection could not read it while
# the first one writes.
def change_counter():
    with open(oracle, "rb") as f:
        f.seek(24)
        return f.read(4)
versions = [change_counter()]
def committed():
    versions.append(change_counter())
want = run_modes(lambda **kw: sqlite3.connect(oracle, **kw), committed)
got = run_modes(lambda **kw: sqlite3.connect(PATHS[1], **kw), lambda: None)
wrong = {key: (got[key], want[key]) for key in want if got[key] != want[key]}
assert not wrong, f"got, want: {wrong}"
print("\n".join(f"commit {b}" for a, b in zip(versions, versions[1:]) if a != b))
`

// A program sees the same transactions on the record database as on a file of
// its own, and the host receives one commit for each one that changed a row.
func TestGuestSurfaceRecordTransactionOracleParity(t *testing.T) {
	s := newRecordsDatabase(t, "CREATE TABLE seed(k INTEGER PRIMARY KEY)")
	resp := s.run(t, recordTransactionOracleProgram)
	if resp.ExitCode != 0 || !resp.CleanCompletion {
		t.Fatalf("exit=%d clean=%t stderr=%q stop=%+v", resp.ExitCode, resp.CleanCompletion, resp.Stderr, resp.Stop)
	}
	want := strings.Count(resp.Stdout, "commit ")
	if got := s.bench.Records("op"); want == 0 || got != want {
		t.Fatalf("the host received %d commits, want %d", got, want)
	}
	if left := s.bench.Unsettled(); len(left) != 0 {
		t.Fatalf("unsettled commits %v", left)
	}
}

// Connections to the record database and to a saved database commit and roll
// back on their own, in either order.
func TestGuestSurfaceRecordAndDatabaseTransactionsAreIndependent(t *testing.T) {
	for _, tc := range []struct {
		name, ends      string
		notes, findings bool
	}{
		{"only the database commits", "notes.commit(); findings.rollback()", true, false},
		{"only the records commit", "findings.commit(); notes.rollback()", false, true},
		{"both commit", "findings.commit(); notes.commit()", true, true},
		{"neither commits", "notes.rollback(); findings.rollback()", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newRecordsDatabase(t, "CREATE TABLE notes(k INTEGER PRIMARY KEY)")
			before := imageDigest(t, s.committed)
			resp := s.run(t, `
notes, findings = sqlite3.connect(PATHS[0]), sqlite3.connect(PATHS[1])
notes.execute("INSERT INTO notes VALUES(1)")
assert (notes.in_transaction, findings.in_transaction) == (True, False)
findings.execute("INSERT INTO shared_findings(summary, ref) VALUES('kept', 'r')")
assert (notes.in_transaction, findings.in_transaction) == (True, True)
`+tc.ends+`
assert (notes.in_transaction, findings.in_transaction) == (False, False)
`)
			if resp.ExitCode != 0 || !resp.CleanCompletion {
				t.Fatalf("exit=%d clean=%t stderr=%q stop=%+v", resp.ExitCode, resp.CleanCompletion, resp.Stderr, resp.Stop)
			}
			if published := resp.Databases != nil && resp.Databases.Roots == 1 && resp.Databases.Outcome == portablepython.DatabasePublished; published != tc.notes || (imageDigest(t, s.committed) != before) != tc.notes {
				t.Fatalf("published=%t, want %t: %+v", published, tc.notes, resp.Databases)
			}
			if applied := len(s.bench.Effects(recordcommitstest.Findings, "op")) == 1; applied != tc.findings || s.bench.Records("op") == 1 != tc.findings {
				t.Fatalf("applied=%t, want %t", applied, tc.findings)
			}
		})
	}
}

// A saved database is published only when the program ends, so a commit that
// also reached the records could not hold for both. Such a write is refused and
// the database's own transaction is unharmed.
func TestGuestSurfaceDatabaseConnectionCannotWriteRecords(t *testing.T) {
	s := newRecordsDatabase(t, "CREATE TABLE notes(k INTEGER PRIMARY KEY)")
	resp := s.run(t, `
db = sqlite3.connect(PATHS[0])
db.execute("ATTACH ? AS records", (PATHS[1],))
db.execute("INSERT INTO notes VALUES(1)")
try:
    db.execute("INSERT INTO records.shared_findings(summary, ref) VALUES('through', 'r')")
    raise AssertionError("a saved database wrote records")
except sqlite3.DatabaseError:
    pass
assert db.in_transaction
db.commit()
`)
	if resp.ExitCode != 0 || resp.Databases == nil || resp.Databases.Outcome != portablepython.DatabasePublished {
		t.Fatalf("exit=%d databases=%+v stderr=%q", resp.ExitCode, resp.Databases, resp.Stderr)
	}
	if got := s.bench.Records("op"); got != 0 {
		t.Fatalf("the host received %d commits", got)
	}
}

// What became of the record commits is part of the settlement, also when the
// program fails and when a change that waited for its end is refused.
func TestGuestSurfaceReportsRecordCommits(t *testing.T) {
	const (
		finding  = `records.execute("INSERT INTO shared_findings(summary, ref) VALUES('kept', 'r')"); records.commit()`
		resource = `records.execute("INSERT INTO host_resources(name) VALUES('later')"); records.commit()`
		note     = `notes.execute("INSERT INTO notes VALUES(1)"); notes.commit()`
		stop     = `raise SystemExit(3)`
	)
	for _, tc := range []struct {
		name, code string
		refuseEnd  bool
		outcome    portablepython.DatabaseOutcome
		saved      int
	}{
		{"the program fails after a record commit", finding + "\n" + stop, false, portablepython.DatabasePublished, 1},
		{"the program fails with a staged commit too", finding + "\n" + note + "\n" + stop, false, portablepython.DatabaseDiscarded, 1},
		{"a waiting change is applied", resource, false, portablepython.DatabasePublished, 1},
		{"a waiting change is refused", resource, true, portablepython.DatabaseRefused, 0},
		{"a waiting change is refused after another commit", finding + "\n" + resource, true, portablepython.DatabasePartialSettlement, 1},
		{"a waiting change is refused beside a published root", note + "\n" + resource, true, portablepython.DatabasePartialSettlement, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newRecordsDatabase(t, "CREATE TABLE notes(k INTEGER PRIMARY KEY)")
			resources := string(recordrelations.HostResources)
			s.databases.RecordRequests.WritableRecords[resources] = recordcommitstest.Specs()[resources]
			ending := false
			s.bench.Refuse = func(service string, requests []recordrelations.WriteRequest) error {
				if service != recordcommitstest.Resources || !tc.refuseEnd {
					return nil
				}
				if !ending {
					ending = true
					return nil
				}
				return &recordrelations.RequestInvalidError{Table: resources, Reason: "gone"}
			}
			resp := s.run(t, "notes, records = sqlite3.connect(PATHS[0]), sqlite3.connect(PATHS[1])\n"+tc.code)
			if d := resp.Databases; d == nil || d.Outcome != tc.outcome || d.RecordCommits != tc.saved || (d.Reason != "") != tc.refuseEnd {
				t.Fatalf("settlement = %+v, want %s with %d record commits; stderr=%q diagnostics=%v", d, tc.outcome, tc.saved, resp.Stderr, resp.RuntimeDiagnostics)
			}
		})
	}
}
