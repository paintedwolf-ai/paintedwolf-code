package db

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workcount"
	"modernc.org/sqlite"
)

func TestWorkTallyCountsStatementsRowsAndPeaksOfItsContextOnly(t *testing.T) {
	database, err := openCounted("file:"+filepath.Join(t.TempDir(), "work.db"), nil)
	testutil.FailErr(t, "open counted store", err)
	defer func() { _ = database.Close() }()
	database.SetMaxOpenConns(1)
	ctx := t.Context()
	_, err = database.ExecContext(ctx, `PRAGMA foreign_keys = ON;
CREATE TABLE parent (id INTEGER PRIMARY KEY);
CREATE TABLE child (id INTEGER PRIMARY KEY, parent INTEGER REFERENCES parent(id) ON DELETE CASCADE);
CREATE TABLE audit (n INTEGER);
CREATE TRIGGER child_audit AFTER DELETE ON child BEGIN INSERT INTO audit VALUES (OLD.id); END;`)
	testutil.FailErr(t, "create schema", err)

	var seed WorkTally
	seeded := WithWorkTally(ctx, &seed)
	tx, err := database.BeginTx(seeded, nil)
	testutil.FailErr(t, "begin", err)
	for _, statement := range []string{
		`INSERT INTO parent (id) VALUES (1), (2)`,
		`INSERT INTO child (parent) VALUES (1), (1), (1), (2)`,
	} {
		_, err := tx.ExecContext(seeded, statement)
		testutil.FailErr(t, "seed", err)
	}
	testutil.FailErr(t, "commit", tx.Commit())
	if got := seed.Work(); got.Statements != 2 || got.Transactions != 1 || got.RowsChanged != 6 || got.PeakTransactionRowsChanged != 6 || got.PeakStatementRowsChanged != 4 {
		t.Fatalf("seed work = %+v", got)
	}

	var remove WorkTally
	removing := WithWorkTally(ctx, &remove)
	// One parent row cascades three child rows, each auditing one row.
	_, err = database.ExecContext(removing, `DELETE FROM parent WHERE id = 1`)
	testutil.FailErr(t, "delete parent", err)
	if audited := countAuditRows(t, removing, database); audited != 3 {
		t.Fatalf("audit rows = %d, want 3", audited)
	}
	got := remove.Work()
	if got.Statements != 2 || got.RowsChanged != 7 || got.PeakStatementRowsChanged != 7 || got.PeakTransactionRowsChanged != 7 || got.Transactions != 1 {
		t.Fatalf("delete work = %+v", got)
	}
	if got.RowsReturned != 3 || got.PeakStatementRowsReturned != 3 || got.PagesFetched <= 0 {
		t.Fatalf("read work = %+v", got)
	}
	if seed.Work().Statements != 2 {
		t.Fatalf("another context's statements reached the seed tally: %+v", seed.Work())
	}
	if process := ProcessWork(); process.Statements < 5 || process.RowsChanged < 13 {
		t.Fatalf("process work = %+v", process)
	}
}

// countAuditRows reads every audit row, so the read settles when it returns.
func countAuditRows(t *testing.T, ctx context.Context, database *sql.DB) int {
	t.Helper()
	rows, err := database.QueryContext(ctx, `SELECT n FROM audit`)
	testutil.FailErr(t, "read audit", err)
	defer func() { _ = rows.Close() }()
	audited := 0
	for rows.Next() {
		audited++
	}
	testutil.FailErr(t, "scan audit", rows.Err())
	return audited
}

func TestVacuumPassPagesNeverExceedsThePassLimit(t *testing.T) {
	for _, freelist := range []int64{256, 65_536, 1_000_000, 9_100_000} {
		pages := VacuumPassPages(freelist, 4096)
		if pages < vacuumSlicesPerPass || pages > VacuumPassPageLimit {
			t.Fatalf("VacuumPassPages(%d) = %d, outside %d..%d", freelist, pages, vacuumSlicesPerPass, VacuumPassPageLimit)
		}
	}
	if VacuumPassPages(1_000_000, 4096) > VacuumPassPages(100_000, 4096) {
		t.Fatal("a longer freelist gave a larger pass")
	}
	// A 4 KiB page's pointer map covers 819 pages, so a full pass spans at most four.
	if got := VacuumPassShrinkLimit(4096); got != VacuumPassPageLimit+4 {
		t.Fatalf("VacuumPassShrinkLimit(4096) = %d", got)
	}
}

// The observer sees each committed write transaction once, with the writes its
// cascades made, and nothing for a rollback or a read.
func TestCommitObserverSeesEachCommittedWriteTransaction(t *testing.T) {
	var seen [][]TableWrite
	database, err := openCounted("file:"+filepath.Join(t.TempDir(), "observed.db"), func(writes []TableWrite) {
		sorted := append([]TableWrite(nil), writes...)
		slices.SortFunc(sorted, func(a, b TableWrite) int { return strings.Compare(a.Table+a.Op, b.Table+b.Op) })
		seen = append(seen, sorted)
	})
	testutil.FailErr(t, "open observed store", err)
	defer func() { _ = database.Close() }()
	database.SetMaxOpenConns(1)
	ctx := t.Context()
	_, err = database.ExecContext(ctx, `PRAGMA foreign_keys = ON;
CREATE TABLE parent (id INTEGER PRIMARY KEY);
CREATE TABLE child (id INTEGER PRIMARY KEY, parent INTEGER REFERENCES parent(id) ON DELETE CASCADE);`)
	testutil.FailErr(t, "create schema", err)
	seen = nil

	_, err = database.ExecContext(ctx, `INSERT INTO parent (id) VALUES (1)`)
	testutil.FailErr(t, "insert parent", err)
	tx, err := database.BeginTx(ctx, nil)
	testutil.FailErr(t, "begin", err)
	_, err = tx.ExecContext(ctx, `INSERT INTO child (parent) VALUES (1)`)
	testutil.FailErr(t, "insert child", err)
	testutil.FailErr(t, "rollback", tx.Rollback())
	_, err = database.ExecContext(ctx, `INSERT INTO child (parent) VALUES (1)`)
	testutil.FailErr(t, "insert child", err)
	var n int
	testutil.FailErr(t, "read", database.QueryRowContext(ctx, `SELECT count(*) FROM child`).Scan(&n))
	_, err = database.ExecContext(ctx, `DELETE FROM parent WHERE id = 1`)
	testutil.FailErr(t, "delete parent", err)

	want := [][]TableWrite{
		{{Table: "parent", Op: "insert"}},
		{{Table: "child", Op: "insert"}},
		{{Table: "child", Op: "delete"}, {Table: "parent", Op: "delete"}},
	}
	if !reflect.DeepEqual(seen, want) {
		t.Fatalf("observed commits = %+v, want %+v", seen, want)
	}
}

// Every counted statement and commit advances the work sequence once, and a
// statement run under a periodic loop's context counts toward that loop.
func TestStoreWorkAdvancesSequenceAndCountsByLoop(t *testing.T) {
	database, err := openCounted("file:"+filepath.Join(t.TempDir(), "sequence.db"), nil)
	testutil.FailErr(t, "open counted store", err)
	defer func() { _ = database.Close() }()
	database.SetMaxOpenConns(1)
	_, err = database.ExecContext(t.Context(), `CREATE TABLE item (id INTEGER PRIMARY KEY)`)
	testutil.FailErr(t, "create table", err)
	loop := workcount.StartPeriodic("db_store_sequence_test", time.Minute)
	defer loop.Stop()
	ctx := loop.Context(t.Context())
	byLoop := workcount.Snapshot()["store_statements_by_loop"]["db_store_sequence_test"]
	before, work := workcount.Sequence(), ProcessWork()
	_, err = database.ExecContext(ctx, `INSERT INTO item (id) VALUES (1)`)
	testutil.FailErr(t, "insert", err)
	var n int
	testutil.FailErr(t, "read", database.QueryRowContext(ctx, `SELECT count(*) FROM item`).Scan(&n))
	after := ProcessWork()
	statements, commits := after.Statements-work.Statements, after.Transactions-work.Transactions
	if statements != 2 {
		t.Fatalf("an insert and a read counted %d statements", statements)
	}
	if got := workcount.Sequence() - before; got != statements+commits {
		t.Fatalf("%d statements and %d commits advanced the sequence by %d", statements, commits, got)
	}
	if got := workcount.Snapshot()["store_statements_by_loop"]["db_store_sequence_test"] - byLoop; got != 2 {
		t.Fatalf("two statements under the loop counted %d", got)
	}
}

// SQLite calls the authorizer while compiling a statement. Count the actual
// SELECT and UPDATE operations compiled, independently of the Go work tally.
func observePreparation(t *testing.T) (*sql.Conn, map[sqlite.AuthorizerActionCode]int) {
	t.Helper()
	database, err := openCounted(":memory:", nil)
	testutil.FailErr(t, "open statement store", err)
	conn, err := database.Conn(t.Context())
	testutil.FailErr(t, "reserve connection", err)
	t.Cleanup(func() {
		testutil.FailErr(t, "release connection", conn.Close())
		testutil.FailErr(t, "close store", database.Close())
	})
	_, err = conn.ExecContext(t.Context(), `CREATE TABLE sessions (id TEXT PRIMARY KEY, transcript_seq INTEGER);
INSERT INTO sessions VALUES ('a', 0), ('b', 0);
CREATE TABLE workflow_run_manifests (run_id TEXT PRIMARY KEY, manifest_yaml TEXT);
INSERT INTO workflow_run_manifests VALUES ('a', 'first'), ('b', 'second');`)
	testutil.FailErr(t, "create fixtures", err)
	counts := make(map[sqlite.AuthorizerActionCode]int)
	testutil.FailErr(t, "observe compilation", conn.Raw(func(raw any) error {
		inner := raw.(*workConn).inner.(*boundedSQLiteConn).sqliteConn
		return inner.(sqlite.AuthorizerRegisterer).RegisterAuthorizer(func(action sqlite.AuthorizerActionCode, _, _, _, _ string) sqlite.AuthorizerReturnCode {
			counts[action]++
			return sqlite.AuthorizerOK
		})
	}))
	return conn, counts
}

func TestStoreReusesGeneratedStatementsAcrossTransactions(t *testing.T) {
	conn, counts := observePreparation(t)
	var tally WorkTally
	ctx := WithWorkTally(t.Context(), &tally)
	q := New(conn)
	for _, pair := range []struct{ key, value string }{{"a", "first"}, {"b", "second"}, {"a", "first"}} {
		testutil.FailErr(t, "advance transcript", q.BumpSessionTranscriptSeq(ctx, pair.key))
		tx, err := conn.BeginTx(ctx, nil)
		testutil.FailErr(t, "begin update", err)
		testutil.FailErr(t, "temporary advance", q.WithTx(tx).BumpSessionTranscriptSeq(ctx, pair.key))
		testutil.FailErr(t, "rollback", tx.Rollback())
		got, err := q.GetRunManifest(ctx, pair.key)
		testutil.FailErr(t, "read manifest", err)
		if got != pair.value {
			t.Fatalf("manifest = %q, want %q", got, pair.value)
		}
	}
	if counts[sqlite.AuthUpdate] != 1 || counts[sqlite.AuthSelect] != 1 {
		t.Fatalf("expected one compile per statement, got %v", counts)
	}
	if w := tally.Work(); w.Statements != 9 || w.RowsReturned != 3 || w.RowsChanged != 6 {
		t.Fatalf("work across rollback and reuse = %+v", w)
	}
	for key, want := range map[string]int{"a": 2, "b": 1} {
		var got int
		testutil.FailErr(t, "read transcript", conn.QueryRowContext(ctx, "SELECT transcript_seq FROM sessions WHERE id = ?", key).Scan(&got))
		if got != want {
			t.Fatalf("transcript %s advanced to %d, want %d", key, got, want)
		}
	}
	if counts[sqlite.AuthSelect] != 3 {
		t.Fatalf("ad hoc reads compiled %d times, want 2", counts[sqlite.AuthSelect]-1)
	}
}

func TestStoreKeepsOpenCursorsIndependent(t *testing.T) {
	conn, counts := observePreparation(t)
	ctx := t.Context()
	rows, err := conn.QueryContext(ctx, getRunManifest, "a")
	testutil.FailErr(t, "open cursor", err)
	defer func() { _ = rows.Close() }()
	q := New(conn)
	readSecond := func() {
		t.Helper()
		got, err := q.GetRunManifest(ctx, "b")
		testutil.FailErr(t, "read second manifest", err)
		if got != "second" {
			t.Fatalf("second manifest = %q", got)
		}
	}
	readSecond()
	if !rows.Next() {
		t.Fatalf("missing first row, cursor error %v", rows.Err())
	}
	var first string
	testutil.FailErr(t, "scan first manifest", rows.Scan(&first))
	if first != "first" {
		t.Fatalf("first manifest = %q", first)
	}
	testutil.FailErr(t, "close cursor", rows.Close())
	readSecond()
	if counts[sqlite.AuthSelect] != 2 {
		t.Fatalf("compiled %d times, want one cached and one concurrent", counts[sqlite.AuthSelect])
	}
}

func TestStoreRecoversAfterStatementErrors(t *testing.T) {
	conn, _ := observePreparation(t)
	ctx := t.Context()
	q := New(conn)
	if _, err := q.GetRunManifest(ctx, "missing"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("empty read = %v", err)
	}
	var missing string
	if err := conn.QueryRowContext(ctx, getRunManifest).Scan(&missing); err == nil {
		t.Fatal("missing argument reused a previous value")
	}
	got, err := q.GetRunManifest(ctx, "a")
	testutil.FailErr(t, "read after bind error", err)
	if got != "first" {
		t.Fatalf("read after bind error = %q", got)
	}
}

func TestWorkTallyChargesInterleavedWriteOnceWithOpenCursor(t *testing.T) {
	conn, _ := observePreparation(t)
	var tally WorkTally
	ctx := WithWorkTally(t.Context(), &tally)

	rows, err := conn.QueryContext(ctx, getRunManifest, "a")
	testutil.FailErr(t, "open cursor", err)
	defer func() { _ = rows.Close() }()

	_, err = conn.ExecContext(ctx, bumpSessionTranscriptSeq, "a")
	testutil.FailErr(t, "interleaved update", err)

	if !rows.Next() {
		t.Fatalf("missing row, cursor err = %v", rows.Err())
	}
	var manifest string
	testutil.FailErr(t, "scan manifest", rows.Scan(&manifest))
	testutil.FailErr(t, "close cursor", rows.Close())

	if w := tally.Work(); w.RowsChanged != 1 {
		t.Fatalf("interleaved write charged %d rows, want 1 (work=%+v)", w.RowsChanged, w)
	}
}
