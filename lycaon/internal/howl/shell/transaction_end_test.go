package shell

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

const overflow = "abs(-9223372036854775807-1)"

func runOn(r *Reader, text string) error {
	c, err := r.Execute(text, Parameters{})
	if err != nil {
		return err
	}
	for {
		row, err := c.Next()
		if err != nil || row == nil {
			return err
		}
	}
}

// A statement that fails ends the transaction it opened. The connection stays
// usable, holds no lock and carries nothing into the next commit.
func TestFailedStatementEndsItsOwnTransaction(t *testing.T) {
	for name, text := range map[string]string{
		"read":            "SELECT " + overflow,
		"read of a table": "SELECT n," + overflow + " FROM saved",
		"schema listing":  "SELECT " + overflow + " FROM sqlite_schema",
		"temporary write": "INSERT INTO held SELECT " + overflow,
		"write":           "INSERT INTO saved VALUES(2),(1)",
		"reviewed write":  "DELETE FROM saved",
	} {
		t.Run(name, func(t *testing.T) {
			h := graphHost(t)
			invoke(t, h, "seed", 0, "", mainPath, "CREATE TABLE saved(n INTEGER PRIMARY KEY); INSERT INTO saved VALUES(1)")
			r := writableReader(t, h)
			testutil.FailErr(t, "temporary table", runOn(r, "CREATE TEMP TABLE held(n)"))
			if err := runOn(r, text); err == nil {
				t.Fatal("statement did not fail")
			}
			if !r.s.store.autocommit() || r.s.store.writer != nil || r.s.store.tx.dirty {
				t.Fatal("the failed statement left its transaction open")
			}
			invoke(t, h, "other", 0, "", mainPath, "BEGIN; INSERT INTO saved VALUES(3); ROLLBACK;")
			testutil.FailErr(t, "next write", runOn(r, "INSERT INTO saved VALUES(4)"))
			if n := len(r.s.result.Commits); n != 1 || r.s.result.Commits[0].Affected != 1 {
				t.Fatalf("commits %+v", r.s.result.Commits)
			}
			invoke(t, h, "check", 0, "1\n4\n", mainPath, "SELECT n FROM saved ORDER BY n")
		})
	}
}

// A transaction the caller opened stays the caller's, until SQLite ends it.
func TestFailedStatementKeepsTheCallersTransaction(t *testing.T) {
	for _, tc := range []struct {
		name, fail, saved string
		open              bool
		affected          int64
	}{
		{"kept", "INSERT INTO saved VALUES(1)", "1\n2\n5\n", true, 2},
		{"ended by SQLite", "INSERT OR ROLLBACK INTO saved VALUES(1)", "1\n5\n", false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := graphHost(t)
			invoke(t, h, "seed", 0, "", mainPath, "CREATE TABLE saved(n INTEGER PRIMARY KEY); INSERT INTO saved VALUES(1)")
			r := writableReader(t, h)
			for _, text := range []string{"BEGIN", "INSERT INTO saved VALUES(2)"} {
				testutil.FailErr(t, text, runOn(r, text))
			}
			if err := runOn(r, tc.fail); err == nil {
				t.Fatal("statement did not fail")
			}
			if open := !r.s.store.autocommit(); open != tc.open || r.s.store.tx.dirty != tc.open {
				t.Fatalf("transaction open=%t dirty=%t", open, r.s.store.tx.dirty)
			}
			testutil.FailErr(t, "next write", runOn(r, "INSERT INTO saved VALUES(5)"))
			if tc.open {
				testutil.FailErr(t, "commit", runOn(r, "COMMIT"))
			}
			if n := len(r.s.result.Commits); n != 1 || r.s.result.Commits[0].Affected != tc.affected {
				t.Fatalf("commits %+v", r.s.result.Commits)
			}
			invoke(t, h, "check", 0, tc.saved, mainPath, "SELECT n FROM saved ORDER BY n")
		})
	}
}

func writableReader(t *testing.T, h *testHost) *Reader {
	t.Helper()
	admit := func(_ context.Context, w Write) error {
		if w.Destructive {
			return errors.New("declined")
		}
		return nil
	}
	r, err := OpenSession(context.WithoutCancel(t.Context()), Invocation{Broker: h, Budget: h, Args: []string{mainPath}, OperationID: "session", AdmitWrite: admit}, false)
	testutil.FailErr(t, "open session", err)
	t.Cleanup(func() { testutil.FailErr(t, "close session", r.Close()) })
	return r
}

// A refused copy ends the open work of every connection in the invocation. The
// refusing one drops its own at once. It leaves another connection alone,
// which drops its own when it is next used and can never commit it.
func TestRefusedCopyEndsEveryTransaction(t *testing.T) {
	for _, next := range []string{"COMMIT", "ROLLBACK", "SELECT n FROM saved", "INSERT INTO saved VALUES(9)"} {
		t.Run(next, func(t *testing.T) {
			broker := newCopyFixtureBroker(t, "root-A", "rec-actor-1", copyTestReaders())
			if _, _, err := runSQL(t, broker, nil, "seed", "root.db", "CREATE TABLE saved(n)"); err != nil {
				testutil.FailErr(t, "create the table", err)
			}
			cs := NewCopyState()
			open := func(id string) *Reader {
				r, err := OpenSession(context.WithoutCancel(t.Context()), Invocation{Args: []string{"root.db"}, Broker: broker, Budget: copyBudget{}, OperationID: id, CopyState: cs, AdmitWrite: func(context.Context, Write) error { return nil }}, false)
				testutil.FailErr(t, "open", err)
				t.Cleanup(func() { testutil.FailErr(t, "close", r.Close()) })
				testutil.FailErr(t, "begin", runOn(r, "BEGIN"))
				return r
			}
			refusing, other := open("refusing"), open("other")
			testutil.FailErr(t, "other's work", runOn(other, "CREATE TEMP TABLE held(n)"))
			cs.RecordRead("messages")
			if err := runOn(refusing, "INSERT INTO saved VALUES(1)"); Kind(err) != RecordsCopyRefused {
				t.Fatalf("a write after a records read: %v", err)
			}
			if !refusing.s.store.autocommit() || other.s.store.autocommit() {
				t.Fatal("the refusal ended the wrong transaction")
			}
			err := runOn(other, next)
			if next == "ROLLBACK" && err != nil || next != "ROLLBACK" && Kind(err) != RecordsCopyRefused {
				t.Fatalf("%s: %v", next, err)
			}
			if !other.s.store.autocommit() || len(other.s.result.Commits) != 0 {
				t.Fatal("work stayed open after a refusal")
			}
		})
	}
}

// takenBudget gives released memory to someone else once a write was admitted.
type takenBudget struct {
	held, limit int64
	admitted    bool
}

func (b *takenBudget) Reserve(_ context.Context, _ string, n int64) (func(), error) {
	if b.admitted && b.held+n > b.limit {
		return nil, fail(BudgetExceeded, "taken")
	}
	b.held += n
	return func() {
		b.held -= n
		if b.admitted {
			b.limit = b.held
		}
	}, nil
}

// Once a change is saved, nothing the run still has to do can need memory
// that another run may have taken.
func TestSavedChangeNeedsNoMoreMemory(t *testing.T) {
	h := graphHost(t)
	invoke(t, h, "seed", 0, "", mainPath, "CREATE TABLE saved(n)")
	b := &takenBudget{}
	r, err := Run(t.Context(), Invocation{Args: []string{mainPath, "INSERT INTO saved VALUES(1)"}, Broker: h, Budget: b, OperationID: "write", Stdout: io.Discard, Stderr: io.Discard, AdmitWrite: func(context.Context, Write) error {
		b.admitted, b.limit = true, b.held
		return nil
	}})
	if err != nil || len(r.Commits) != 1 || b.held != 0 {
		t.Fatalf("commits %+v, held %d: %v", r.Commits, b.held, err)
	}
}
