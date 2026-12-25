package watch

import (
	"database/sql"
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

// A session is shown a finish once, whether its watch or another message shows
// it first, in a chat and in a worker's session.
func TestAWatchedFinishIsShownOnce(t *testing.T) {
	const source = "source"
	finishes := map[owedresults.Kind]MatchInput{
		owedresults.KindProcess:        {SourceKind: ConditionProcessDone, Evidence: map[string]any{"handle": source}},
		owedresults.KindWorkerResult:   {SourceKind: "next_worker_done", Evidence: map[string]any{"job_id": source}},
		owedresults.KindWorkerQuestion: {SourceKind: "worker_decision_needed", Evidence: map[string]any{"job_id": source}},
		owedresults.KindScan:           {SourceKind: "scan_done", Evidence: map[string]any{"scan_id": source}},
	}
	for name, owner := range map[string]Owner{"chat": SessionOwner("chat"), "worker": JobOwner("worker", "job")} {
		for kind, finish := range finishes {
			for _, watchFirst := range []bool{true, false} {
				order := "/message first"
				if watchFirst {
					order = "/watch first"
				}
				t.Run(name+"/"+string(kind)+order, func(t *testing.T) {
					ctx := t.Context()
					database := testdbfixture.Open(t, "watched-finishes.db")
					testdbseed.InsertSession(t, database, "chat", testdbseed.DefaultProjectID)
					testdbseed.InsertChildSession(t, database, "worker", "chat")
					testdbseed.InsertWorkerJob(t, database, "job", "worker")
					now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
					store := NewStore(database, testutil.NewFakeClock(now), ProjectRootAuthority(database))
					owner := owner
					owner.ProjectID = testdbseed.DefaultProjectID
					inTx := func(run func(*sql.Tx) error) {
						t.Helper()
						testutil.FailErr(t, "change owed results", db.InTx(ctx, database, db.New(database), nil,
							func(_ *db.Queries, tx *sql.Tx) error { return run(tx) }))
					}

					registered, err := store.Register(ctx, RegisterRequest{
						Owner: owner, ExpiresAt: now.Add(time.Hour),
						Conditions: []awaitstore.Condition{{Kind: ConditionProcessDone, Handles: []string{source}}},
					})
					testutil.FailErr(t, "register watch", err)
					inTx(func(tx *sql.Tx) error {
						if kind == owedresults.KindProcess {
							return owedresults.OpenProcessTx(ctx, tx, owner.SessionID, source, 1, now)
						}
						return owedresults.OpenTx(ctx, tx, owner.SessionID, owedresults.Occurrence{Kind: kind, SourceID: source}, now)
					})
					input := finish
					input.OccurrenceID, input.Outcome = "end", "complete"
					_, recorded, err := store.RecordMatch(ctx, registered.WatchID, input, nil)
					testutil.FailErr(t, "record finish", err)
					if !recorded {
						t.Fatal("the watch did not record the finish")
					}

					want := 1
					if !watchFirst {
						want = 0
						inTx(func(tx *sql.Tx) error {
							_, err := owedresults.CloseSourcesTx(ctx, tx, owner.SessionID, owedresults.ClosedByRead, "message",
								map[owedresults.Kind][]string{kind: {source}})
							return err
						})
					}
					batch, reserved, err := ReserveCollectBatch(ctx, store, owner, inject.WatchDestination{Key: "request"})
					testutil.FailErr(t, "collect matches", err)
					if reserved {
						testutil.FailErr(t, "commit matches", CommitCollectBatch(ctx, store, owner.SessionID, batch.DeliveryID))
					}
					if len(batch.Matches) != want {
						t.Fatalf("the watch showed %d finishes, want %d", len(batch.Matches), want)
					}
					if owed, err := owedresults.Open(ctx, database, owner.SessionID); err != nil || len(owed) != 0 {
						t.Fatalf("a shown finish is still owed: %+v, %v", owed, err)
					}
				})
			}
		}
	}
}
