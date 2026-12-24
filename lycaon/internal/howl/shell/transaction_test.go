package shell

import (
	"context"
	"errors"
	"fmt"
	"io"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lycaon/lycaon/internal/howl/internal/sqlconn"
	"github.com/lycaon/lycaon/internal/testutil"
)

// stopAt ends the running statement at the host's n-th step, by its time limit
// or by its caller. It reports whether that step was reached.
func stopAt(h *testHost, n int, stop func()) (reached func() bool) {
	steps := 0
	h.step = func() {
		if steps++; steps == n {
			stop()
		}
	}
	return func() bool { h.step = nil; return steps >= n }
}

// aliveOnce is a context that ends right after it was first asked.
type aliveOnce struct {
	context.Context
	asked bool
}

func (a *aliveOnce) Err() error {
	if a.asked {
		return context.Canceled
	}
	a.asked = true
	return nil
}

func (*aliveOnce) Done() <-chan struct{} {
	ended := make(chan struct{})
	close(ended)
	return ended
}

// Once begun, a statement that changes the connection takes effect and says so,
// whatever becomes of its context.
func TestTransitionRunsToItsEnd(t *testing.T) {
	h := graphHost(t)
	r, err := OpenReader(t.Context(), Invocation{Broker: h, Budget: h, Args: []string{mainPath}})
	testutil.FailErr(t, "open reader", err)
	defer r.Close()
	store := r.s.store
	for _, step := range []struct {
		sql            string
		open, attached bool
	}{
		{"ATTACH DATABASE ':memory:' AS more", false, true},
		{"BEGIN", true, true},
		{"SAVEPOINT a", true, true},
		{"RELEASE a", true, true},
		{"COMMIT", false, true},
		{"SAVEPOINT a", true, true},
		{"ROLLBACK", false, true},
		{"DETACH DATABASE more", false, false},
	} {
		testutil.FailErr(t, step.sql, store.transition(&aliveOnce{Context: t.Context()}, step.sql))
		if open, attached := !store.autocommit(), holds(t, store, "more"); open != step.open || attached != step.attached {
			t.Fatalf("after %q: transaction %t, attached %t", step.sql, open, attached)
		}
		if err := store.transition(&aliveOnce{Context: t.Context(), asked: true}, "BEGIN"); !errors.Is(err, context.Canceled) {
			t.Fatalf("statement of an ended context: %v", err)
		}
	}
}

// holds asks SQLite itself whether a database is attached.
func holds(t *testing.T, s *workspaceStore, alias string) (found bool) {
	t.Helper()
	testutil.FailErr(t, "list databases", s.c.QueryRowContext(t.Context(), "SELECT EXISTS(SELECT 1 FROM pragma_database_list WHERE name=?)", alias).Scan(&found))
	return found
}

// A work limit that interrupts a write ends the program's transaction, as in
// every SQLite client. The host then keeps nothing of it either.
func TestInterruptedWriteEndsTheTransaction(t *testing.T) {
	h := graphHost(t)
	r, err := OpenReader(t.Context(), Invocation{Broker: h, Budget: h, Args: []string{mainPath}})
	testutil.FailErr(t, "open reader", err)
	defer r.Close()
	run := func(sql string) error {
		c, err := r.Execute(sql, Parameters{})
		if err != nil {
			return err
		}
		return c.Close()
	}
	for _, sql := range []string{"CREATE TEMP TABLE kept(n)", "BEGIN", "SAVEPOINT a", "INSERT INTO kept VALUES(1)"} {
		testutil.FailErr(t, sql, run(sql))
	}
	if err := run("WITH RECURSIVE n(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM n) INSERT INTO kept SELECT count(*) FROM n"); Kind(err) != BudgetExceeded {
		t.Fatalf("endless write: %v", err)
	}
	if !r.s.store.autocommit() || len(r.s.store.tx.marks) != 0 {
		t.Fatalf("transaction open %t, savepoints %v", !r.s.store.autocommit(), r.s.store.tx.marks)
	}
	c, err := r.Execute("SELECT count(*) FROM kept", Parameters{})
	testutil.FailErr(t, "count", err)
	row, err := c.Next()
	testutil.FailErr(t, "read count", err)
	testutil.FailErr(t, "close count", c.Close())
	if len(row) != 1 || row[0] != int64(0) {
		t.Fatalf("rows after the interrupted write: %v, want 0", row)
	}
	testutil.FailErr(t, "begin again", run("BEGIN"))
	testutil.FailErr(t, "roll back", r.Rollback())
}

// A read, an attachment or a control statement that fails leaves the connection
// as it found it: the program's transaction, and the databases attached. Its
// time runs out at each step of the host and before each fetch.
func TestReaderKeepsItsTransactionAtEveryStep(t *testing.T) {
	type statement struct {
		sql         string
		bind        []any
		opens, ends bool
	}
	query := statement{sql: "SELECT n FROM saved"}
	for name, script := range map[string][]statement{
		"query":       {query},
		"project":     {{sql: "SELECT caller FROM calls"}},
		"schema":      {{sql: "SELECT name FROM sqlite_schema"}},
		"transaction": {{sql: "BEGIN", opens: true}, query, {sql: "COMMIT", ends: true}},
		"taken back":  {{sql: "BEGIN", opens: true}, query, {sql: "ROLLBACK", ends: true}},
		"peer":        {{sql: "ATTACH ? AS peer", bind: []any{"/db/peer.db"}}, query, {sql: "DETACH peer"}},
		"savepoint":   {{sql: "SAVEPOINT a", opens: true}, query, {sql: "RELEASE a", ends: true}},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := graphHost(t)
				invoke(t, h, "seed", 0, "", mainPath, "CREATE TABLE saved(n); INSERT INTO saved VALUES(1); CREATE TABLE other(n)")
				failed := 0
				for n := 1; ; n++ {
					r, err := OpenReader(t.Context(), Invocation{Broker: h, Budget: h, Args: []string{mainPath}})
					testutil.FailErr(t, "open reader", err)
					read := func(s statement) error {
						c, err := r.Execute(s.sql, Parameters{Positional: s.bind})
						for err == nil {
							h.at()
							var row []any
							if row, err = c.Next(); row == nil {
								break
							}
						}
						return err
					}
					reached := stopAt(h, n, func() { time.Sleep(sqlconn.StatementDeadline + time.Second) })
					open := false
					for _, s := range script {
						if err := read(s); err != nil {
							failed++
						} else {
							open = (open || s.opens) && !s.ends
						}
						if r.s.store.autocommit() == open {
							t.Fatalf("step %d: transaction open after %q: %t, want %t", n, s.sql, !open, open)
						}
						if known := r.s.store.leases["peer"] != nil; holds(t, r.s.store, "peer") != known {
							t.Fatalf("step %d: after %q the host holds the peer: %t, SQLite: %t", n, s.sql, known, !known)
						}
					}
					done := !reached()
					testutil.FailErr(t, "roll back", r.Rollback())
					testutil.FailErr(t, "read again", read(query))
					invoke(t, h, fmt.Sprint("add ", n), 0, "", mainPath, "INSERT INTO other VALUES(1)")
					testutil.FailErr(t, "close", r.Close())
					if done {
						break
					}
				}
				if failed == 0 {
					t.Fatal("no step stopped a statement")
				}
			})
		})
	}
}

// Whichever step a write is stopped at, by its time limit or by its caller, the
// database holds exactly what the result says was committed, and the next write
// finds it free.
func TestStoppedWriteReportsWhatItSaved(t *testing.T) {
	const insert = "INSERT INTO saved VALUES(1)"
	for name, script := range map[string]struct {
		sql     string
		commits int // the last one adds a row
	}{
		"statement":   {insert, 1},
		"replacement": {"UPDATE saved SET n=2; " + insert, 2},
		"transaction": {"BEGIN; " + insert + "; COMMIT", 1},
		"reserved":    {"BEGIN IMMEDIATE; " + insert + "; COMMIT", 1},
		"savepoint":   {"SAVEPOINT a; " + insert + "; RELEASE a", 1},
	} {
		for _, by := range []string{"time", "caller"} {
			t.Run(name+" "+by, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					h := graphHost(t)
					rows := 0
					invoke(t, h, "seed", 0, "", mainPath, "CREATE TABLE saved(n)")
					failed := 0
					for n := 1; ; n++ {
						ctx, cancel := context.WithCancel(t.Context())
						stop := func() { time.Sleep(sqlconn.StatementDeadline + time.Second) }
						if by == "caller" {
							stop = cancel
						}
						reached := stopAt(h, n, stop)
						r, err := Run(ctx, Invocation{Args: []string{mainPath, script.sql}, Broker: h, Budget: h, OperationID: fmt.Sprint("write ", n), AdmitWrite: func(context.Context, Write) error { h.at(); return nil }, Stdout: io.Discard, Stderr: io.Discard})
						done := !reached()
						cancel()
						if err != nil {
							failed++
						}
						if len(r.Commits) == script.commits {
							rows++
						} else if err == nil {
							t.Fatalf("step %d: success with %d commits, want %d", n, len(r.Commits), script.commits)
						}
						invoke(t, h, fmt.Sprint("count ", n), 0, fmt.Sprintln(rows), mainPath, "SELECT count(*) FROM saved")
						if done {
							break
						}
					}
					if failed == 0 {
						t.Fatal("no step stopped a statement")
					}
				})
			})
		}
	}
}
