package processruns_test

import (
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/owedresults"
	"github.com/lycaon/lycaon/internal/processruns"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
)

func stoppedByAgent(unshownRefusals int) processruns.End {
	end := processruns.Stopped(processruns.ReasonStoppedByAgent)
	end.Refusals, end.UnshownRefusals = unshownRefusals, unshownRefusals
	return end
}

func returned(end processruns.End) processruns.End {
	end.Returned = true
	return end
}

// Whatever ends a run, whenever it goes to the background and however often its
// end is reported, its session is owed the end exactly when no call returned it
// and the session does not already know, in the transaction that records it.
func TestAnEndIsOwedOnceToTheSessionThatDoesNotKnowIt(t *testing.T) {
	database := testdbfixture.Open(t, "process-runs.db")
	testdbseed.InsertSession(t, database, "chat", testdbseed.DefaultProjectID)
	testdbseed.InsertChildSession(t, database, "worker", "chat")
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

	type owes struct{ owed, startsTurn bool }
	ends := []struct {
		name string
		end  processruns.End
		want owes
	}{
		{"exited", processruns.Exited(true), owes{true, true}},
		{"failed", processruns.Exited(false), owes{true, true}},
		{"timed out", processruns.Stopped(processruns.ReasonTimedOut), owes{true, true}},
		{"stopped by a person", processruns.Stopped(processruns.ReasonStoppedByUser), owes{true, false}},
		{"folder detached", processruns.Stopped(processruns.ReasonRootDetached), owes{true, false}},
		{"app closed", processruns.Stopped(processruns.ReasonAppQuit), owes{true, false}},
		{"stopped by the agent", stoppedByAgent(0), owes{}},
		{"stopped by the agent with unshown refusals", stoppedByAgent(1), owes{true, false}},
		{"session ended", processruns.Stopped(processruns.ReasonSessionEnded), owes{}},
		{"never started", processruns.Unavailable(processruns.ReasonLaunchFailed), owes{}},
		{"returned by its call", returned(processruns.Exited(true)), owes{}},
		{"host restarted", processruns.End{SubState: processruns.SubStateLost}, owes{true, false}},
	}
	number := 0
	for _, session := range []string{"chat", "worker"} {
		for _, background := range []string{"never", "at the start", "before the end", "after the end"} {
			for _, tc := range ends {
				if tc.end.Returned && background == "after the end" {
					continue // A call that returned the end never goes to the background.
				}
				t.Run(session+"/"+background+"/"+tc.name, func(t *testing.T) {
					number++
					handle := fmt.Sprintf("run-%d", number)
					first := processruns.New(database, handle+"-boot-1", plainCommand)
					run, err := first.Start(t.Context(), processruns.Start{
						Handle: handle, SessionID: session, Mode: "awaited", Command: "make", StartedAt: at,
						Running: true, Backgrounded: background == "at the start",
					})
					testutil.FailErr(t, "record start", err)
					promote := func() { testutil.FailErr(t, "background", first.Background(t.Context(), run)) }
					if background == "before the end" {
						promote()
					}
					lost := tc.end.SubState == processruns.SubStateLost
					end := tc.end
					end.At = at.Add(time.Minute)
					finish := func() {
						if lost {
							testutil.FailErr(t, "recover", processruns.New(database, handle+"-boot-2", plainCommand).RecoverLost(t.Context()))
							return
						}
						_, err := first.End(t.Context(), run, end)
						testutil.FailErr(t, "record end", err)
					}
					finish()
					if background == "after the end" {
						promote()
					}
					want := tc.want
					want.owed = want.owed && background != "never"
					want.startsTurn = want.owed && want.startsTurn && session == "chat"
					check := func(when string) {
						t.Helper()
						rows, err := owedresults.Open(t.Context(), database, session)
						testutil.FailErr(t, "read owed results", err)
						var got owes
						for _, row := range rows {
							if row.SourceID != handle {
								t.Fatalf("%s: unexpected row %+v", when, row)
							}
							if row.Occurrence != (owedresults.Occurrence{Kind: owedresults.KindProcess, SourceID: handle, Attempt: int64(run.Attempt)}) {
								t.Fatalf("%s: row names %+v", when, row.Occurrence)
							}
							got = owes{true, row.StartsTurn}
						}
						if len(rows) > 1 || got != want {
							t.Fatalf("%s: owed %+v, want %+v", when, rows, want)
						}
					}
					check("first report")
					finish()
					promote()
					check("repeated reports")

					testutil.FailErr(t, "show", db.InTx(t.Context(), database, db.New(database), nil, func(_ *db.Queries, tx *sql.Tx) error {
						_, err := owedresults.CloseSourcesTx(t.Context(), tx, session, owedresults.ClosedByRead, "message",
							map[owedresults.Kind][]string{owedresults.KindProcess: {handle}})
						return err
					}))
					want = owes{}
					finish()
					promote()
					testutil.FailErr(t, "restart", processruns.New(database, handle+"-boot-3", plainCommand).RecoverLost(t.Context()))
					check("reports after it was shown")
				})
			}
		}
	}
}

// A resumed command that ends again is owed again: its session sees two
// reports, also when the app closed between the ends.
func TestAResumedCommandIsOwedForEveryEnd(t *testing.T) {
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	for _, second := range []string{"exits", "is lost"} {
		t.Run("second attempt "+second, func(t *testing.T) {
			database := testdbfixture.Open(t, "process-runs.db")
			testdbseed.InsertSession(t, database, "chat", testdbseed.DefaultProjectID)
			first := processruns.New(database, "boot-1", plainCommand)
			run, err := first.Start(t.Context(), processruns.Start{
				Handle: "run", SessionID: "chat", Mode: "background", Command: "make", StartedAt: at, Running: true, Backgrounded: true,
			})
			testutil.FailErr(t, "record start", err)
			end := processruns.Exited(false)
			end.At = at.Add(time.Minute)
			_, err = first.End(t.Context(), run, end)
			testutil.FailErr(t, "record first end", err)
			_, err = database.ExecContext(t.Context(), `
				INSERT INTO process_runs (handle, attempt, session_id, incarnation, mode, backgrounded, command, started_at, phase)
				SELECT handle, 2, session_id, 'boot-2', mode, backgrounded, command, started_at, 'running' FROM process_runs WHERE handle = 'run'`)
			testutil.FailErr(t, "resume", err)
			resumed := processruns.Run{Handle: "run", Attempt: 2}
			boot := processruns.New(database, "boot-2", plainCommand)
			if second == "exits" {
				succeeded := processruns.Exited(true)
				succeeded.At = at.Add(time.Hour)
				_, err = boot.End(t.Context(), resumed, succeeded)
				testutil.FailErr(t, "record second end", err)
			}
			testutil.FailErr(t, "restart", processruns.New(database, "boot-3", plainCommand).RecoverLost(t.Context()))
			rows, err := owedresults.Open(t.Context(), database, "chat")
			testutil.FailErr(t, "read owed results", err)
			if len(rows) != 2 || rows[0].Attempt != 1 || rows[1].Attempt != 2 {
				t.Fatalf("owed %+v, want both attempts", rows)
			}
		})
	}
}
