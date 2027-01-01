package progressclosure_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/owedresults/owedtest"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/session/progressclosure"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/reporting"
	"github.com/lycaon/lycaon/internal/workerrecords"
)

type ackFixture struct {
	sqlDB   *db.Store
	records *workerrecords.Store
	store   *progress.SQLStore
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
	store := progress.NewSQLStore(sqlDB, repos)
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

func (f *ackFixture) seedRows(t *testing.T, specs ...progress.RowSpec) progress.Snapshot {
	t.Helper()
	out, err := f.store.Apply(t.Context(), "session", progress.Mutation{Replace: specs}, progress.ApplyOptions{})
	testutil.FailErr(t, "apply seed", err)
	return out.Snapshot
}

func TestWorkerAcknowledgementDoesNotRequireClosingUnfinishedRows(t *testing.T) {
	f := newAckFixture(t)
	f.seedRows(t,
		progress.RowSpec{Label: "Survey", State: "done"},
		progress.RowSpec{Label: "Implement"},
		progress.RowSpec{Label: "Verify"},
	)
	_, handle := f.seedWorkerResult(t, "session", "scout", "job-1")

	handler := reporting.ProgressHandler(f.store, f.closure)
	out := &tools.ToolInvocationOut{}
	body, err := handler(t.Context(), map[string]any{
		"acknowledge_results": []any{handle},
	}, tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "session"},
		Effects:  tools.InvocationEffects{Out: out},
	})
	testutil.FailErr(t, "acknowledge result", err)
	if out.Facts.WorkflowAdvanced == nil || !*out.Facts.WorkflowAdvanced {
		t.Fatal("result acknowledgement did not publish workflow advancement")
	}

	var result progress.UpdateReceipt
	testutil.FailErr(t, "decode result", json.Unmarshal([]byte(body), &result))
	if result.Status != "unchanged" || !slices.Equal(result.AcknowledgedResults, []string{handle}) || len(result.ChangedRows) != 0 || len(result.OpenRows) != 2 {
		t.Fatalf("acknowledgement result = %+v", result)
	}
	if len(f.waiting(t)) != 0 {
		t.Fatalf("unaccounted handles remained: %v", f.waiting(t))
	}
}

func TestAcknowledgeResultsResolvesOpenClosedAndRejectsForeign(t *testing.T) {
	f := newAckFixture(t)
	f.seedRows(t, progress.RowSpec{Label: "Deliver"})
	workerID, handle := f.seedWorkerResult(t, "session", "fixer", "job-1")
	_, foreignHandle := f.seedWorkerResult(t, "foreign", "foreigner", "job-foreign")

	handler := reporting.ProgressHandler(f.store, f.closure)
	_, err := handler(t.Context(), map[string]any{
		"acknowledge_results": []any{foreignHandle},
	}, tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: "session"}})
	var reject *toolrejection.ToolReject
	if !errors.As(err, &reject) || reject.Code != policycode.ProgressResultHandleUnknown {
		t.Fatalf("foreign handle err = %v, want PROGRESS_RESULT_HANDLE_UNKNOWN", err)
	}

	_, err = handler(t.Context(), map[string]any{
		"acknowledge_results": []any{handle},
	}, tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: "session"}})
	testutil.FailErr(t, "acknowledge open worker", err)

	_, err = f.records.Close(t.Context(), f.coord, workerrecords.Op{ID: "close-fixer"}, workerID, "settled")
	testutil.FailErr(t, "close worker", err)

	// Idempotent retry after the worker closes still resolves and succeeds.
	body, err := handler(t.Context(), map[string]any{
		"acknowledge_results": []any{handle},
	}, tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: "session"}})
	testutil.FailErr(t, "idempotent acknowledge after close", err)
	var result progress.UpdateReceipt
	testutil.FailErr(t, "decode idempotent result", json.Unmarshal([]byte(body), &result))
	if !slices.Equal(result.AcknowledgedResults, []string{handle}) {
		t.Fatalf("acknowledged_results after close = %v, want [%s]", result.AcknowledgedResults, handle)
	}
}

func TestPartialAcknowledgementKeepsUnacknowledgedSiblingLatched(t *testing.T) {
	f := newAckFixture(t)
	before := f.seedRows(t, progress.RowSpec{Label: "Deliver"}, progress.RowSpec{Label: "Verify"})
	_, h1 := f.seedWorkerResult(t, "session", "fixer", "job-1")
	_, h2 := f.seedWorkerResult(t, "session", "verifier", "job-2")

	handler := reporting.ProgressHandler(f.store, f.closure)
	body, err := handler(t.Context(), map[string]any{
		"update":              []any{map[string]any{"id": before.Rows[0].ID, "state": "done"}},
		"acknowledge_results": []any{h1},
	}, tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: "session"}})
	testutil.FailErr(t, "close one deliverable and ack one handle", err)

	var result progress.UpdateReceipt
	testutil.FailErr(t, "decode result", json.Unmarshal([]byte(body), &result))
	if result.Status != "updated" || len(result.ChangedRows) != 1 || result.ChangedRows[0].ID != "p1" || len(result.OpenRows) != 1 || len(result.UnaccountedResults) != 1 || !slices.Equal(result.AcknowledgedResults, []string{h1}) {
		t.Fatalf("result = %+v", result)
	}
	if got := f.waiting(t); !slices.Equal(got, []string{h2}) {
		t.Fatalf("remaining unaccounted handles = %v, want [%s]", got, h2)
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
	before := f.seedRows(t, progress.RowSpec{Label: "Deliver"})
	workerID, handle := f.seedWorkerResult(t, "session", "fixer", "job-1")
	fault := &failingAccounts{Accounts: f.records, err: errors.New("injected accounting failure")}
	f.closure = progressclosure.New(fault)

	var beforeTranscript int
	testutil.FailErr(t, "count transcript before", f.sqlDB.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM messages WHERE session_id = 'session'`).Scan(&beforeTranscript))

	handler := reporting.ProgressHandler(f.store, f.closure)
	_, err := handler(t.Context(), map[string]any{
		"add":                 []any{map[string]any{"label": "Follow-up"}},
		"acknowledge_results": []any{handle},
	}, tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: "session"}})
	if err == nil {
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
		t.Fatalf("latch cleared despite rollback: %v", got)
	}

	// Clearing the fault lets the exact retry commit cleanly without duplicating the added row.
	fault.err = nil
	_, err = handler(t.Context(), map[string]any{
		"add":                 []any{map[string]any{"label": "Follow-up"}},
		"acknowledge_results": []any{handle},
	}, tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: "session"}})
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
