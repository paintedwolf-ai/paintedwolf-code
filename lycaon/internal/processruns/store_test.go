package processruns_test

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/processruns"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
)

type terminal struct {
	endedAt, outcome, subState, reason string
	exitCode, refusals                 sql.NullInt64
}

func plainCommand(_ context.Context, start processruns.Start) string { return start.Command }

func readTerminal(t *testing.T, database interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, handle string) terminal {
	t.Helper()
	var row terminal
	testutil.FailErr(t, "read run", database.QueryRowContext(t.Context(), `
		SELECT COALESCE(ended_at, ''), COALESCE(outcome, ''), COALESCE(sub_state, ''), COALESCE(reason, ''), exit_code, refusals
		FROM process_runs WHERE handle = ?`, handle).
		Scan(&row.endedAt, &row.outcome, &row.subState, &row.reason, &row.exitCode, &row.refusals))
	return row
}

// Over every order of up to three reports and restarts, an attempt takes the
// first terminal record that its own boot or a later boot may write, and
// nothing afterwards changes it.
func TestFirstTerminalRecordWinsInEveryReportOrder(t *testing.T) {
	database := testdbfixture.Open(t, "process-runs.db")
	testdbseed.InsertSession(t, database, "session", testdbseed.DefaultProjectID)
	first := processruns.New(database, "boot-1", plainCommand)
	second := processruns.New(database, "boot-2", plainCommand)
	zero := 0
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	exited, stopped := processruns.Exited(true), processruns.Stopped(processruns.ReasonStoppedByAgent)
	exited.ExitCode, exited.At, exited.Refusals = &zero, at, new(2)
	stopped.At = at.Add(time.Second)

	events := []struct {
		name string
		// subState is what the event records on an open attempt; empty records nothing.
		subState processruns.SubState
		apply    func(processruns.Run) error
	}{
		{"exit", processruns.SubStateExited, func(run processruns.Run) error { _, err := first.End(t.Context(), run, exited); return err }},
		{"stop", processruns.SubStateStopped, func(run processruns.Run) error { _, err := first.End(t.Context(), run, stopped); return err }},
		{"restart", processruns.SubStateLost, func(processruns.Run) error { return second.RecoverLost(t.Context()) }},
		{"report from another boot", "", func(run processruns.Run) error { _, err := second.End(t.Context(), run, exited); return err }},
		{"recovery in the same boot", "", func(processruns.Run) error { return first.RecoverLost(t.Context()) }},
	}
	number := 0
	var walk func(order []int)
	walk = func(order []int) {
		number++
		handle, label := fmt.Sprintf("run-%d", number), "start"
		run, err := first.Start(t.Context(), processruns.Start{
			Handle: handle, SessionID: "session", Mode: "background", Command: "make", StartedAt: at,
		})
		testutil.FailErr(t, "record start", err)
		var settled *terminal
		for _, i := range order {
			label += " > " + events[i].name
			testutil.FailErr(t, label, events[i].apply(run))
			got := readTerminal(t, database, handle)
			if settled != nil {
				if got != *settled {
					t.Fatalf("%s: terminal record changed from %+v to %+v", label, *settled, got)
				}
				continue
			}
			if got.subState != string(events[i].subState) {
				t.Fatalf("%s: sub_state = %q, want %q", label, got.subState, events[i].subState)
			}
			if got.subState != "" {
				settled = &got
			}
			// What nobody saw is unknown: a run is open, seen to end, or lost.
			observed := got.subState != "" && got.subState != string(processruns.SubStateLost)
			counted := got.subState == string(processruns.SubStateExited)
			if (got.endedAt != "") != observed || got.refusals.Valid != counted {
				t.Fatalf("%s: %+v, want its end known: %t, its refusals: %t", label, got, observed, counted)
			}
			if got.subState == string(processruns.SubStateLost) && got.reason != string(processruns.ReasonEndUnknown) {
				t.Fatalf("%s: lost run reason = %q, want %q", label, got.reason, processruns.ReasonEndUnknown)
			}
		}
		if len(order) == 3 {
			return
		}
		for i := range events {
			walk(append(append([]int(nil), order...), i))
		}
	}
	walk(nil)
}

// An end that the database refused is written before the next write of any
// command and at close, as it was when the command ended, and never keeps
// another command from being recorded.
func TestARefusedEndIsStillOwed(t *testing.T) {
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	exitCode := 3
	end := processruns.Exited(false)
	end.ExitCode, end.At = &exitCode, at.Add(time.Second)
	start := func(store *processruns.Store, handle string) (processruns.Run, error) {
		return store.Start(t.Context(), processruns.Start{
			Handle: handle, SessionID: "session", Mode: "background", Command: "make", StartedAt: at,
		})
	}
	writes := map[string]func(*testing.T, *processruns.Store, processruns.Run){
		"start": func(t *testing.T, store *processruns.Store, _ processruns.Run) {
			_, err := start(store, "third")
			testutil.FailErr(t, "record another start", err)
		},
		"end": func(t *testing.T, store *processruns.Store, other processruns.Run) {
			_, err := store.End(t.Context(), other, processruns.Exited(true))
			testutil.FailErr(t, "record another end", err)
		},
		"close": func(t *testing.T, store *processruns.Store, _ processruns.Run) {
			testutil.FailErr(t, "close", store.WriteOwed(t.Context()))
		},
	}
	for name, write := range writes {
		t.Run(name, func(t *testing.T) {
			database := testdbfixture.Open(t, "process-runs.db")
			testdbseed.InsertSession(t, database, "session", testdbseed.DefaultProjectID)
			store := processruns.New(database, "boot-1", plainCommand)
			run, err := start(store, "first")
			testutil.FailErr(t, "record start", err)
			other, err := start(store, "second")
			testutil.FailErr(t, "record start", err)
			_, err = database.ExecContext(t.Context(), `
				CREATE TRIGGER refuse_end BEFORE UPDATE ON process_runs WHEN OLD.handle = 'first'
				BEGIN SELECT RAISE(ABORT, 'refused'); END`)
			testutil.FailErr(t, "refuse the end", err)
			if _, err := store.End(t.Context(), run, end); err == nil {
				t.Fatal("the end was recorded although the database refused it")
			}
			if owed := store.Unrecorded(); len(owed) != 1 || !owed[run].At.Equal(end.At) {
				t.Fatalf("unrecorded ends = %+v", owed)
			}
			another, err := start(store, "fourth")
			testutil.FailErr(t, "record a start beside the refused end", err)
			_, err = store.End(t.Context(), another, processruns.Exited(true))
			testutil.FailErr(t, "record an end beside the refused end", err)

			_, err = database.ExecContext(t.Context(), `DROP TRIGGER refuse_end`)
			testutil.FailErr(t, "accept the end", err)
			write(t, store, other)
			testutil.FailErr(t, "recover", processruns.New(database, "boot-2", plainCommand).RecoverLost(t.Context()))
			got := readTerminal(t, database, "first")
			if got.subState != string(processruns.SubStateExited) || got.exitCode.Int64 != 3 || got.endedAt != timelayout.Format(end.At) {
				t.Fatalf("record = %+v", got)
			}
			if owed := store.Unrecorded(); len(owed) != 0 {
				t.Fatalf("unrecorded ends after the write = %+v", owed)
			}
		})
	}
}
