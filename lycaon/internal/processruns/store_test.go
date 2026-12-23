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
)

type terminal struct {
	phase, endedAt, outcome, subState, reason string
	exitCode                                  sql.NullInt64
	refusals                                  int
}

func plainCommand(_ context.Context, start processruns.Start) string { return start.Command }

func readTerminal(t *testing.T, database interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, handle string) terminal {
	t.Helper()
	var row terminal
	testutil.FailErr(t, "read run", database.QueryRowContext(t.Context(), `
		SELECT phase, COALESCE(ended_at, ''), COALESCE(outcome, ''), COALESCE(sub_state, ''), COALESCE(reason, ''), exit_code, refusals
		FROM process_runs WHERE handle = ?`, handle).
		Scan(&row.phase, &row.endedAt, &row.outcome, &row.subState, &row.reason, &row.exitCode, &row.refusals))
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
	exited.ExitCode, exited.At, exited.Refusals = &zero, at, 2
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
		for _, phase := range []processruns.Phase{processruns.PhaseStarting, processruns.PhaseRunning} {
			number++
			handle, label := fmt.Sprintf("run-%d", number), string(phase)
			run, err := first.Start(t.Context(), processruns.Start{
				Handle: handle, SessionID: "session", Kind: processruns.KindProcess, Mode: "background", Command: "make", StartedAt: at,
			})
			testutil.FailErr(t, "record start", err)
			if phase == processruns.PhaseRunning {
				testutil.FailErr(t, "record running", first.Running(t.Context(), run))
			}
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
				} else if got.phase != string(phase) {
					t.Fatalf("%s: phase = %q, want %q", label, got.phase, phase)
				}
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
