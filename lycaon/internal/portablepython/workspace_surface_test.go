package portablepython_test

import (
	"context"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/recordcommitstest"
)

func (s stagedDatabase) runWithContext(t *testing.T, ctx context.Context, code string) *portablepython.ToolResponse {
	t.Helper()
	svc := newRealPortablePythonService(t)
	if !svc.WorkspaceAvailable() {
		t.Fatal("missing verified importer")
	}
	name := s.databases.Order[0]
	resp, err := svc.ExecuteTool(ctx, portablepython.ToolRequest{
		RawArgs:  map[string]any{"code": "import os, sqlite3\nPATH = os.environ['db'] + '/" + name + "'\n" + code},
		ReadOnly: true, CallID: "staged-surface", Actor: "coordinator", View: "primary", Surface: "agent",
		Roots: []pythondocuments.HostRootConfig{{ID: "visible", Dir: t.TempDir()}},
		Databases: portablepython.DatabaseAccess{Open: func(context.Context, string) (portablepython.Databases, error) {
			return s.databases, nil
		}},
	})
	testutil.FailErr(t, "execute", err)
	return resp
}

// Exit with an open transaction never commits, whichever database it is on:
// nothing is applied and the settlement reports the discarded statements.
// Control: committing before exit applies the row and discards nothing.
func TestGuestSurfaceExitWithOpenTransaction(t *testing.T) {
	const seed = "CREATE TABLE notes(k INTEGER PRIMARY KEY, v TEXT); INSERT INTO notes VALUES(1,'a')"
	for _, tc := range []struct {
		name, insert, count string
		target              string
		published           int
	}{
		{"workspace", "INSERT INTO notes VALUES(2, 'open')", "SELECT count(*) FROM notes WHERE k=2", "PATHS[0]", 1},
		{"records", "INSERT INTO shared_findings(summary, ref) VALUES('open', 'r')", "SELECT count(*) FROM shared_findings", "PATHS[1]", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, commit := range []bool{false, true} {
				s := newRecordsDatabase(t, seed)
				before := imageDigest(t, s.committed)
				code := "db = sqlite3.connect(" + tc.target + ")\ndb.execute(\"" + tc.insert + "\")\nassert db.in_transaction is True\nassert db.execute(\"" + tc.count + "\").fetchone() == (1,)\n"
				if commit {
					code += "db.commit()\n"
				}
				resp := s.run(t, code)
				if resp.ExitCode != 0 || !resp.CleanCompletion {
					t.Fatalf("commit=%t: exit=%d clean=%t stderr=%q stop=%+v", commit, resp.ExitCode, resp.CleanCompletion, resp.Stderr, resp.Stop)
				}
				applied := len(s.bench.Effects(recordcommitstest.Findings, ""))
				if imageDigest(t, s.committed) != before {
					applied++
				}
				want := 0
				if commit {
					want = 1
				}
				if applied != want {
					t.Fatalf("commit=%t applied %d changes, want %d", commit, applied, want)
				}
				switch d := resp.Databases; {
				case !commit && (d == nil || d.Outcome != portablepython.DatabaseDiscarded || d.Roots != 0 || d.DiscardedStatements != 1):
					t.Fatalf("open transaction settlement = %+v, want one discarded statement", d)
				case commit && (d == nil || d.Outcome != portablepython.DatabasePublished || d.Roots != tc.published || d.RecordCommits != 1-tc.published || d.DiscardedStatements != 0):
					t.Fatalf("commit settlement = %+v, want one saved change", d)
				}
				if left, err := os.ReadDir(filepath.Join(s.private, "staged")); err != nil && !os.IsNotExist(err) || len(left) != 0 {
					t.Fatalf("staged images remain: %v %v", left, err)
				}
			}
		})
	}
}

const guestSurfaceOracleProgram = `
import tempfile

def run_surface(connect_fn):
    obs = {}

    # 1. commit, rollback, rowcount, lastrowid, caught exception ignored
    db = connect_fn()
    cur = db.cursor()
    obs["init"] = (cur.rowcount, cur.lastrowid, db.in_transaction, db.isolation_level, db.autocommit)

    cur.execute("INSERT INTO items(name, qty) VALUES (?, ?)", ("alpha", 1))
    obs["ins1"] = (cur.rowcount, cur.lastrowid, db.in_transaction)
    db.rollback()
    obs["after_rb"] = (db.in_transaction, db.execute("SELECT count(*) FROM items").fetchone()[0])

    cur = db.cursor()
    cur.execute("INSERT INTO items(name, qty) VALUES (?, ?), (?, ?)", ("a", 10, "b", 20))
    obs["ins2"] = (cur.rowcount, cur.lastrowid, db.in_transaction)
    try:
        cur.execute("INSERT INTO items(name, qty) VALUES (?, ?)", ("a", 99))
        raise AssertionError("expected IntegrityError")
    except sqlite3.IntegrityError:
        obs["caught_tx"] = db.in_transaction
    cur.execute("UPDATE items SET qty = qty + 1 WHERE name IN (?, ?)", ("a", "b"))
    obs["upd"] = (cur.rowcount, cur.lastrowid)
    cur.execute("DELETE FROM items WHERE name = ?", ("b",))
    obs["del"] = (cur.rowcount, cur.lastrowid)
    cur.execute("SELECT name, qty FROM items ORDER BY id")
    obs["sel"] = (cur.rowcount, cur.lastrowid, cur.fetchall())
    db.commit()
    obs["after_commit"] = db.in_transaction
    for label, refused in (("missing", "INSERT INTO absent VALUES(1)"), ("syntax", "INSERT INTO items VALUES(")):
        try:
            db.execute(refused)
        except sqlite3.Error:
            pass
        obs["refused_" + label] = db.in_transaction

    # 2. Context manager: commit on success, rollback on exception, stays open.
    with db:
        db.execute("INSERT INTO items(name, qty) VALUES (?, ?)", ("ctx_ok", 5))
    obs["ctx_ok"] = (db.in_transaction, db.execute("SELECT count(*) FROM items WHERE name='ctx_ok'").fetchone()[0])
    try:
        with db:
            db.execute("INSERT INTO items(name, qty) VALUES (?, ?)", ("ctx_err", 6))
            raise ValueError("abort")
    except ValueError:
        pass
    obs["ctx_err"] = (db.in_transaction, db.execute("SELECT count(*) FROM items WHERE name='ctx_err'").fetchone()[0])

    # 3. Normal with-block exit with a still-live unread RETURNING cursor rolls
    # back in both legacy and autocommit=False modes; later commit cannot resurrect.
    for label, kw in (("legacy", {}), ("ac_false", {"autocommit": False})):
        wdb = connect_fn(**kw)
        live = None
        try:
            with wdb:
                wdb.execute("INSERT INTO items(name, qty) VALUES (?, ?)", (f"with_pre_{label}", 1))
                live = wdb.execute("INSERT INTO items(name, qty) VALUES (?, ?) RETURNING id", (f"with_live_{label}", 2))
            raise AssertionError("expected OperationalError on with-exit with live RETURNING")
        except sqlite3.OperationalError as exc:
            obs[f"with_live_{label}_before_op"] = (type(exc).__name__, wdb.in_transaction)
        live.close()
        wdb.commit()
        obs[f"with_live_{label}_after_commit"] = (
            wdb.in_transaction,
            wdb.execute("SELECT name FROM items WHERE name LIKE ? ORDER BY name", (f"with_%_{label}",)).fetchall(),
        )
        wdb.close()

    # 4. Still-live unread RETURNING at explicit commit vs abandoned (del) with
    # NO intervening statement, both unread and partly consumed.
    rcur_live = db.execute("INSERT INTO items(name, qty) VALUES (?, ?) RETURNING name, qty", ("ret_live", 70))
    obs["ret_live_before"] = (rcur_live.rowcount, db.in_transaction)
    try:
        db.commit()
        raise AssertionError("expected OperationalError on live unread RETURNING at commit")
    except sqlite3.OperationalError as exc:
        obs["ret_live_commit_err"] = (type(exc).__name__, db.in_transaction)
    obs["ret_live_fetch_after_err"] = (rcur_live.fetchall(), rcur_live.rowcount, rcur_live.lastrowid, db.in_transaction)
    db.commit()
    obs["ret_live_committed"] = (db.in_transaction, db.execute("SELECT name, qty FROM items WHERE name='ret_live'").fetchall())

    # Abandoned unread RETURNING: del with NO intervening statement before commit.
    ab_unread = db.execute("INSERT INTO items(name, qty) VALUES (?, ?) RETURNING id", ("ab_unread", 71))
    del ab_unread
    db.commit()
    obs["ab_unread_committed"] = (db.in_transaction, db.execute("SELECT name, qty FROM items WHERE name='ab_unread'").fetchall())

    # Abandoned partly consumed RETURNING: fetchone then del with NO intervening statement before commit.
    ab_part = db.execute("INSERT INTO items(name, qty) VALUES ('ab_p1', 1), ('ab_p2', 2) RETURNING name")
    obs["ab_part_first"] = ab_part.fetchone()
    del ab_part
    db.commit()
    obs["ab_part_committed"] = (db.in_transaction, db.execute("SELECT name FROM items WHERE name LIKE 'ab_p%' ORDER BY name").fetchall())

    # Exact final RETURNING row via fetchone and exact fetchmany(2), then commit with NO extra fetch.
    exact1 = db.execute("INSERT INTO items(name, qty) VALUES (?, ?) RETURNING name, qty", ("exact_one", 81))
    got1 = exact1.fetchone()
    obs["exact1_before_commit"] = (got1, exact1.rowcount, exact1.lastrowid, db.in_transaction)
    db.commit()
    obs["exact1_after_commit"] = (db.in_transaction, exact1.rowcount, exact1.lastrowid)

    exact2 = db.execute("INSERT INTO items(name, qty) VALUES ('exact_2a', 82), ('exact_2b', 83) RETURNING name")
    got2 = exact2.fetchmany(2)
    obs["exact2_before_commit"] = (got2, exact2.rowcount, exact2.lastrowid, db.in_transaction)
    db.commit()
    obs["exact2_after_commit"] = (db.in_transaction, exact2.rowcount, exact2.lastrowid)

    # 5. executemany: normal, empty, named, lazy generator failure, constraint before
    # later generator exception, and DDL/SELECT rejection.
    ecur = db.cursor()
    ecur.executemany("INSERT INTO items(name, qty) VALUES (?, ?)", [("m1", 1), ("m2", 2)])
    obs["emany"] = (ecur.rowcount, ecur.lastrowid, db.in_transaction)
    ecur.executemany("INSERT INTO items(name, qty) VALUES (:n, :q)", ({"n": "m3", "q": 3},))
    obs["emany_named"] = (ecur.rowcount, ecur.lastrowid)
    ecur.executemany("INSERT INTO items(name, qty) VALUES (?, ?)", [])
    obs["emany_empty"] = (ecur.rowcount, ecur.lastrowid)
    db.commit()

    # Generator yields valid prefix then raises while advancing.
    consumed_raise = []
    def gen_raise():
        consumed_raise.append("g1")
        yield ("gen_ok", 11)
        consumed_raise.append("boom")
        raise RuntimeError("iterator_failed")
    try:
        ecur.executemany("INSERT INTO items(name, qty) VALUES (?, ?)", gen_raise())
        raise AssertionError("expected RuntimeError")
    except RuntimeError as exc:
        obs["emany_gen_raise"] = (type(exc).__name__, list(consumed_raise), db.in_transaction)
    db.commit()
    obs["emany_gen_raise_committed"] = db.execute("SELECT name FROM items WHERE name='gen_ok'").fetchall()

    # Generator yields valid row, then constraint-failing row, then would raise on next().
    consumed_dup = []
    def gen_dup_then_raise():
        consumed_dup.append("d1")
        yield ("dup_prefix", 12)
        consumed_dup.append("d2")
        yield ("m1", 13)
        consumed_dup.append("d3_unreached")
        raise RuntimeError("must_not_mask_constraint")
    try:
        ecur.executemany("INSERT INTO items(name, qty) VALUES (?, ?)", gen_dup_then_raise())
        raise AssertionError("expected IntegrityError")
    except sqlite3.IntegrityError as exc:
        obs["emany_dup_before_raise"] = (type(exc).__name__, list(consumed_dup), db.in_transaction)
    db.commit()
    obs["emany_dup_prefix_committed"] = db.execute("SELECT name FROM items WHERE name='dup_prefix'").fetchall()

    try:
        ecur.executemany("SELECT 1", [])
        raise AssertionError("executemany accepted SELECT 1")
    except sqlite3.ProgrammingError as exc:
        obs["emany_bad_select"] = type(exc).__name__

    # 6. Bound values with semicolons stay single statements.
    semi = "x; DROP TABLE items; --"
    db.execute("INSERT INTO items(name, qty) VALUES (?, ?)", (semi, 42))
    db.executemany("INSERT INTO items(name, qty) VALUES (?, ?)", [(semi + "2", 43)])
    db.commit()

    # 7. close() with an open transaction rolls back.
    db.execute("INSERT INTO items(name, qty) VALUES (?, ?)", ("uncommitted_close", 0))
    assert db.in_transaction is True
    db.close()

    # 8. isolation_level variants and autocommit=True / autocommit=False.
    db2 = connect_fn(isolation_level="immediate")
    obs["iso_imm"] = db2.isolation_level
    db2.execute("INSERT INTO items(name, qty) VALUES (?, ?)", ("imm", 1))
    obs["iso_imm_tx"] = db2.in_transaction
    db2.isolation_level = None
    obs["iso_none_after"] = (db2.in_transaction, db2.isolation_level)
    db2.execute("INSERT INTO items(name, qty) VALUES (?, ?)", ("auto_legacy", 2))
    obs["iso_none_tx"] = db2.in_transaction
    db2.close()

    db3 = connect_fn(autocommit=True)
    obs["ac_true_init"] = (db3.autocommit, db3.in_transaction)
    db3.execute("INSERT INTO items(name, qty) VALUES (?, ?)", ("ac_true_row", 3))
    obs["ac_true_after"] = db3.in_transaction
    db3.execute("BEGIN")
    db3.execute("INSERT INTO items(name, qty) VALUES (?, ?)", ("ac_true_manual", 4))
    db3.commit()
    obs["ac_true_noop_commit"] = db3.in_transaction
    db3.execute("COMMIT")
    db3.close()

    db4 = connect_fn(autocommit=False)
    obs["ac_false_init"] = (db4.autocommit, db4.in_transaction)
    db4.execute("INSERT INTO items(name, qty) VALUES (?, ?)", ("ac_false_commit", 5))
    db4.commit()
    obs["ac_false_after_commit"] = db4.in_transaction
    db4.execute("INSERT INTO items(name, qty) VALUES (?, ?)", ("ac_false_rb", 6))
    db4.rollback()
    obs["ac_false_after_rb"] = db4.in_transaction
    db4.execute("INSERT INTO items(name, qty) VALUES (?, ?)", ("ac_false_toggle", 7))
    db4.autocommit = True
    obs["ac_false_to_true"] = db4.in_transaction
    db4.close()

    # 9. Savepoints: nested, rolled back, released, and opening a transaction.
    sdb = connect_fn(isolation_level=None)
    names = lambda: [r[0] for r in sdb.execute("SELECT name FROM items WHERE name LIKE 'sp_%' ORDER BY id")]
    sdb.execute("SAVEPOINT outer_sp")
    obs["sp_open"] = sdb.in_transaction
    sdb.execute("INSERT INTO items(name, qty) VALUES ('sp_a', 1)")
    sdb.execute("SAVEPOINT inner_sp")
    sdb.execute("INSERT INTO items(name, qty) VALUES ('sp_b', 2)")
    sdb.execute("UPDATE items SET qty = 9 WHERE name = 'sp_a'")
    sdb.execute("ROLLBACK TO inner_sp")
    obs["sp_inner_undone"] = (sdb.in_transaction, names(), sdb.execute("SELECT qty FROM items WHERE name='sp_a'").fetchone())
    sdb.execute("INSERT INTO items(name, qty) VALUES ('sp_c', 3)")
    sdb.execute("RELEASE inner_sp")
    obs["sp_inner_released"] = (sdb.in_transaction, names())
    sdb.execute("RELEASE outer_sp")
    obs["sp_outer_released"] = (sdb.in_transaction, names())
    sdb.execute("BEGIN")
    sdb.execute("INSERT INTO items(name, qty) VALUES ('sp_d', 4)")
    sdb.execute("SAVEPOINT late_sp")
    sdb.execute("INSERT INTO items(name, qty) VALUES ('sp_e', 5)")
    sdb.execute("ROLLBACK TO late_sp")
    sdb.execute("COMMIT")
    obs["sp_commit_keeps_outer"] = (sdb.in_transaction, names())
    sdb.execute("SAVEPOINT lost_sp")
    sdb.execute("INSERT INTO items(name, qty) VALUES ('sp_f', 6)")
    sdb.execute("ROLLBACK")
    obs["sp_full_rollback"] = (sdb.in_transaction, names())
    try:
        sdb.execute("ROLLBACK TO absent_sp")
        raise AssertionError("rolled back to a savepoint that does not exist")
    except sqlite3.OperationalError as exc:
        obs["sp_absent"] = (type(exc).__name__, sdb.in_transaction)
    sdb.close()

    final = connect_fn()
    obs["final_rows"] = final.execute("SELECT name, qty FROM items ORDER BY id").fetchall()
    final.close()
    return obs

oracle_path = os.path.join(tempfile.gettempdir(), "oracle_surface.db")
oc = sqlite3.connect(oracle_path)
oc.execute("CREATE TABLE items(id INTEGER PRIMARY KEY, name TEXT UNIQUE, qty INTEGER)")
oc.commit()
oc.close()

want = run_surface(lambda **kw: sqlite3.connect(oracle_path, **kw))
got = run_surface(lambda **kw: sqlite3.connect(PATH, **kw))
for key in want:
    assert got[key] == want[key], f"mismatch on {key}: got={got[key]!r} want={want[key]!r}"

# Managed executemany enforces actual DML and refuses writable DDL (empty or non-empty).
mdb = sqlite3.connect(PATH)
for bad_sql, seq in (
    ("CREATE TABLE emany_ddl_empty(x)", []),
    ("CREATE TABLE emany_ddl_one(x)", [()]),
    ("DROP TABLE items", []),
):
    try:
        mdb.executemany(bad_sql, seq)
        raise AssertionError(f"managed executemany accepted {bad_sql}")
    except sqlite3.ProgrammingError:
        pass
assert mdb.execute("SELECT name FROM sqlite_master WHERE type='table' AND name LIKE 'emany_ddl_%'").fetchall() == []
assert mdb.execute("SELECT count(*) FROM items").fetchone()[0] == len(want["final_rows"])
mdb.close()
`

// Every transaction surface operation leaves the exact same observables and
// persisted state on a managed connection as on the shipped CPython oracle.
func TestGuestSurfaceTransactionOracleParity(t *testing.T) {
	seed := "CREATE TABLE items(id INTEGER PRIMARY KEY, name TEXT UNIQUE, qty INTEGER)"
	s := newStagedDatabase(t, true, seed)
	before := imageDigest(t, s.committed)

	resp := s.run(t, guestSurfaceOracleProgram)
	if resp.ExitCode != 0 {
		t.Fatalf("oracle parity failed: exit=%d stderr=%q stop=%+v", resp.ExitCode, resp.Stderr, resp.Stop)
	}
	if resp.Databases == nil || resp.Databases.Outcome != portablepython.DatabasePublished || resp.Databases.Roots != 1 {
		t.Fatalf("databases = %+v, want published roots=1", resp.Databases)
	}
	if resp.Workspace.Statements == 0 || resp.Workspace.Rows == 0 {
		t.Fatalf("workspace usage = %+v, want nonzero statements and rows", resp.Workspace)
	}
	if imageDigest(t, s.committed) == before {
		t.Fatal("published program left the saved database unchanged")
	}
}

const guestSurfaceImplicitTxAndModeSwitchOracleProgram = `
import tempfile

def run_implicit_and_mode_switch(connect_fn):
    obs = {}

    # 1. executemany implicit BEGIN & reused-cursor rowcount across all modes.
    for tag, kw in (
        ("legacy", {}),
        ("iso_none", {"isolation_level": None}),
        ("ac_false", {"autocommit": False}),
        ("ac_true", {"autocommit": True}),
    ):
        mc = connect_fn(**kw)
        rc = mc.cursor()
        rc.execute("INSERT INTO items(name, qty) VALUES (?, ?)", (f"em_seed_empty_{tag}", 1))
        if tag != "ac_true":
            mc.commit()
        before_e = mc.in_transaction
        rc_before_e = rc.rowcount
        rc.executemany("INSERT INTO items(name, qty) VALUES (?, ?)", [])
        obs[f"emany_empty_mode_{tag}"] = (before_e, mc.in_transaction, rc_before_e, rc.rowcount)
        if tag == "legacy" and mc.in_transaction:
            mc.rollback()

        rc.execute("INSERT INTO items(name, qty) VALUES (?, ?)", (f"em_seed_r0_{tag}", 2))
        if tag != "ac_true":
            mc.commit()
        before_r0 = mc.in_transaction
        rc_before_r0 = rc.rowcount
        seen_r0 = []
        def gen_r0():
            seen_r0.append(mc.in_transaction)
            raise RuntimeError("boom_before_yield")
            yield (f"em_never_{tag}", 99)
        try:
            rc.executemany("INSERT INTO items(name, qty) VALUES (?, ?)", gen_r0())
            raise AssertionError("expected RuntimeError")
        except RuntimeError as exc:
            obs[f"emany_r0_mode_{tag}"] = (before_r0, list(seen_r0), mc.in_transaction, type(exc).__name__, rc_before_r0, rc.rowcount)
        if tag == "legacy" and mc.in_transaction:
            mc.rollback()

        rc.execute("INSERT INTO items(name, qty) VALUES (?, ?)", (f"em_seed_r1_{tag}", 3))
        if tag != "ac_true":
            mc.commit()
        before_r1 = mc.in_transaction
        rc_before_r1 = rc.rowcount
        seen_r1 = []
        def gen_r1():
            seen_r1.append(mc.in_transaction)
            yield (f"em_ok1_{tag}", 10)
            seen_r1.append(mc.in_transaction)
            raise RuntimeError("boom_after_1")
        try:
            rc.executemany("INSERT INTO items(name, qty) VALUES (?, ?)", gen_r1())
            raise AssertionError("expected RuntimeError")
        except RuntimeError as exc:
            obs[f"emany_r1_mode_{tag}"] = (before_r1, list(seen_r1), mc.in_transaction, type(exc).__name__, rc_before_r1, rc.rowcount)
        if tag == "legacy" and mc.in_transaction:
            mc.rollback()

        rc.execute("INSERT INTO items(name, qty) VALUES (?, ?)", (f"em_seed_dup_{tag}", 4))
        if tag != "ac_true":
            mc.commit()
        rc_before_dup = rc.rowcount
        try:
            rc.executemany("INSERT INTO items(name, qty) VALUES (?, ?)", [(f"em_dup_{tag}", 20), (f"em_dup_{tag}", 21)])
            raise AssertionError("expected IntegrityError")
        except sqlite3.IntegrityError as exc:
            obs[f"emany_dup_mode_{tag}"] = (mc.in_transaction, type(exc).__name__, rc_before_dup, rc.rowcount)
        if tag != "ac_true" and mc.in_transaction:
            mc.rollback()

        rc.execute("INSERT INTO items(name, qty) VALUES (?, ?)", (f"em_seed_bad_{tag}", 5))
        if tag != "ac_true":
            mc.commit()
        rc_before_bad = rc.rowcount
        try:
            rc.executemany("INSERT INTO nonexistent_tbl VALUES (?, ?)", [("x", 1)])
            raise AssertionError("expected OperationalError")
        except sqlite3.OperationalError as exc:
            obs[f"emany_bad_mode_{tag}"] = (mc.in_transaction, type(exc).__name__, rc_before_bad, rc.rowcount)
        mc.close()

    # 2. autocommit=True and isolation_level=None must not retire a live unread
    # RETURNING cursor or silently publish uncommitted rows.
    for tag, kw in (("legacy", {}), ("ac_false", {"autocommit": False})):
        acdb = connect_fn(**kw)
        acdb.execute("INSERT INTO items(name, qty) VALUES (?, ?)", (f"ac_live_prev_{tag}", 90))
        acur = acdb.execute(
            "INSERT INTO items(name, qty) VALUES (?, ?) RETURNING name, qty",
            (f"ac_live_ret_{tag}", 91),
        )
        try:
            acdb.autocommit = True
            raise AssertionError("expected OperationalError on autocommit=True with live RETURNING cursor")
        except sqlite3.OperationalError as exc:
            obs[f"ac_live_exc_{tag}"] = (type(exc).__name__, acdb.autocommit, acdb.in_transaction)
        obs[f"ac_live_cursor_{tag}"] = (acur.fetchall(), acur.rowcount, acdb.in_transaction)
        acdb.rollback()
        obs[f"ac_live_after_rb_{tag}"] = acdb.in_transaction
        acdb.close()

    isodb = connect_fn()
    isodb.execute("INSERT INTO items(name, qty) VALUES (?, ?)", ("iso_live_prev", 92))
    isocur = isodb.execute(
        "INSERT INTO items(name, qty) VALUES (?, ?) RETURNING name, qty",
        ("iso_live_ret", 93),
    )
    try:
        isodb.isolation_level = None
        raise AssertionError("expected OperationalError on isolation_level=None with live RETURNING cursor")
    except sqlite3.OperationalError as exc:
        obs["iso_live_exc"] = (type(exc).__name__, isodb.isolation_level, isodb.in_transaction)
    obs["iso_live_cursor"] = (isocur.fetchall(), isocur.rowcount, isodb.in_transaction)
    isodb.rollback()
    obs["iso_live_after_rb"] = isodb.in_transaction
    isodb.close()

    # 9. Savepoints: nested, rolled back, released, and opening a transaction.
    sdb = connect_fn(isolation_level=None)
    names = lambda: [r[0] for r in sdb.execute("SELECT name FROM items WHERE name LIKE 'sp_%' ORDER BY id")]
    sdb.execute("SAVEPOINT outer_sp")
    obs["sp_open"] = sdb.in_transaction
    sdb.execute("INSERT INTO items(name, qty) VALUES ('sp_a', 1)")
    sdb.execute("SAVEPOINT inner_sp")
    sdb.execute("INSERT INTO items(name, qty) VALUES ('sp_b', 2)")
    sdb.execute("UPDATE items SET qty = 9 WHERE name = 'sp_a'")
    sdb.execute("ROLLBACK TO inner_sp")
    obs["sp_inner_undone"] = (sdb.in_transaction, names(), sdb.execute("SELECT qty FROM items WHERE name='sp_a'").fetchone())
    sdb.execute("INSERT INTO items(name, qty) VALUES ('sp_c', 3)")
    sdb.execute("RELEASE inner_sp")
    obs["sp_inner_released"] = (sdb.in_transaction, names())
    sdb.execute("RELEASE outer_sp")
    obs["sp_outer_released"] = (sdb.in_transaction, names())
    sdb.execute("BEGIN")
    sdb.execute("INSERT INTO items(name, qty) VALUES ('sp_d', 4)")
    sdb.execute("SAVEPOINT late_sp")
    sdb.execute("INSERT INTO items(name, qty) VALUES ('sp_e', 5)")
    sdb.execute("ROLLBACK TO late_sp")
    sdb.execute("COMMIT")
    obs["sp_commit_keeps_outer"] = (sdb.in_transaction, names())
    sdb.execute("SAVEPOINT lost_sp")
    sdb.execute("INSERT INTO items(name, qty) VALUES ('sp_f', 6)")
    sdb.execute("ROLLBACK")
    obs["sp_full_rollback"] = (sdb.in_transaction, names())
    try:
        sdb.execute("ROLLBACK TO absent_sp")
        raise AssertionError("rolled back to a savepoint that does not exist")
    except sqlite3.OperationalError as exc:
        obs["sp_absent"] = (type(exc).__name__, sdb.in_transaction)
    sdb.close()

    final = connect_fn()
    obs["final_rows"] = final.execute("SELECT name, qty FROM items ORDER BY id").fetchall()
    final.close()
    return obs

oracle_path = os.path.join(tempfile.gettempdir(), "oracle_implicit_mode.db")
oc = sqlite3.connect(oracle_path)
oc.execute("CREATE TABLE items(id INTEGER PRIMARY KEY, name TEXT UNIQUE, qty INTEGER)")
oc.commit()
oc.close()

want = run_implicit_and_mode_switch(lambda **kw: sqlite3.connect(oracle_path, **kw))
got = run_implicit_and_mode_switch(lambda **kw: sqlite3.connect(PATH, **kw))
for key in want:
    assert got[key] == want[key], f"mismatch on {key}: got={got[key]!r} want={want[key]!r}"
`

func TestGuestSurfaceImplicitTransactionAndModeSwitchOracleParity(t *testing.T) {
	seed := "CREATE TABLE items(id INTEGER PRIMARY KEY, name TEXT UNIQUE, qty INTEGER)"
	s := newStagedDatabase(t, true, seed)
	before := imageDigest(t, s.committed)

	resp := s.run(t, guestSurfaceImplicitTxAndModeSwitchOracleProgram)
	if resp.ExitCode != 0 {
		t.Fatalf("implicit/mode-switch oracle parity failed: exit=%d stderr=%q stop=%+v", resp.ExitCode, resp.Stderr, resp.Stop)
	}
	if resp.Databases == nil || resp.Databases.Outcome != portablepython.DatabasePublished || resp.Databases.Roots != 1 {
		t.Fatalf("databases = %+v, want published roots=1", resp.Databases)
	}
	if imageDigest(t, s.committed) == before {
		t.Fatal("published program left the saved database unchanged")
	}
}

type cancelAfterCommitStaging struct {
	shell.Staging
	leases           atomic.Int32
	hadStagedChanges atomic.Bool
	cancel           context.CancelFunc
}

func (c *cancelAfterCommitStaging) Lease(ctx context.Context) (*shell.Lease, error) {
	if c.leases.Add(1) == 2 {
		changes, err := c.Changes()
		if err == nil && !changes.Empty() {
			c.hadStagedChanges.Store(true)
		}
		c.cancel()
		return nil, context.Canceled
	}
	return c.Staging.Lease(ctx)
}

type cancelAfterCommitBroker struct {
	shell.Broker
	stager  shell.Stager
	cancel  context.CancelFunc
	staging *cancelAfterCommitStaging
}

func (b *cancelAfterCommitBroker) Stage(ctx context.Context, operand string) (shell.Staging, error) {
	st, err := b.stager.Stage(ctx, operand)
	if err != nil {
		return nil, err
	}
	b.staging = &cancelAfterCommitStaging{Staging: st, cancel: b.cancel}
	return b.staging, nil
}

// A program that commits to the staged namespace and is then canceled before
// settlement had actual staged writes before cancellation and reports its
// commits as staged and discarded (not published).
func TestGuestSurfaceCancelAfterCommitReportsDiscarded(t *testing.T) {
	seed := "CREATE TABLE notes(k INTEGER PRIMARY KEY, v TEXT)"
	s := newStagedDatabase(t, true, seed)
	before := imageDigest(t, s.committed)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stager, ok := s.databases.Broker.(shell.Stager)
	if !ok {
		t.Fatal("broker does not implement shell.Stager")
	}
	wrapper := &cancelAfterCommitBroker{Broker: s.databases.Broker, stager: stager, cancel: cancel}
	s.databases.Broker = wrapper

	resp := s.runWithContext(t, ctx, `
db = sqlite3.connect(PATH)
db.execute("INSERT INTO notes VALUES(1, 'staged')")
db.commit()
db.close()
# Second connect triggers cancellation after commit, before settlement.
sqlite3.connect(PATH)
`)
	if wrapper.staging == nil || !wrapper.staging.hadStagedChanges.Load() {
		t.Fatal("expected non-empty staged changeset before cancellation")
	}
	if resp.CleanCompletion || resp.Stop == nil || resp.Stop.Code != policycode.PythonCancelled {
		t.Fatalf("canceled program stop: clean=%t stop=%+v exit=%d stderr=%q", resp.CleanCompletion, resp.Stop, resp.ExitCode, resp.Stderr)
	}
	if resp.Databases == nil || resp.Databases.Outcome != portablepython.DatabaseDiscarded || resp.Databases.Roots != 1 {
		t.Fatalf("canceled after commit settlement = %+v, want outcome=discarded roots=1", resp.Databases)
	}
	if imageDigest(t, s.committed) != before {
		t.Fatal("canceled program modified committed image")
	}
	if left, err := os.ReadDir(filepath.Join(s.private, "staged")); err != nil || len(left) != 0 {
		t.Fatalf("staged images remain after cancel: %v %v", left, err)
	}
}

// A trap (os._exit or uncaught exception) during an open transaction rolls
// back the uncommitted statements and publishes nothing.
func TestGuestSurfaceTrapDuringTransaction(t *testing.T) {
	seed := "CREATE TABLE notes(k INTEGER PRIMARY KEY, v TEXT)"
	for _, tc := range []struct {
		name, suffix string
	}{
		{"exception", "raise RuntimeError('trap')"},
		{"os_exit", "os._exit(3)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newStagedDatabase(t, true, seed)
			before := imageDigest(t, s.committed)
			resp := s.run(t, `
db = sqlite3.connect(PATH)
db.execute("INSERT INTO notes VALUES(1, 'trapped')")
`+tc.suffix)
			if resp.CleanCompletion {
				t.Fatalf("trapped program reported clean completion")
			}
			if resp.Databases == nil || resp.Databases.Outcome != portablepython.DatabaseDiscarded || resp.Databases.Roots != 0 || resp.Databases.DiscardedStatements != 1 {
				t.Fatalf("trap settlement = %+v, want outcome=discarded roots=0 discarded_statements=1", resp.Databases)
			}
			if imageDigest(t, s.committed) != before {
				t.Fatal("trapped program modified committed image")
			}
		})
	}
}

// pandas.DataFrame.to_sql and read_sql_query work end-to-end on the shipped
// guest, including keyless tables recorded by rowid and reopened reads.
func TestGuestSurfacePandasToSQLAndReadSQL(t *testing.T) {
	seed := "CREATE TABLE seed(k INTEGER PRIMARY KEY)"
	s := newStagedDatabase(t, true, seed)
	before := imageDigest(t, s.committed)

	resp := s.run(t, `
import pandas as pd

df = pd.DataFrame({
    "id": [1, 2, 3],
    "label": ["alpha", "beta; DROP TABLE metrics", None],
    "score": [1.5, 2.25, 3.0],
    "active": [True, False, True],
})
db = sqlite3.connect(PATH)
written = df.to_sql("metrics", db, index=False)
assert written == 3, f"written={written}"
more = pd.DataFrame({"id": [4], "label": ["delta"], "score": [4.5], "active": [False]})
written2 = more.to_sql("metrics", db, index=False, if_exists="append")
assert written2 == 1, f"written2={written2}"

out = pd.read_sql_query("SELECT id, label, score, active FROM metrics ORDER BY id", db)
assert list(out["id"]) == [1, 2, 3, 4]
assert list(out["label"]) == ["alpha", "beta; DROP TABLE metrics", None, "delta"]
assert list(out["score"]) == [1.5, 2.25, 3.0, 4.5]
assert list(out["active"]) == [1, 0, 1, 0]
db.close()

reopened = sqlite3.connect(PATH)
out2 = pd.read_sql_query("SELECT count(*) AS n FROM metrics", reopened)
assert int(out2["n"].iloc[0]) == 4
reopened.close()
`)
	if resp.ExitCode != 0 {
		t.Fatalf("pandas to_sql failed: exit=%d stderr=%q stop=%+v", resp.ExitCode, resp.Stderr, resp.Stop)
	}
	if !resp.CleanCompletion || resp.Databases == nil || resp.Databases.Outcome != portablepython.DatabasePublished || resp.Databases.Roots != 1 {
		t.Fatalf("pandas settlement = clean=%t databases=%+v", resp.CleanCompletion, resp.Databases)
	}
	if imageDigest(t, s.committed) == before {
		t.Fatal("published program left the saved database unchanged")
	}
}

// Read-only refusal and quota exhaustion raise typed OperationalError
// subclasses carrying the host code; PartialResultError is unchanged;
// multi-statement SQL, dot commands, and raw bridge write/DDL frames are
// refused independently of Python without changing database state.
func TestGuestSurfaceTypedExceptionsAndBridgeValidation(t *testing.T) {
	// 1. Read-only refusal carries host_code == "read_only" and is an OperationalError.
	ro := newStagedDatabase(t, false, "CREATE TABLE notes(k INTEGER PRIMARY KEY, v TEXT); INSERT INTO notes VALUES(0, 'seed')")
	roResp := ro.run(t, `
import json
db = sqlite3.connect(PATH)
for op in (
    lambda: db.execute("INSERT INTO notes VALUES(1, 'no')"),
    lambda: db.executemany("INSERT INTO notes VALUES(?, ?)", [(1, "no")]),
):
    try:
        op()
        raise AssertionError("expected ReadOnlyError")
    except sqlite3.ReadOnlyError as e:
        assert isinstance(e, sqlite3.OperationalError)
        assert isinstance(e, sqlite3.DatabaseError)
        assert e.host_code == "read_only"

for bad_sql in ("SELECT 1; SELECT 2", ".tables", "INSERT INTO notes VALUES(1,'a'); INSERT INTO notes VALUES(2,'b')"):
    try:
        db.execute(bad_sql)
        raise AssertionError(bad_sql)
    except sqlite3.DatabaseError:
        pass

for frame, want_err in (
    ({"action": "execute", "connection": db._id, "sql": "INSERT INTO notes VALUES(1,'raw')", "begin": True}, "read_only"),
    ({"action": "executemany", "connection": db._id, "sql": "INSERT INTO notes VALUES(?,?)", "rows": [{"values": [{"t": "i", "v": "1"}, {"t": "s", "v": "raw"}]}]}, "read_only"),
    ({"action": "execute", "connection": db._id, "sql": "SELECT 1; SELECT 2"}, "unsupported"),
    ({"action": "execute", "connection": db._id, "sql": ".tables"}, "unsupported"),
    ({"action": "begin", "connection": db._id, "isolation": "BOGUS"}, "unsupported"),
):
    with open("/.pw_workspace/query", "r+b", buffering=0) as ch:
        ch.write(json.dumps(frame).encode())
        ch.seek(0)
        reply = json.loads(ch.read().decode())
        assert reply.get("error") == want_err, f"frame={frame} reply={reply} want={want_err}"
assert db.execute("SELECT k, v FROM notes").fetchall() == [(0, "seed")]
db.close()
`)
	if roResp.ExitCode != 0 || !roResp.CleanCompletion || roResp.Databases != nil {
		t.Fatalf("ro/bridge failed: exit=%d clean=%t databases=%+v stderr=%q stop=%+v", roResp.ExitCode, roResp.CleanCompletion, roResp.Databases, roResp.Stderr, roResp.Stop)
	}
	if roResp.Workspace.Refused < 10 {
		t.Fatalf("expected >=10 refused bridge requests, got %+v", roResp.Workspace)
	}

	// 2. Raw bridge executemany/many_open on a WRITABLE database rejects DDL
	// and non-DML (both empty and non-empty inputs) and leaves schema & rows unchanged.
	rw := newStagedDatabase(t, true, "CREATE TABLE notes(k INTEGER PRIMARY KEY, v TEXT); INSERT INTO notes VALUES(1, 'keep')")
	rwResp := rw.run(t, `
import json
db = sqlite3.connect(PATH)
for frame in (
    {"action": "executemany", "connection": db._id, "sql": "CREATE TABLE raw_ddl_empty(x)", "rows": []},
    {"action": "executemany", "connection": db._id, "sql": "CREATE TABLE raw_ddl_one(x)", "rows": [{"values": []}]},
    {"action": "executemany", "connection": db._id, "sql": "DROP TABLE notes", "rows": []},
    {"action": "executemany", "connection": db._id, "sql": "SELECT 1", "rows": []},
    {"action": "many_open", "connection": db._id, "sql": "CREATE TABLE raw_many_ddl(x)"},
):
    with open("/.pw_workspace/query", "r+b", buffering=0) as ch:
        ch.write(json.dumps(frame).encode())
        ch.seek(0)
        reply = json.loads(ch.read().decode())
        assert reply.get("error") == "unsupported", f"frame={frame} reply={reply}"
assert db.execute("SELECT name FROM sqlite_master WHERE type='table' AND name LIKE 'raw_%'").fetchall() == []
assert db.execute("SELECT k, v FROM notes").fetchall() == [(1, "keep")]
db.close()
`)
	if rwResp.ExitCode != 0 || !rwResp.CleanCompletion || rwResp.Databases != nil {
		t.Fatalf("raw writable DDL control failed: exit=%d clean=%t databases=%+v stderr=%q", rwResp.ExitCode, rwResp.CleanCompletion, rwResp.Databases, rwResp.Stderr)
	}
	if rwResp.Workspace.Refused != 5 {
		t.Fatalf("raw writable DDL refused=%d, want 5", rwResp.Workspace.Refused)
	}

	// 3. Quota exhaustion raises QuotaExceededError (OperationalError subclass) with host_code == "budget_exceeded".
	q := newStagedDatabase(t, true, "CREATE TABLE blobs(id INTEGER PRIMARY KEY, payload BLOB)")
	qResp := q.run(t, `
db = sqlite3.connect(PATH)
db.execute("INSERT INTO blobs VALUES(1, x'01')")
db.commit()
hit = False
try:
    db.execute("INSERT INTO blobs VALUES(2, zeroblob(100000000))")
except sqlite3.QuotaExceededError as e:
    assert isinstance(e, sqlite3.OperationalError)
    assert isinstance(e, sqlite3.DatabaseError)
    assert e.host_code == "budget_exceeded"
    hit = True
assert hit, "expected QuotaExceededError"
db.rollback()
assert db.execute("SELECT count(*) FROM blobs").fetchone() == (1,)
db.close()
`)
	if qResp.ExitCode != 0 || qResp.Databases == nil || qResp.Databases.Outcome != portablepython.DatabasePublished || qResp.Databases.Roots != 1 {
		t.Fatalf("quota test failed: exit=%d databases=%+v stderr=%q stop=%+v", qResp.ExitCode, qResp.Databases, qResp.Stderr, qResp.Stop)
	}
}
