package questionrelations_test

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/processruns"
	"github.com/lycaon/lycaon/internal/questionledgers"
	"github.com/lycaon/lycaon/internal/questionrelations"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
)

type commandTasks struct {
	store  *db.Store
	live   map[string]processruns.Live
	want   []recordrelations.TasksRow
	events int
}

// finishScan appends one event the session can read.
func (c *commandTasks) finishScan(t *testing.T) {
	t.Helper()
	c.events++
	id := fmt.Sprintf("scan-%d", c.events)
	bindDoneScan(t, c.store, id, "coord-1")
	testutil.FailErr(t, "append event", db.InTx(t.Context(), c.store, db.New(c.store), nil, func(_ *db.Queries, tx *sql.Tx) error {
		_, err := questionledgers.AppendEventTx(t.Context(), tx, questionledgers.EventInput{
			Kind: "scan_finished", TaskID: id, SourceRecordID: id, TaskOutcome: "succeeded",
		})
		return err
	}))
}

func (c *commandTasks) read(t *testing.T, now time.Time, kinds []recordrelations.Kind, equal map[string]any) []recordrelations.TasksRow {
	t.Helper()
	tx, err := c.store.BeginReadTx(t.Context())
	testutil.FailErr(t, "begin read", err)
	defer func() { _ = tx.Rollback() }()
	reach := recordrelations.Reach{Topology: recordrelations.Topology{SessionID: "coord-1"}, Kinds: map[recordrelations.Kind]bool{}}
	for _, kind := range kinds {
		reach.Kinds[kind] = true
	}
	rows, gaps, err := questionrelations.ReadTasks(t.Context(), questionrelations.ReaderContext{
		Tx: tx, Reach: reach, Now: func() time.Time { return now },
		Commands: map[string]map[string]processruns.Live{"coord-1": c.live},
	}, recordrelations.Request{Equal: equal})
	testutil.FailErr(t, "read tasks", err)
	rows = slices.DeleteFunc(rows, func(row recordrelations.TasksRow) bool { return row.Kind != "process" })
	// An end the database does not hold is a gap of its row, and nothing else is.
	var unsettled []recordrelations.Incomplete
	for _, row := range rows {
		if c.live[row.Id].End != nil {
			unsettled = append(unsettled, recordrelations.Incomplete{Reason: recordrelations.ReasonSettling, Subject: row.Id, Count: 1})
		}
	}
	if !slices.Equal(gaps, unsettled) {
		t.Fatalf("gaps = %+v, want %+v", gaps, unsettled)
	}
	return rows
}

// Every command of the session is one task whose bounds enclose exactly the
// events read while it ran, whatever ended it, for every filter and grant.
func TestCommandsAreTasksBetweenTheirBounds(t *testing.T) {
	c := &commandTasks{store: openTestDB(t), live: map[string]processruns.Live{}}
	seedSession(t, c.store, "coord-1", "")
	seedSession(t, c.store, "coord-2", "")
	runs := processruns.New(c.store, "boot", func(_ context.Context, start processruns.Start) string { return start.Command })
	began := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	now := began.Add(time.Hour)
	ends := []*processruns.End{
		nil, new(processruns.Exited(false)), new(processruns.Stopped(processruns.ReasonTimedOut)),
		new(processruns.Unavailable(processruns.ReasonCapacity)),
	}
	for _, end := range ends {
		for _, recorded := range []bool{true, false} {
			for during := range 3 {
				if end == nil && !recorded {
					continue
				}
				handle := fmt.Sprintf("run-%02d", len(c.want))
				run, err := runs.Start(t.Context(), processruns.Start{
					Handle: handle, SessionID: "coord-1", Mode: "background", Command: "make", StartedAt: began,
				})
				testutil.FailErr(t, "record start", err)
				row := recordrelations.TasksRow{
					Id: handle, Kind: "process", State: "running", StartedSeq: new(int64(c.events)),
					CurrentAttempt: new(int64(1)), RunningMs: new(time.Hour.Milliseconds()),
				}
				for range during {
					c.finishScan(t)
				}
				if end != nil {
					final := *end
					final.At = began.Add(time.Minute)
					row.State, row.RunningMs = "done", nil
					row.SubState, row.Outcome = new(string(final.SubState)), new(string(final.Outcome))
					if recorded {
						_, err := runs.End(t.Context(), run, final)
						testutil.FailErr(t, "record end", err)
						row.SettledSeq = new(int64(c.events))
					} else {
						c.live[handle] = processruns.Live{End: &final}
					}
				}
				c.want = append(c.want, row)
				c.finishScan(t)
			}
		}
	}
	_, err := runs.Start(t.Context(), processruns.Start{Handle: "elsewhere", SessionID: "coord-2", Mode: "background", Command: "make", StartedAt: began})
	testutil.FailErr(t, "record another session's run", err)

	both := []recordrelations.Kind{recordrelations.SessionKind, recordrelations.CoordinationKind}
	assertTasks(t, "every kind", c.read(t, now, both, nil), c.want)
	assertTasks(t, "only commands", c.read(t, now, both, map[string]any{"kind": "process"}), c.want)
	for _, kind := range []string{"worker", "scan"} {
		assertTasks(t, kind, c.read(t, now, both, map[string]any{"kind": kind}), nil)
	}
	assertTasks(t, "without the grant", c.read(t, now, both[1:], nil), nil)
	assertTasks(t, "another session's command", c.read(t, now, both, map[string]any{"id": "elsewhere"}), nil)
	for i, want := range c.want {
		assertTasks(t, want.Id, c.read(t, now, both, map[string]any{"id": want.Id}), c.want[i:i+1])
	}
}

func assertTasks(t *testing.T, label string, got, want []recordrelations.TasksRow) {
	t.Helper()
	show := func(rows []recordrelations.TasksRow) []string {
		out := []string{}
		for _, row := range rows {
			number := func(n *int64) string {
				if n == nil {
					return "null"
				}
				return fmt.Sprint(*n)
			}
			word := func(s *string) string {
				if s == nil {
					return "null"
				}
				return *s
			}
			out = append(out, fmt.Sprintf("%s %s %s/%s/%s result=%s accounted=%s seq=%s..%s attempt=%s ms=%s", row.Id, row.Kind,
				row.State, word(row.SubState), word(row.Outcome), word(row.ResultRef), number(row.Accounted),
				number(row.StartedSeq), number(row.SettledSeq), number(row.CurrentAttempt), number(row.RunningMs)))
		}
		slices.Sort(out)
		return out
	}
	if g, w := show(got), show(want); !slices.Equal(g, w) {
		t.Fatalf("%s: tasks = %q\nwant %q", label, g, w)
	}
}
