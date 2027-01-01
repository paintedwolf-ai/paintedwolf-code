package watch

import (
	"context"
	"database/sql"
	"slices"
	"testing"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/owedresults"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
)

// A session that watches its command is shown the end once, whether the watch
// or another message shows it first, in a chat and in a worker's session.
func TestAWatchedCommandsEndIsShownOnce(t *testing.T) {
	const handle = "cmd-1"
	for name, owner := range map[string]Owner{"chat": SessionOwner("chat"), "worker": JobOwner("worker", "job")} {
		for _, first := range []string{"watch", "another message", "wait"} {
			t.Run(name+"/"+first, func(t *testing.T) {
				ctx := t.Context()
				database := testdbfixture.Open(t, "watched-commands.db")
				testdbseed.InsertSession(t, database, "chat", testdbseed.DefaultProjectID)
				testdbseed.InsertChildSession(t, database, "worker", "chat")
				testdbseed.InsertWorkerJob(t, database, "job", "worker")
				now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
				store := NewStore(database, testutil.NewFakeClock(now), ProjectRootAuthority(database))
				owner := owner
				owner.ProjectID = testdbseed.DefaultProjectID
				inTx := func(run func(*sql.Tx) error) {
					t.Helper()
					testutil.FailErr(t, "change owed results", db.InTx(ctx, database, db.New(database), nil, func(_ *db.Queries, tx *sql.Tx) error { return run(tx) }))
				}
				showNow := func(handles []string) {
					t.Helper()
					inTx(func(tx *sql.Tx) error {
						_, err := owedresults.CloseSourcesTx(ctx, tx, owner.SessionID, owedresults.ClosedByRead, "message",
							map[owedresults.Kind][]string{owedresults.KindProcess: handles})
						return err
					})
				}
				collect := func() int {
					t.Helper()
					batch, has, err := ReserveCollectBatch(ctx, store, owner, inject.WatchDestination{Key: "request"})
					testutil.FailErr(t, "collect matches", err)
					if has {
						testutil.FailErr(t, "commit matches", CommitCollectBatch(ctx, store, owner.SessionID, batch.DeliveryID))
					}
					return len(batch.Matches)
				}
				registered, err := store.Register(ctx, RegisterRequest{
					Owner: owner, Conditions: []awaitstore.Condition{{Kind: ConditionProcessDone, Handles: []string{handle}}}, ExpiresAt: now.Add(time.Hour),
				})
				testutil.FailErr(t, "register watch", err)
				inTx(func(tx *sql.Tx) error {
					return owedresults.OpenProcessTx(ctx, tx, owner.SessionID, handle, 1, now)
				})
				_, err = store.RecordProcessDone(context.WithoutCancel(ctx), owner.SessionID, ProcessCompletionFact{
					Handle: handle, OccurrenceID: "end", Outcome: awaitstore.OutcomeFailed, Report: "exit_code=1",
				})
				testutil.FailErr(t, "record end", err)

				switch first {
				case "watch":
					if shown := collect(); shown != 1 {
						t.Fatalf("the watch showed %d ends, want 1", shown)
					}
				case "another message":
					showNow([]string{handle})
					if shown := collect(); shown != 0 {
						t.Fatalf("the watch showed a known end again: %d", shown)
					}
				case "wait":
					selected, err := store.SelectOrPark(ctx, SelectRequest{Owner: owner, Handles: []string{registered.Handle}})
					testutil.FailErr(t, "wait on the watch", err)
					commands := WinnerCommands(selected.Winner.Report)
					if !slices.Equal(commands, []string{handle}) {
						t.Fatalf("the wait's end shows %v, want %s", commands, handle)
					}
					showNow(commands)
				}
				if owed, err := owedresults.Open(ctx, database, owner.SessionID); err != nil || len(owed) != 0 {
					t.Fatalf("a shown end is still owed: %+v, %v", owed, err)
				}
			})
		}
	}
}

// Every way that closes a command's end settles the watch the command was handed
// off with, but not while a later end of the same command is still owed.
func TestAClosedEndSettlesTheHandedOffWatch(t *testing.T) {
	for name, closeEnd := range map[string]func(context.Context, *db.Store, string, owedresults.Occurrence) error{
		"a message shows it": func(ctx context.Context, database *db.Store, sessionID string, end owedresults.Occurrence) error {
			return db.InTx(ctx, database, db.New(database), nil, func(_ *db.Queries, tx *sql.Tx) error {
				_, err := owedresults.CloseTx(ctx, tx, sessionID, owedresults.ClosedByOpening, "message", []owedresults.Occurrence{end})
				return err
			})
		},
		"its source is gone": func(ctx context.Context, database *db.Store, sessionID string, end owedresults.Occurrence) error {
			return owedresults.CloseGone(ctx, database, sessionID, end)
		},
	} {
		t.Run(name, func(t *testing.T) { closedEndSettlesTheWatch(t, closeEnd) })
	}
}

func closedEndSettlesTheWatch(t *testing.T, closeEnd func(context.Context, *db.Store, string, owedresults.Occurrence) error) {
	t.Helper()
	const handle = "cmd-1"
	ctx := t.Context()
	database := testdbfixture.Open(t, "handed-off-commands.db")
	testdbseed.InsertSession(t, database, "chat", testdbseed.DefaultProjectID)
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	store := NewStore(database, testutil.NewFakeClock(now), ProjectRootAuthority(database))
	owner := SessionOwner("chat")
	owner.ProjectID = testdbseed.DefaultProjectID
	inTx := func(run func(*sql.Tx) error) {
		t.Helper()
		testutil.FailErr(t, "change owed results", db.InTx(ctx, database, db.New(database), nil, func(_ *db.Queries, tx *sql.Tx) error { return run(tx) }))
	}
	handoff, err := store.HandoffDerivedCommand(ctx, owner, Authority{}, handle, 0)
	testutil.FailErr(t, "hand off command", err)
	for attempt := range int64(2) {
		inTx(func(tx *sql.Tx) error {
			return owedresults.OpenProcessTx(ctx, tx, owner.SessionID, handle, attempt+1, now)
		})
	}
	_, err = store.RecordProcessDone(ctx, owner.SessionID, ProcessCompletionFact{Handle: handle, OccurrenceID: "end", Outcome: awaitstore.OutcomeSatisfied})
	testutil.FailErr(t, "record end", err)
	for attempt, pending := range []int{1, 0} {
		testutil.FailErr(t, "close the end", closeEnd(ctx, database, owner.SessionID, owedresults.Occurrence{Kind: owedresults.KindProcess, SourceID: handle, Attempt: int64(attempt) + 1}))
		view, err := store.Inspect(ctx, owner, handoff.WatchHandle)
		testutil.FailErr(t, "inspect watch", err)
		if view.PendingMatches != pending {
			t.Fatalf("after attempt %d was closed the watch has %d ends to tell, want %d", attempt+1, view.PendingMatches, pending)
		}
	}
}
