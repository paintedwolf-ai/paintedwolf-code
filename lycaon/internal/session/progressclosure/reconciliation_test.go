package progressclosure_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/progress/progresstest"
	"github.com/lycaon/lycaon/internal/session/progressclosure"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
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

func (f *ackFixture) seedWorkerResult(t *testing.T, rootSession, name, childSession, jobID string) (string, string) {
	t.Helper()
	return f.seedWorkerResultWithJSON(t, rootSession, name, childSession, jobID, `{"status":"complete","summary":"finished work"}`, true)
}

func (f *ackFixture) seedWorkerResultWithJSON(t *testing.T, rootSession, name, childSession, jobID, resultJSON string, present bool) (string, string) {
	t.Helper()
	now := timelayout.Format(time.Now().UTC())
	_, err := f.sqlDB.ExecContext(t.Context(), `INSERT INTO sessions (
			id, project_id, owner_person_id, posture, status, parent_session_id, created_at, activity_at, updated_at, root_session_id
		) VALUES (?, ?, (SELECT id FROM people WHERE role = 'owner'), 'build', 'idle', ?, ?, ?, ?, ?)`,
		childSession, testdbseed.DefaultProjectID, rootSession, now, now, now, rootSession)
	testutil.FailErr(t, "insert child session "+childSession, err)

	actor := workerrecords.Actor{SessionID: rootSession, Role: workerrecords.RoleCoordinator, PrincipalID: rootSession}
	w, err := f.records.CreateWorker(t.Context(), actor, workerrecords.Op{ID: "create-" + jobID}, workerrecords.WorkerSpec{
		Name: name, AgentType: "implementer", ScopeMode: workerrecords.ScopeWrite, ChildSessionID: childSession,
	})
	testutil.FailErr(t, "create worker "+name, err)

	_, err = f.sqlDB.ExecContext(t.Context(), `INSERT INTO worker_jobs (
			id, project_id, parent_session_id, child_session_id, agent_type, status, prompt, brief, created_at
		) VALUES (?, ?, ?, ?, 'implementer', 'running', 'prompt', 'brief', ?)`,
		jobID, testdbseed.DefaultProjectID, rootSession, childSession, now)
	testutil.FailErr(t, "insert job "+jobID, err)

	round, err := f.records.AdmitRound(t.Context(), actor, workerrecords.Op{ID: "admit-" + jobID}, w.WorkerID, workerrecords.RoundSpec{
		JobID: jobID, ExecutionTarget: "local",
	})
	testutil.FailErr(t, "admit round "+jobID, err)

	handle := fmt.Sprintf("%s#%d", name, round.Ordinal)
	_, err = f.sqlDB.ExecContext(t.Context(), `INSERT INTO worker_results (id, worker_job_id, status, result_json, created_at) VALUES (?, ?, 'complete', ?, ?)`,
		handle, jobID, resultJSON, now)
	testutil.FailErr(t, "insert result "+handle, err)

	_, err = db.New(f.sqlDB).SettleWorkerRoundByJob(t.Context(), db.SettleWorkerRoundByJobParams{
		SettledAt: db.NullString(now), CheckpointID: "", JobID: jobID,
	})
	testutil.FailErr(t, "settle round "+jobID, err)

	if present {
		_, err = f.sqlDB.ExecContext(t.Context(), `INSERT INTO worker_result_presentations (result_id, notice_id) VALUES (?, ?)`,
			handle, "notice-"+jobID)
		testutil.FailErr(t, "present result "+handle, err)
	}
	return w.WorkerID, handle
}

type updateProgressReply struct {
	Status              string                   `json:"status"`
	DocumentChanged     bool                     `json:"document_changed"`
	StateChanged        bool                     `json:"state_changed"`
	ClosedItemIDs       []string                 `json:"closed_item_ids"`
	AcknowledgedResults []string                 `json:"acknowledged_results"`
	Snapshot            progress.RequestSnapshot `json:"snapshot"`
}

func unaccountedHandles(t *testing.T, closure *progressclosure.Service, session string) []string {
	t.Helper()
	rec, err := closure.Reconciliation(t.Context(), session)
	testutil.FailErr(t, "read reconciliation", err)
	if rec == nil {
		return nil
	}
	out := make([]string, len(rec.Unaccounted))
	for i, item := range rec.Unaccounted {
		out[i] = item.Handle
	}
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
	_, handle := f.seedWorkerResult(t, "session", "scout", "child-1", "job-1")

	handler := reporting.ProgressHandler(f.store, func(_ context.Context, s string) string { return s }, f.closure)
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

	var result updateProgressReply
	testutil.FailErr(t, "decode result", json.Unmarshal([]byte(body), &result))
	if result.Status != "unchanged" || !slices.Equal(result.AcknowledgedResults, []string{handle}) || len(result.Snapshot.Rows) != 3 {
		t.Fatalf("acknowledgement result = %+v", result)
	}
	if len(unaccountedHandles(t, f.closure, "session")) != 0 {
		t.Fatalf("unaccounted handles remained: %v", unaccountedHandles(t, f.closure, "session"))
	}
}

func TestAcknowledgeResultsResolvesOpenClosedAndRejectsForeign(t *testing.T) {
	f := newAckFixture(t)
	f.seedRows(t, progress.RowSpec{Label: "Deliver"})
	workerID, handle := f.seedWorkerResult(t, "session", "fixer", "child-1", "job-1")
	_, foreignHandle := f.seedWorkerResult(t, "foreign", "foreigner", "child-foreign", "job-foreign")

	handler := reporting.ProgressHandler(f.store, func(_ context.Context, s string) string { return s }, f.closure)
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
	var result updateProgressReply
	testutil.FailErr(t, "decode idempotent result", json.Unmarshal([]byte(body), &result))
	if !slices.Equal(result.AcknowledgedResults, []string{handle}) {
		t.Fatalf("acknowledged_results after close = %v, want [%s]", result.AcknowledgedResults, handle)
	}
}

func TestUnpresentedJobDistinguishesRefusalFromNextRequest(t *testing.T) {
	f := newAckFixture(t)
	progresstest.SeedRows(t, f.store, "session", progress.RowSpec{Label: "Deliver"})
	_, handle := f.seedWorkerResultWithJSON(t, "session", "scout", "child-1", "job-unpresented", `{"status":"complete","summary":"done"}`, false)
	presented, err := f.closure.PresentedReconciliation(t.Context(), "session")
	testutil.FailErr(t, "read presented reconciliation", err)
	if presented != nil {
		t.Fatalf("unpresented job owed refusal reconciliation: %+v", presented)
	}
	all, err := f.closure.Reconciliation(t.Context(), "session")
	testutil.FailErr(t, "read full reconciliation", err)
	if all == nil || len(all.Unaccounted) != 1 || all.Unaccounted[0].Handle != handle {
		t.Fatalf("unpresented job missing from notice/next-request reconciliation: %+v", all)
	}
}

func TestPartialAcknowledgementKeepsUnacknowledgedSiblingOwed(t *testing.T) {
	f := newAckFixture(t)
	before := f.seedRows(t, progress.RowSpec{Label: "Deliver"}, progress.RowSpec{Label: "Verify"})
	_, h1 := f.seedWorkerResult(t, "session", "fixer", "child-1", "job-1")
	_, h2 := f.seedWorkerResult(t, "session", "verifier", "child-2", "job-2")

	handler := reporting.ProgressHandler(f.store, func(_ context.Context, s string) string { return s }, f.closure)
	body, err := handler(t.Context(), map[string]any{
		"update":              []any{map[string]any{"id": before.Rows[0].ID, "state": "done"}},
		"acknowledge_results": []any{h1},
	}, tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: "session"}})
	testutil.FailErr(t, "close one deliverable and ack one handle", err)

	var result updateProgressReply
	testutil.FailErr(t, "decode result", json.Unmarshal([]byte(body), &result))
	if result.Status != "updated" || !slices.Equal(result.ClosedItemIDs, []string{"p1"}) || !slices.Equal(result.AcknowledgedResults, []string{h1}) {
		t.Fatalf("result = %+v", result)
	}
	if got := unaccountedHandles(t, f.closure, "session"); !slices.Equal(got, []string{h2}) {
		t.Fatalf("remaining unaccounted handles = %v, want [%s]", got, h2)
	}
}

type failingAccounts struct {
	inner          progressclosure.Accounts
	ackErr         error
	listErr        error
	failListOnCall int
	listCalls      int
}

func (a *failingAccounts) ListUnaccountedSucceededTx(ctx context.Context, tx *sql.Tx, sessionID string) ([]workerrecords.UnaccountedSucceededResult, error) {
	a.listCalls++
	if a.listErr != nil && (a.failListOnCall == 0 || a.listCalls == a.failListOnCall) {
		return nil, a.listErr
	}
	return a.inner.ListUnaccountedSucceededTx(ctx, tx, sessionID)
}

func (a *failingAccounts) ResolveResultForAckTx(ctx context.Context, tx *sql.Tx, actor workerrecords.Actor, resultID string) (workerrecords.ResultRef, error) {
	return a.inner.ResolveResultForAckTx(ctx, tx, actor, resultID)
}

func (a *failingAccounts) AccountJobsTx(ctx context.Context, tx *sql.Tx, jobIDs []string) error {
	if a.ackErr != nil {
		return a.ackErr
	}
	return a.inner.AccountJobsTx(ctx, tx, jobIDs)
}

func TestSingleTxRollbackAcrossRowsTranscriptAndWorkerDisposition(t *testing.T) {
	f := newAckFixture(t)
	before := f.seedRows(t, progress.RowSpec{Label: "Deliver"})
	workerID, handle := f.seedWorkerResult(t, "session", "fixer", "child-1", "job-1")
	fault := &failingAccounts{inner: f.records, ackErr: errors.New("injected accounting failure")}
	f.closure = progressclosure.New(fault)

	var beforeTranscript int
	testutil.FailErr(t, "count transcript before", f.sqlDB.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM messages WHERE session_id = 'session'`).Scan(&beforeTranscript))

	handler := reporting.ProgressHandler(f.store, func(_ context.Context, s string) string { return s }, f.closure)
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
	if got := unaccountedHandles(t, f.closure, "session"); !slices.Equal(got, []string{handle}) {
		t.Fatalf("reconciliation cleared despite rollback: %v", got)
	}

	// Clearing the fault lets the exact retry commit cleanly without duplicating the added row.
	fault.ackErr = nil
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
	if got := unaccountedHandles(t, f.closure, "session"); len(got) != 0 {
		t.Fatalf("unaccounted handles after retry = %v, want empty", got)
	}
}

func TestDamagedResultJSONIsOwedAndClearedByAccounting(t *testing.T) {
	f := newAckFixture(t)
	f.seedRows(t, progress.RowSpec{Label: "Deliver"})
	_, healthyHandle := f.seedWorkerResult(t, "session", "healthy", "child-1", "job-healthy")
	_, damagedHandle := f.seedWorkerResultWithJSON(t, "session", "damaged", "child-2", "job-damaged", `{"status":123}`, true)

	rec, err := f.closure.Reconciliation(t.Context(), "session")
	testutil.FailErr(t, "damaged row must not fail reconciliation", err)
	if rec == nil || len(rec.Unaccounted) != 2 {
		t.Fatalf("reconciliation = %+v, want both healthy and damaged rows", rec)
	}
	foundDamaged := false
	for _, u := range rec.Unaccounted {
		if u.Handle == damagedHandle {
			foundDamaged = true
			if u.Summary != "its report couldn't be read" {
				t.Fatalf("damaged summary = %q, want %q", u.Summary, "its report couldn't be read")
			}
		}
	}
	if !foundDamaged {
		t.Fatalf("damaged handle %q missing from %+v", damagedHandle, rec.Unaccounted)
	}

	handler := reporting.ProgressHandler(f.store, func(_ context.Context, s string) string { return s }, f.closure)
	_, err = handler(t.Context(), map[string]any{
		"acknowledge_results": []any{damagedHandle},
	}, tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: "session"}})
	testutil.FailErr(t, "acknowledge damaged result", err)
	if got := unaccountedHandles(t, f.closure, "session"); !slices.Equal(got, []string{healthyHandle}) {
		t.Fatalf("remaining after acknowledging damaged = %v, want [%s]", got, healthyHandle)
	}
}

func TestReadFailureReturnsError(t *testing.T) {
	f := newAckFixture(t)
	fault := &failingAccounts{inner: f.records, listErr: errors.New("sqlite unavailable")}
	svc := progressclosure.New(fault)
	if _, err := svc.Reconciliation(t.Context(), "session"); err == nil {
		t.Fatal("expected read failure error, got nil")
	}
	if _, err := svc.PresentedReconciliation(t.Context(), "session"); err == nil {
		t.Fatal("expected presented read failure error, got nil")
	}
}

func TestApplyRollsBackPlanAndAccountsWhenReconciliationReadFails(t *testing.T) {
	f := newAckFixture(t)
	before := f.seedRows(t, progress.RowSpec{Label: "Deliver"})
	workerID, handle := f.seedWorkerResult(t, "session", "fixer", "child-1", "job-1")
	fault := &failingAccounts{inner: f.records, listErr: errors.New("reconciliation read failed"), failListOnCall: 2}
	closure := progressclosure.New(fault)

	done := progress.ProgressStateDone
	_, err := f.store.Apply(t.Context(), "session", progress.Mutation{
		Update:             []progress.UpdateRowSpec{{ID: before.Rows[0].ID, State: &done}},
		AcknowledgeResults: []string{handle},
	}, progress.ApplyOptions{PrincipalID: "session", Reconciler: closure})
	if err == nil {
		t.Fatal("expected reconciliation read error from Apply")
	}

	after, snapErr := f.store.Snapshot(t.Context(), "session")
	testutil.FailErr(t, "read snapshot after failed Apply", snapErr)
	if !before.Equal(after) {
		t.Fatalf("plan mutated despite failed reconciliation read: before=%+v after=%+v", before.Rows, after.Rows)
	}
	disps, dispErr := f.records.Dispositions(t.Context(), f.coord, workerID)
	testutil.FailErr(t, "read dispositions after failed Apply", dispErr)
	if len(disps) != 0 {
		t.Fatalf("accounts committed despite failed reconciliation read: %+v", disps)
	}
}

func TestRefusedApplyPreservesOwedResultInSnapshotAndStore(t *testing.T) {
	t.Run("unknown_item_edit", func(t *testing.T) {
		f := newAckFixture(t)
		f.seedRows(t, progress.RowSpec{Label: "Deliver"})
		_, handle := f.seedWorkerResult(t, "session", "fixer", "child-1", "job-1")

		done := progress.ProgressStateDone
		res, err := f.store.Apply(t.Context(), "session", progress.Mutation{
			Update:             []progress.UpdateRowSpec{{ID: "p999", State: &done}},
			AcknowledgeResults: []string{handle},
		}, progress.ApplyOptions{PrincipalID: "session", Reconciler: f.closure})

		var rej *progress.MutationRejection
		if !errors.As(err, &rej) || rej.Code != policycode.ProgressItemNotFound {
			t.Fatalf("Apply err = %v, want PROGRESS_ITEM_NOT_FOUND", err)
		}
		snap, ok := rej.Data["snapshot"].(progress.Snapshot)
		if !ok {
			t.Fatalf("rejection snapshot = %T, want progress.Snapshot", rej.Data["snapshot"])
		}
		if snap.Reconciliation == nil || len(snap.Reconciliation.Unaccounted) != 1 || snap.Reconciliation.Unaccounted[0].Handle != handle {
			t.Fatalf("refusal snapshot reconciliation = %+v, want [%s]", snap.Reconciliation, handle)
		}
		if res.Snapshot.Reconciliation == nil || len(res.Snapshot.Reconciliation.Unaccounted) != 1 || res.Snapshot.Reconciliation.Unaccounted[0].Handle != handle {
			t.Fatalf("result snapshot reconciliation = %+v, want [%s]", res.Snapshot.Reconciliation, handle)
		}
		if got := unaccountedHandles(t, f.closure, "session"); !slices.Equal(got, []string{handle}) {
			t.Fatalf("store unaccounted handles after refusal = %v, want [%s]", got, handle)
		}
	})

	t.Run("refused_verification", func(t *testing.T) {
		f := newAckFixture(t)
		seeded := f.seedRows(t, progress.RowSpec{Label: "Deliver"})
		_, handle := f.seedWorkerResult(t, "session", "fixer", "child-1", "job-1")

		_, err := f.store.Apply(t.Context(), "session", progress.Mutation{
			AcknowledgeResults: []string{handle},
		}, progress.ApplyOptions{
			PrincipalID: "session",
			Reconciler:  f.closure,
			Observation: &progress.VerificationObservation{
				Objective: progress.VerificationObjective{ItemID: seeded.Rows[0].ID},
			},
		})
		if err == nil {
			t.Fatal("expected refused verification error from Apply")
		}
		if got := unaccountedHandles(t, f.closure, "session"); !slices.Equal(got, []string{handle}) {
			t.Fatalf("store unaccounted handles after refused verification = %v, want [%s]", got, handle)
		}
	})
}
