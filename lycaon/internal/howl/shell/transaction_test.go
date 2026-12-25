package shell

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lycaon/lycaon/internal/howl/hardening"
	"github.com/lycaon/lycaon/internal/howl/internal/sqlconn"
	"github.com/lycaon/lycaon/internal/testutil"
	"modernc.org/sqlite"
)

// stopAt ends the running statement at the host's n-th step, by its time limit
// or by its caller. It reports whether that step was reached. A reader's
// statement can settle its memory while the caller still checks access, so two
// steps can come at once.
func stopAt(h *testHost, n int, stop func()) (reached func() bool) {
	var steps atomic.Int64
	h.step = func() {
		if steps.Add(1) == int64(n) {
			stop()
		}
	}
	return func() bool { h.step = nil; return steps.Load() >= int64(n) }
}

var (
	timeLimit = hardening.Limit{Time: sqlconn.StatementDeadline}
	workLimit = hardening.Limit{Instructions: sqlconn.MaxTicks * sqlite.ProgressInstructions}
)

func endedBy(err error, want hardening.Limit) bool {
	var limit *hardening.Limit
	return errors.As(err, &limit) && *limit == want && Kind(err) == BudgetExceeded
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
	// The clock stands still while SQLite works, so only the work limit can
	// end the write, however slow the machine is.
	synctest.Test(t, checkInterruptedWriteEndsTheTransaction)
}

func checkInterruptedWriteEndsTheTransaction(t *testing.T) {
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
	if err := run("WITH RECURSIVE n(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM n) INSERT INTO kept SELECT count(*) FROM n"); !endedBy(err, workLimit) {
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
						if known := r.s.store.leases["peer"] != nil; holds(t, &r.s.store, "peer") != known {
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
// error says which of the two it was, the database holds exactly what the result
// says was committed, and the next write finds it free.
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
							if byTime, byCaller := endedBy(err, timeLimit), Kind(err) == Interrupted; byTime != (by == "time") || byCaller != (by == "caller") {
								t.Fatalf("step %d, stopped by %s: %v names the time limit: %t, the caller: %t", n, by, errors.Unwrap(err), byTime, byCaller)
							}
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

// peer is a second database of the same person, next to mainPath.
const peer = "/db/peer.db"

var transferKey = [32]byte{1}

// transfers are the operations that copy whole tables for a person.
var transfers = map[string]func(*testing.T, *testHost) func(context.Context) error{
	"export": func(_ *testing.T, h *testHost) func(context.Context) error {
		return func(ctx context.Context) error {
			_, err := Export(ctx, transferOwner(h, "export", mainPath), "queue", io.Discard, transferKey)
			return err
		}
	},
	"import": func(t *testing.T, h *testHost) func(context.Context) error {
		var image bytes.Buffer
		_, err := Export(t.Context(), transferOwner(h, "export", mainPath), "queue", &image, transferKey)
		testutil.FailErr(t, "export", err)
		return func(ctx context.Context) error {
			_, err := Import(ctx, transferOwner(h, "import", peer), &image, transferKey, 0)
			return err
		}
	},
	"restore": func(t *testing.T, h *testHost) func(context.Context) error {
		invoke(t, h, "drop", 0, "", mainPath, "INSERT INTO queue VALUES(1); DROP TABLE queue")
		return func(ctx context.Context) error {
			_, err := Restore(ctx, transferOwner(h, "restore", mainPath), 3)
			return err
		}
	},
	"handoff": func(_ *testing.T, h *testHost) func(context.Context) error {
		return func(ctx context.Context) error {
			_, err := CopyInvestigation(ctx, transferOwner(h, "source", mainPath), transferOwner(h, "fork", peer), Handoff{
				Assignment: "claim", SourceRoot: "rootA", DestinationRoot: "rootB", Table: "queue", SourceGeneration: 1, Projection: map[string]string{"rootA": "rootB"},
			})
			return err
		}
	},
}

// A transfer ends by the size of what it copies and by its caller. No clock ends
// it, however long the machine needs at any step.
func TestTransferIsNotTimed(t *testing.T) {
	for name, prepare := range transfers {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := graphHost(t)
				invoke(t, h, "seed", 0, "", mainPath, "CREATE TABLE queue(n)")
				operate := prepare(t, h)
				start := time.Now()
				h.step = func() { time.Sleep(2 * sqlconn.StatementDeadline) }
				testutil.FailErr(t, "slow transfer", operate(t.Context()))
				h.step = nil
				if time.Since(start) == 0 {
					t.Fatal("the transfer had no step to slow down")
				}
			})
		})
	}
}

// Whichever operation a caller leaves, and at whichever step, its error says
// that the caller ended it: while the database opens, while a statement runs and
// while a table is copied.
func TestEveryOperationSaysThatItsCallerLeft(t *testing.T) {
	operations := map[string]func(*testing.T, *testHost) func(context.Context) error{
		"run": func(_ *testing.T, h *testHost) func(context.Context) error {
			return func(ctx context.Context) error {
				in := transferOwner(h, "run", mainPath)
				in.Args = append(in.Args, "SELECT caller FROM calls; INSERT INTO queue VALUES(2)")
				_, err := Run(ctx, in)
				return err
			}
		},
		"reader": func(_ *testing.T, h *testHost) func(context.Context) error {
			return func(ctx context.Context) error {
				r, err := OpenReader(ctx, Invocation{Broker: h, Budget: h, Args: []string{mainPath}})
				if err != nil {
					return err
				}
				c, err := r.Execute("SELECT caller FROM calls", Parameters{})
				for row := []any{nil}; err == nil && row != nil; {
					row, err = c.Next()
				}
				return errors.Join(err, r.Close())
			}
		},
		"inspect": func(_ *testing.T, h *testHost) func(context.Context) error {
			return func(ctx context.Context) error {
				_, _, err := Tables(ctx, Invocation{Broker: h, Budget: h, Args: []string{mainPath}})
				return err
			}
		},
		"receipt": func(_ *testing.T, h *testHost) func(context.Context) error {
			return func(ctx context.Context) error {
				in := transferOwner(h, "other", mainPath)
				in.Binding = "reviewed"
				_, err := Receipt(ctx, in)
				return err
			}
		},
	}
	maps.Copy(operations, transfers)
	for name, prepare := range operations {
		t.Run(name, func(t *testing.T) {
			left := 0
			for n := 1; ; n++ {
				h := graphHost(t)
				invoke(t, h, "seed", 0, "", mainPath, "CREATE TABLE queue(n)")
				operate := prepare(t, h)
				ctx, cancel := context.WithCancel(t.Context())
				reached := stopAt(h, n, cancel)
				err := operate(ctx)
				done := !reached()
				cancel()
				if done {
					testutil.FailErr(t, "without a cancellation", err)
					break
				}
				if err != nil {
					left++
					if Kind(err) != Interrupted {
						t.Fatalf("step %d: %v, want %v", n, Kind(err), Interrupted)
					}
				}
			}
			if left == 0 {
				t.Fatal("no step ended the operation")
			}
		})
	}
}

// brokenCommit loses the rollback journal of a write, so that SQLite changes the
// file but cannot finish the commit, and then stops the statement.
type brokenCommit struct {
	*testHost
	stop func()
}

func (b *brokenCommit) Open(ctx context.Context, path string, ro bool) (*Lease, error) {
	l, err := b.testHost.Open(ctx, path, ro)
	if err != nil {
		return nil, err
	}
	l.Publish = func(_ context.Context, _ int64, commit func() error) error {
		defer b.stop()
		return errors.Join(os.Remove(l.Path+"-journal"), commit())
	}
	return l, nil
}

// What a failed commit left in the database is not known, and neither a limit
// nor a caller that left hides that.
func TestStopNeverHidesAnUncertainCommit(t *testing.T) {
	for _, by := range []string{"nothing", "time", "caller"} {
		t.Run(by, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := graphHost(t)
				invoke(t, h, "seed", 0, "", mainPath, "CREATE TABLE saved(n)")
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				stop := map[string]func(){
					"nothing": func() {},
					"time":    func() { time.Sleep(sqlconn.StatementDeadline + time.Second) },
					"caller":  cancel,
				}[by]
				in := transferOwner(h, "write", mainPath)
				in.Broker = &brokenCommit{h, stop}
				in.Args = append(in.Args, "INSERT INTO saved VALUES(1)")
				r, err := Run(ctx, in)
				var limit *hardening.Limit
				byTime, byCaller := errors.As(err, &limit) && *limit == timeLimit, errors.Is(err, context.Canceled)
				if Kind(err) != Uncertain || len(r.Commits) != 0 || byTime != (by == "time") || byCaller != (by == "caller") {
					t.Fatalf("kind %q with %d commits, names the time limit: %t, the caller: %t", Kind(err), len(r.Commits), byTime, byCaller)
				}
			})
		})
	}
}
