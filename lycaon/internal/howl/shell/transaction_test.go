package shell

import (
	"context"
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

// A statement that fails leaves the program's transaction as it found it, open
// or not. Its time runs out at each step of the host and before each fetch.
func TestReaderKeepsItsTransactionAtEveryStep(t *testing.T) {
	type statement struct {
		sql         string
		opens, ends bool
	}
	query := statement{sql: "SELECT n FROM saved"}
	for name, script := range map[string][]statement{
		"query":       {query},
		"project":     {{sql: "SELECT caller FROM calls"}},
		"schema":      {{sql: "SELECT name FROM sqlite_schema"}},
		"transaction": {{sql: "BEGIN", opens: true}, query, {sql: "COMMIT", ends: true}},
		"taken back":  {{sql: "BEGIN", opens: true}, query, {sql: "ROLLBACK", ends: true}},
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
					read := func(sql string) error {
						c, err := r.Execute(sql, Parameters{})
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
						if err := read(s.sql); err != nil {
							failed++
						} else {
							open = (open || s.opens) && !s.ends
						}
						if r.s.store.autocommit() == open {
							t.Fatalf("step %d: transaction open after %q: %t, want %t", n, s.sql, !open, open)
						}
					}
					done := !reached()
					testutil.FailErr(t, "roll back", r.Rollback())
					testutil.FailErr(t, "read again", read(query.sql))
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
