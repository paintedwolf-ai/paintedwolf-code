package progressclosure_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator/guard"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/progress/progresstest"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/session/progressclosure"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/oartest"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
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
	closure.SetProgress(store)
	closure.SetNames(records)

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
	_, err = f.sqlDB.ExecContext(t.Context(), `INSERT INTO worker_results (id, worker_job_id, status, created_at) VALUES (?, ?, 'complete', ?)`,
		handle, jobID, now)
	testutil.FailErr(t, "insert result "+handle, err)

	_, err = db.New(f.sqlDB).SettleWorkerRoundByJob(t.Context(), db.SettleWorkerRoundByJobParams{
		SettledAt: db.NullString(now), CheckpointID: "", JobID: jobID,
	})
	testutil.FailErr(t, "settle round "+jobID, err)
	return w.WorkerID, handle
}

func unaccountedHandles(closure *progressclosure.Service, session string) []string {
	items := progresstest.Unaccounted(closure, session)
	out := make([]string, len(items))
	for i, item := range items {
		out[i] = item.Handle
	}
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
	workerID, handle := f.seedWorkerResult(t, "session", "fixer", "child-1", "job-1")
	f.closure.Arm(t.Context(), "session", "job-1")
	_, err := f.records.Close(t.Context(), f.coord, workerrecords.Op{ID: "close-fixer"}, workerID, "settled")
	testutil.FailErr(t, "close worker", err)
	_, err = f.commitRows(t, "closed", acknowledgement(handle))
	testutil.FailErr(t, "acknowledge a closed worker's result", err)
	if got := unaccountedHandles(f.closure, "session"); len(got) != 0 {
		t.Fatalf("still unaccounted: %v", got)
	}
}

func TestUnsettledJobDoesNotAdvertiseAnAcknowledgementHandle(t *testing.T) {
	f := newAckFixture(t)
	progresstest.SeedRows(t, f.store, "session", progresstest.Item{Label: "Deliver"})
	f.closure.Arm(t.Context(), "session", "job-without-a-settled-round")
	if _, armed := f.closure.Baseline("session"); armed {
		t.Fatal("unsettled job armed the progress gate")
	}
	if got := progresstest.Unaccounted(f.closure, "session"); len(got) != 0 {
		t.Fatalf("unsettled job exposed result handles: %+v", got)
	}
}

type failingAccounts struct {
	inner progressclosure.Accounts
	err   error
}

func (a *failingAccounts) ResolveResultForAckTx(ctx context.Context, tx *sql.Tx, actor workerrecords.Actor, resultID string) (workerrecords.ResultRef, error) {
	return a.inner.ResolveResultForAckTx(ctx, tx, actor, resultID)
}

func (a *failingAccounts) AccountJobsTx(ctx context.Context, tx *sql.Tx, jobIDs []string) error {
	if a.err != nil {
		return a.err
	}
	return a.inner.AccountJobsTx(ctx, tx, jobIDs)
}

func TestSingleTxRollbackAcrossRowsTranscriptAndWorkerDisposition(t *testing.T) {
	f := newAckFixture(t)
	before := f.seedRows(t, progresstest.Item{Label: "Deliver"})
	workerID, handle := f.seedWorkerResult(t, "session", "fixer", "child-1", "job-1")
	fault := &failingAccounts{inner: f.records, err: errors.New("injected accounting failure")}
	f.closure = progressclosure.New(fault)
	f.closure.SetProgress(f.store)
	f.closure.SetNames(f.records)
	f.closure.Arm(t.Context(), "session", "job-1")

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
	if got := unaccountedHandles(f.closure, "session"); !slices.Equal(got, []string{handle}) {
		t.Fatalf("latch cleared despite rollback: %v", got)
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
	if got := unaccountedHandles(f.closure, "session"); len(got) != 0 {
		t.Fatalf("unaccounted handles after retry = %v, want empty", got)
	}
}

func TestReleaseDropsAccountedFinishes(t *testing.T) {
	f := newAckFixture(t)
	f.seedRows(t, progresstest.Item{Label: "Deliver"})
	_, h1 := f.seedWorkerResult(t, "session", "fixer", "child-1", "job-1")
	_, h2 := f.seedWorkerResult(t, "session", "docs", "child-2", "job-2")
	f.closure.Arm(t.Context(), "session", "job-1")
	f.closure.Arm(t.Context(), "session", "job-2")
	if got := unaccountedHandles(f.closure, "session"); !slices.Equal(got, []string{h2, h1}) && !slices.Equal(got, []string{h1, h2}) {
		t.Fatalf("initial unaccounted = %v", got)
	}
	f.closure.Release("session", []string{"job-1"})
	if got := unaccountedHandles(f.closure, "session"); !slices.Equal(got, []string{h2}) {
		t.Fatalf("after release = %v, want [%s]", got, h2)
	}
	f.closure.Release("session", []string{"job-2"})
	if got := unaccountedHandles(f.closure, "session"); len(got) != 0 {
		t.Fatalf("latch kept after last release: %v", got)
	}
}

func TestArmIgnoresAccountedResultAndAdmitsStart(t *testing.T) {
	f := newAckFixture(t)
	f.seedRows(t, progresstest.Item{Label: "Deliver"})
	_, h1 := f.seedWorkerResult(t, "session", "fixer", "child-1", "job-1")
	_, h2 := f.seedWorkerResult(t, "session", "verifier", "child-2", "job-2")
	f.closure.Arm(t.Context(), "session", "job-1")

	_, err := f.commitRows(t, "first", acknowledgement(h1))
	testutil.FailErr(t, "acknowledge accounted result", err)
	if got := unaccountedHandles(f.closure, "session"); len(got) != 0 {
		t.Fatalf("unaccounted handles after acknowledgement = %v, want empty", got)
	}

	// Re-arming an already-accounted job leaves the latch unarmed and admits a start.
	f.closure.Arm(t.Context(), "session", "job-1")
	if got := unaccountedHandles(f.closure, "session"); len(got) != 0 {
		t.Fatalf("unaccounted handles after re-arming accounted job = %v, want empty", got)
	}
	pipeline := oartest.NewCoordinatorGuardPipeline(t)
	if pipeline == nil {
		t.Fatal("stock progress guard rules failed to load")
	}
	baseline, armed := f.closure.Baseline("session")
	if armed {
		t.Fatalf("accounted job re-armed closure baseline: %+v", baseline)
	}
	facts := oar.NewGuardContext()
	guard.ObserveProgressReconciliationBeforeDispatch(&api.Session{ID: "session"}, 1, "instruct_worker", baseline, armed, facts)
	res, err := pipeline.EvaluateBlock(t.Context(), oar.AnchorCoordinatorPreInvoke, facts)
	testutil.FailErr(t, "evaluate guard after accounted re-arm", err)
	if res != nil && res.Decision != nil {
		t.Fatalf("guard blocked start after accounted re-arm: %s", res.Decision.Code)
	}

	// An unaccounted job still latches and blocks a start.
	f.closure.Arm(t.Context(), "session", "job-2")
	if got := unaccountedHandles(f.closure, "session"); !slices.Equal(got, []string{h2}) {
		t.Fatalf("unaccounted handles after arming unaccounted job = %v, want [%s]", got, h2)
	}
	baseline, armed = f.closure.Baseline("session")
	if !armed {
		t.Fatal("unaccounted job did not arm closure baseline")
	}
	facts = oar.NewGuardContext()
	guard.ObserveProgressReconciliationBeforeDispatch(&api.Session{ID: "session"}, 1, "instruct_worker", baseline, armed, facts)
	res, err = pipeline.EvaluateBlock(t.Context(), oar.AnchorCoordinatorPreInvoke, facts)
	testutil.FailErr(t, "evaluate guard for unaccounted job", err)
	if res == nil || res.Decision == nil || res.Decision.Code != policycode.ProgressReconciliationRequired {
		t.Fatalf("guard decision for unaccounted job = %+v, want %s", res, policycode.ProgressReconciliationRequired)
	}
}
