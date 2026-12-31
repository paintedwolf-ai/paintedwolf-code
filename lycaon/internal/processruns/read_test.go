package processruns_test

import (
	"context"
	"database/sql"
	"fmt"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/processruns"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
)

func inTransaction[T any](t *testing.T, database db.Handle, read func(*sql.Tx) (T, error)) T {
	t.Helper()
	tx, err := database.BeginTx(t.Context(), &sql.TxOptions{ReadOnly: true})
	testutil.FailErr(t, "begin read", err)
	defer func() { _ = tx.Rollback() }()
	got, err := read(tx)
	testutil.FailErr(t, "read runs", err)
	return got
}

// Every ending and state of host knowledge gives one row per handle whose
// facts come from the record once the run ends and from the host until then. A
// run whose end could not be written never reads as running.
func TestReadersJoinTheRecordWithWhatTheHostKnows(t *testing.T) {
	database := testdbfixture.Open(t, "process-run-readers.db")
	testdbseed.InsertSession(t, database, "session", testdbseed.DefaultProjectID)
	testdbseed.InsertSession(t, database, "other", testdbseed.DefaultProjectID)
	store := processruns.New(database, "boot-1", plainCommand)
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	code := 3
	exited := processruns.Exited(false)
	exited.ExitCode, exited.Signal, exited.Reason, exited.Failure = &code, "KILL", processruns.ReasonRedirectCommit, "disk full"
	ends := []*processruns.End{nil, new(exited), new(processruns.Stopped(processruns.ReasonTimedOut)), new(processruns.Unavailable(processruns.ReasonCapacity))}

	live := map[string]processruns.Live{}
	known := func(tx *sql.Tx) processruns.Moment {
		return processruns.Moment{Tx: tx, Live: map[string]map[string]processruns.Live{"session": live}, Clock: 9 * time.Second}
	}
	var wantTasks []processruns.Task
	var wantDetails []processruns.Details
	number := 0
	for _, end := range ends {
		for _, tracked := range []bool{false, true} {
			for _, wrote := range []bool{false, true} {
				for _, written := range []bool{true, false} {
					if end == nil && !written {
						continue
					}
					number++
					handle, mode := fmt.Sprintf("run-%02d", number), []string{"awaited", "background"}[number%2]
					started := at.Add(time.Duration(number) * time.Second)
					run, err := store.Start(t.Context(), processruns.Start{
						Handle: handle, SessionID: "session", Mode: mode, Command: "make " + handle, StartedAt: started,
					})
					testutil.FailErr(t, "record start", err)
					task := processruns.Task{ID: handle, State: processruns.TaskRunning, CurrentAttempt: 1, StartedAt: started}
					detail := processruns.Details{ID: handle, Incarnation: "boot-1", Mode: mode, Command: "make " + handle, StartedAt: started}
					if tracked {
						job := processruns.Live{}
						if wrote {
							job.LastWrite, detail.Quiet = new(2*time.Second), new(7*time.Second)
						}
						live[handle] = job
					}
					if end != nil {
						final := *end
						final.At, final.Refusals = started.Add(time.Minute), []*int{nil, new(2)}[number/2%2]
						if written {
							_, err := store.End(t.Context(), run, final)
							testutil.FailErr(t, "record end", err)
						} else {
							job := live[handle]
							job.End = &final
							live[handle] = job
						}
						task.State, task.SubState, task.Outcome, task.Reason = processruns.TaskDone, final.SubState, final.Outcome, final.Reason
						task.Unrecorded = !written
						detail.EndedAt, detail.Refusals, detail.Unrecorded = new(final.At), final.Refusals, !written
						detail.ExitCode, detail.Signal, detail.Reason, detail.Failure = final.ExitCode, final.Signal, final.Reason, final.Failure
					}
					wantTasks, wantDetails = append(wantTasks, task), append(wantDetails, detail)
				}
			}
		}
	}
	_, err := store.Start(t.Context(), processruns.Start{Handle: "elsewhere", SessionID: "other", Mode: "background", Command: "make", StartedAt: at})
	testutil.FailErr(t, "record another session's run", err)

	check := func(label string) {
		t.Helper()
		tasks := inTransaction(t, database, func(tx *sql.Tx) ([]processruns.Task, error) {
			return processruns.Tasks(t.Context(), known(tx), "session", "")
		})
		if !reflect.DeepEqual(tasks, wantTasks) {
			t.Fatalf("%s: tasks = %+v\nwant %+v", label, tasks, wantTasks)
		}
		for _, want := range append(slices.Clone(wantTasks), processruns.Task{ID: "elsewhere"}) {
			one := inTransaction(t, database, func(tx *sql.Tx) ([]processruns.Task, error) {
				return processruns.Tasks(t.Context(), known(tx), "session", want.ID)
			})
			if mine := want.State != ""; mine && !reflect.DeepEqual(one, []processruns.Task{want}) || !mine && len(one) != 0 {
				t.Fatalf("%s: task %s alone = %+v, want %+v", label, want.ID, one, want)
			}
		}
		details := inTransaction(t, database, func(tx *sql.Tx) ([]processruns.Details, error) {
			return processruns.ReadDetails(t.Context(), known(tx), "session")
		})
		for i := range details {
			if !reflect.DeepEqual(details[i], wantDetails[i]) {
				t.Fatalf("%s: details = %+v\nwant %+v", label, details[i], wantDetails[i])
			}
		}
		if len(details) != len(wantDetails) {
			t.Fatalf("%s: %d details, want %d", label, len(details), len(wantDetails))
		}
	}
	check("first attempts")

	// A second attempt replaces the first in both reads.
	_, err = database.ExecContext(context.WithoutCancel(t.Context()), `
		INSERT INTO process_runs (handle, attempt, session_id, incarnation, mode, command, started_at)
		SELECT handle, 2, session_id, 'boot-2', mode, command, started_at FROM process_runs WHERE handle = 'run-05'`)
	testutil.FailErr(t, "record second attempt", err)
	wantTasks[4] = processruns.Task{ID: "run-05", State: processruns.TaskRunning, CurrentAttempt: 2, StartedAt: wantTasks[4].StartedAt}
	wantDetails[4] = processruns.Details{ID: "run-05", Incarnation: "boot-2", Mode: "background", Command: "make run-05", StartedAt: wantDetails[4].StartedAt}
	check("second attempt")

	// The next start does not have the ends the last one kept. What was not
	// recorded is lost, never running. When a lost run ended, how much it was
	// refused and how long it was silent are unknown.
	testutil.FailErr(t, "recover", processruns.New(database, "boot-3", plainCommand).RecoverLost(t.Context()))
	for i, task := range inTransaction(t, database, func(tx *sql.Tx) ([]processruns.Task, error) {
		return processruns.Tasks(t.Context(), processruns.Moment{Tx: tx}, "session", "")
	}) {
		unrecorded := wantTasks[i].State == processruns.TaskRunning || live[task.ID].End != nil
		if task.State != processruns.TaskDone || unrecorded != (task.Outcome == processruns.OutcomeLost) {
			t.Fatalf("after a restart %+v, want it lost: %t", task, unrecorded)
		}
	}
	details := inTransaction(t, database, func(tx *sql.Tx) ([]processruns.Details, error) {
		return processruns.ReadDetails(t.Context(), known(tx), "session")
	})
	lostDetails := 0
	for i, detail := range details {
		unrecorded := wantTasks[i].State == processruns.TaskRunning || live[detail.ID].End != nil
		if unrecorded {
			lostDetails++
			if detail.Reason != processruns.ReasonEndUnknown {
				t.Fatalf("lost run %s reason = %q, want %q", detail.ID, detail.Reason, processruns.ReasonEndUnknown)
			}
			if detail.Quiet != nil || detail.Refusals != nil || detail.EndedAt != nil {
				t.Fatalf("lost run reports what nobody saw: %+v", detail)
			}
		}
	}
	if lostDetails == 0 {
		t.Fatal("expected at least one lost run detail after recovery")
	}
}
