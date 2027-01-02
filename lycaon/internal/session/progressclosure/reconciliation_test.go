package progressclosure_test

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/owedresults/owedtest"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/progress/progresstest"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/session/progressclosure"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerrecords"
)

type ackFixture struct {
	sqlDB   *db.Store
	records *workerrecords.Store
	store   *progresstest.Store
	closure *progressclosure.Service
	coord   workerrecords.Actor
}

func newAckFixture(t *testing.T) *ackFixture {
	t.Helper()
	sqlDB := testdbfixture.Open(t, "progressclosure.db")
	testdbseed.InsertSession(t, sqlDB, "session", testdbseed.DefaultProjectID)
	testdbseed.InsertSession(t, sqlDB, "foreign", testdbseed.DefaultProjectID)
	testdbseed.InsertWorkflowRun(t, sqlDB, "run-session", "session", testdbseed.DefaultProjectID)
	testdbseed.InsertWorkflowRun(t, sqlDB, "run-foreign", "foreign", testdbseed.DefaultProjectID)

	records := workerrecords.New(sqlDB)
	repos := sessionstore.NewSQL(sqlDB)
	store := progresstest.Over(sqlDB, progress.NewSQLStore(sqlDB, repos))
	closure := progressclosure.New(records)

	return &ackFixture{
		sqlDB:   sqlDB,
		records: records,
		store:   store,
		closure: closure,
		coord:   workerrecords.Actor{SessionID: "session", Role: workerrecords.RoleCoordinator, PrincipalID: "session"},
	}
}

// seedWorkerResult finishes job as a round of the session's worker.
func (f *ackFixture) seedWorkerResult(t *testing.T, session, worker, job string) (string, string) {
	t.Helper()
	finished := owedtest.Finish(t, f.sqlDB, session, worker, job)
	return finished.WorkerID, finished.Handle
}

// waiting lists the results the session's checklist waits for, by handle.
func (f *ackFixture) waiting(t *testing.T) []string {
	t.Helper()
	waiting, err := f.closure.Reconciliation(t.Context(), "session")
	testutil.FailErr(t, "read the results the checklist waits for", err)
	return handles(waiting)
}

func handles(waiting *progress.Reconciliation) []string {
	if waiting == nil {
		return nil
	}
	out := make([]string, len(waiting.Unaccounted))
	for i, result := range waiting.Unaccounted {
		out[i] = result.Handle
	}
	slices.Sort(out)
	return out
}

func (f *ackFixture) seedRows(t *testing.T, specs ...progresstest.Item) progress.Snapshot {
	t.Helper()
	out, err := f.store.Apply(t.Context(), "session", progresstest.Edit{Replace: specs}, progresstest.Turn{})
	testutil.FailErr(t, "apply seed", err)
	return out.Snapshot
}

func TestAResultIsAcknowledgedAfterItsWorkerCloses(t *testing.T) {
	f := newAckFixture(t)
	f.seedRows(t, progresstest.Item{Label: "Deliver"})
	workerID, handle := f.seedWorkerResult(t, "session", "fixer", "job-1")
	_, err := f.records.Close(t.Context(), f.coord, workerrecords.Op{ID: "close-fixer"}, workerID, "settled")
	testutil.FailErr(t, "close worker", err)
	_, err = f.commitRows(t, "closed", acknowledgement(handle))
	testutil.FailErr(t, "acknowledge a closed worker's result", err)
	if got := f.waiting(t); len(got) != 0 {
		t.Fatalf("still unaccounted: %v", got)
	}
}

type failingAccounts struct {
	progressclosure.Accounts
	err error
}

func (a *failingAccounts) AccountJobsTx(ctx context.Context, tx *sql.Tx, jobIDs []string) error {
	if a.err != nil {
		return a.err
	}
	return a.Accounts.AccountJobsTx(ctx, tx, jobIDs)
}

func TestSingleTxRollbackAcrossRowsTranscriptAndWorkerDisposition(t *testing.T) {
	f := newAckFixture(t)
	before := f.seedRows(t, progresstest.Item{Label: "Deliver"})
	workerID, handle := f.seedWorkerResult(t, "session", "fixer", "job-1")
	fault := &failingAccounts{Accounts: f.records, err: errors.New("injected accounting failure")}
	f.closure = progressclosure.New(fault)

	var beforeTranscript int
	testutil.FailErr(t, "count transcript before", f.sqlDB.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM messages WHERE session_id = 'session'`).Scan(&beforeTranscript))

	id, err := f.store.MintItem(t.Context(), "session")
	testutil.FailErr(t, "number item", err)
	rows := []recordrelations.WriteRequest{{
		Relation: recordrelations.Plan, Service: "plan", Op: recordrelations.RequestInsert, ID: id,
		Values: map[string]any{"id": id, "label": "Follow-up", "state": "pending"}, Settles: recordrelations.SettleCommit,
	}, acknowledgement(handle)}
	if _, err := f.commitRows(t, "faulty", rows...); err == nil {
		t.Fatal("expected injected accounting error")
	}

	after, err := f.store.Snapshot(t.Context(), "session")
	testutil.FailErr(t, "snapshot after failed commit", err)
	if len(after.Rows) != 1 || after.DocumentVersion() != before.DocumentVersion() {
		t.Fatalf("rows half-committed on accounting failure: %+v", after)
	}
	var afterTranscript int
	testutil.FailErr(t, "count transcript after", f.sqlDB.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM messages WHERE session_id = 'session'`).Scan(&afterTranscript))
	if afterTranscript != beforeTranscript {
		t.Fatalf("transcript rows = %d, want %d", afterTranscript, beforeTranscript)
	}
	disps, err := f.records.Dispositions(t.Context(), f.coord, workerID)
	testutil.FailErr(t, "dispositions after rollback", err)
	if len(disps) != 0 {
		t.Fatalf("dispositions after rollback = %+v, want empty", disps)
	}
	if got := f.waiting(t); !slices.Equal(got, []string{handle}) {
		t.Fatalf("after the rollback the checklist waits for %v", got)
	}

	// Clearing the fault lets the exact retry commit cleanly without duplicating the added row.
	fault.err = nil
	_, err = f.commitRows(t, "retry", rows...)
	testutil.FailErr(t, "retry after rollback", err)

	committed, err := f.store.Snapshot(t.Context(), "session")
	testutil.FailErr(t, "snapshot after retry", err)
	if len(committed.Rows) != 2 || committed.Rows[1].ID != "p2" {
		t.Fatalf("rows after retry = %+v, want [p1 p2]", committed.Rows)
	}
	if got := f.waiting(t); len(got) != 0 {
		t.Fatalf("unaccounted handles after retry = %v, want empty", got)
	}
}
