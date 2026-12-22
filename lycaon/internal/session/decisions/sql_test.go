package decisions

import (
	"context"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func seedWorkerJobWithRound(t *testing.T, database *db.Store, jobID, parentSessionID, childSessionID string, ordinal int64) {
	t.Helper()
	ctx := context.Background()
	testdbseed.InsertSession(t, database, parentSessionID, testdbseed.DefaultProjectID)
	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err := database.ExecContext(ctx, `
		INSERT OR IGNORE INTO sessions (
			id, project_id, owner_person_id, parent_session_id, root_session_id,
			posture, status, created_at, activity_at, updated_at, mode
		) VALUES (?, ?, (SELECT id FROM people WHERE role = 'owner'), ?, ?, 'build', 'idle', ?, ?, ?, NULL)`,
		childSessionID, testdbseed.DefaultProjectID, parentSessionID, parentSessionID, now, now, now,
	)
	testutil.FailErr(t, "insert child session", err)
	_, err = database.ExecContext(ctx, `
		INSERT INTO worker_jobs (id, project_id, parent_session_id, child_session_id, agent_type, prompt, brief, created_at)
		VALUES (?, ?, ?, ?, 'implementer', '', '', ?)`,
		jobID, testdbseed.DefaultProjectID, parentSessionID, childSessionID, now,
	)
	testutil.FailErr(t, "insert worker job", err)
	workerID := "worker-" + childSessionID
	_, err = database.ExecContext(ctx, `
		INSERT OR IGNORE INTO workers (
			id, project_id, session_id, child_session_id, name, agent_type, scope_mode,
			operation_id, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, 'implementer', 'read', 'op-seed', ?, ?)`,
		workerID, testdbseed.DefaultProjectID, parentSessionID, childSessionID, workerID, now, now,
	)
	testutil.FailErr(t, "insert worker", err)
	_, err = database.ExecContext(ctx, `
		INSERT INTO worker_rounds (worker_id, ordinal, job_id, execution_target, operation_id, created_at)
		VALUES (?, ?, ?, 'local', 'op-seed', ?)`,
		workerID, ordinal, jobID, now,
	)
	testutil.FailErr(t, "insert worker round", err)
}

func TestSQLSurvivesReconstruction(t *testing.T) {
	database := testdbfixture.Open(t, "store.db")
	seedWorkerJobWithRound(t, database, "job-1", "parent-1", "child-1", 1)

	store := NewSQL(database)
	testutil.FailErr(t, "put decision", store.Put(t.Context(), api.WorkerDecisionRequest{
		ChildSessionID: "child-1", WorkerID: "job-1", Question: "Choose one",
		Options: []string{"A", "B"}, BlockerClass: api.WorkerBlockerDecision,
	}))

	reopened := NewSQL(database)
	decision, ok, err := reopened.Get(t.Context(), "child-1")
	testutil.FailErr(t, "get decision", err)
	if !ok || decision.WorkerID != "job-1" || len(decision.Options) != 2 || decision.DecisionID == "" {
		t.Fatalf("decision = %+v ok=%v", decision, ok)
	}
}

func TestSQLPutGetClear(t *testing.T) {
	ctx := t.Context()
	database := testdbfixture.Open(t, "store.db")
	seedWorkerJobWithRound(t, database, "job-1", "parent-1", "c1", 1)
	s := NewSQL(database)
	if _, ok, err := s.Get(ctx, "c1"); err != nil || ok {
		t.Fatalf("empty store: ok=%v err=%v", ok, err)
	}
	testutil.FailErr(t, "put decision", s.Put(ctx, api.WorkerDecisionRequest{
		ChildSessionID: "c1", WorkerID: "job-1", Question: "Use A or B?", Options: []string{"A", "  ", "B"},
		BlockerClass: api.WorkerBlockerSandbox,
	}))
	d, ok, err := s.Get(ctx, "c1")
	testutil.FailErr(t, "get decision", err)
	if !ok || d.Question != "Use A or B?" || d.WorkerID != "job-1" || len(d.Options) != 2 || d.BlockerClass != api.WorkerBlockerSandbox {
		t.Fatalf("decision = %+v ok = %v", d, ok)
	}
	if err := s.Put(ctx, api.WorkerDecisionRequest{ChildSessionID: "c1", Question: "ignored", Options: []string{"a", "b"}}); err == nil {
		t.Fatal("put without job_id succeeded")
	}
	testutil.FailErr(t, "clear decision", s.Clear(ctx, "c1"))
	if _, ok, err := s.Get(ctx, "c1"); err != nil || ok {
		t.Fatalf("cleared store: ok=%v err=%v", ok, err)
	}
}

func TestSQLAssignsEachJobToOneChild(t *testing.T) {
	ctx := t.Context()
	database := testdbfixture.Open(t, "store.db")
	seedWorkerJobWithRound(t, database, "job-1", "parent-1", "child-1", 1)
	testdbseed.InsertSession(t, database, "child-2", testdbseed.DefaultProjectID)
	s := NewSQL(database)
	testutil.FailErr(t, "put decision", s.Put(ctx, api.WorkerDecisionRequest{
		ChildSessionID: "child-1", WorkerID: "job-1", Question: "Choose", Options: []string{"A", "B"},
	}))
	loaded, ok, err := s.GetByJob(ctx, "job-1")
	if err != nil || !ok || loaded.ChildSessionID != "child-1" || loaded.Options[0] != "A" {
		t.Fatalf("loaded = %+v ok=%v err=%v", loaded, ok, err)
	}
	if err := s.Put(ctx, api.WorkerDecisionRequest{
		ChildSessionID: "child-2", WorkerID: "job-1", Question: "Other",
	}); err == nil {
		t.Fatal("one job was assigned to two children")
	}
}

func TestSQLDecisionRequiresRoundAndCASDelayedClearAndFailsCorrupt(t *testing.T) {
	ctx := t.Context()
	database := testdbfixture.Open(t, "store.db")
	s := NewSQL(database)

	// Control: a job without a worker_rounds row must be rejected (never coalesced to round 0).
	testdbseed.InsertWorkerJob(t, database, "job-no-round", "child-no-round")
	if err := s.Put(ctx, api.WorkerDecisionRequest{
		ChildSessionID: "child-no-round", WorkerID: "job-no-round", Question: "No round?",
		Options: []string{"A"}, BlockerClass: api.WorkerBlockerDecision,
	}); err == nil {
		t.Fatal("put on job without worker_rounds row succeeded, want error")
	}

	seedWorkerJobWithRound(t, database, "job-1", "parent-1", "child-1", 2)
	reqA := api.WorkerDecisionRequest{
		ChildSessionID: "child-1", WorkerID: "job-1", Question: "Ship A or B?",
		Options: []string{"A", "B"}, BlockerClass: api.WorkerBlockerDecision,
	}
	testutil.FailErr(t, "put A", s.Put(ctx, reqA))
	decA, ok, err := s.Get(ctx, "child-1")
	testutil.FailErr(t, "get A", err)
	if !ok || decA.DecisionID == "" {
		t.Fatalf("decA missing DecisionID: %+v ok=%v", decA, ok)
	}
	// Verify actual round (2) was recorded on event_log.
	var evRound int64
	testutil.FailErr(t, "read event round", database.QueryRowContext(ctx,
		`SELECT round FROM event_log WHERE requirement_id = ?`, decA.DecisionID).Scan(&evRound))
	if evRound != 2 {
		t.Fatalf("decision_opened event round = %d, want 2", evRound)
	}

	// Idempotent retry preserves decA.DecisionID and writes no second opened row.
	testutil.FailErr(t, "retry A", s.Put(ctx, reqA))
	retried, ok, err := s.Get(ctx, "child-1")
	testutil.FailErr(t, "get retried A", err)
	if !ok || retried.DecisionID != decA.DecisionID {
		t.Fatalf("retried DecisionID = %q, want %q", retried.DecisionID, decA.DecisionID)
	}

	// Replace A with B: A is cleared, B is opened with retry_of = A.
	reqB := api.WorkerDecisionRequest{
		ChildSessionID: "child-1", WorkerID: "job-1", Question: "Ship C instead?",
		Options: []string{"C", "D"}, BlockerClass: api.WorkerBlockerDecision,
	}
	testutil.FailErr(t, "put B", s.Put(ctx, reqB))
	decB, ok, err := s.Get(ctx, "child-1")
	testutil.FailErr(t, "get B", err)
	if !ok || decB.DecisionID == "" || decB.DecisionID == decA.DecisionID {
		t.Fatalf("decB = %+v, want distinct DecisionID from %q", decB, decA.DecisionID)
	}

	// Delayed clear of A MUST leave B open and return cleared=false.
	clearedA, err := s.ClearDecision(ctx, "child-1", decA.DecisionID)
	testutil.FailErr(t, "delayed clear A", err)
	if clearedA {
		t.Fatal("delayed ClearDecision(A) returned true; must not clear replacement B")
	}
	stillB, ok, err := s.Get(ctx, "child-1")
	testutil.FailErr(t, "get still B", err)
	if !ok || stillB.DecisionID != decB.DecisionID {
		t.Fatalf("after delayed clear A, active = (%+v, %v), want B (%s) still open", stillB, ok, decB.DecisionID)
	}

	// Clear B settles B once; second clear of B is a no-op.
	clearedB, err := s.ClearDecision(ctx, "child-1", decB.DecisionID)
	testutil.FailErr(t, "clear B", err)
	if !clearedB {
		t.Fatal("ClearDecision(B) returned false, want true")
	}
	clearedBAgain, err := s.ClearDecision(ctx, "child-1", decB.DecisionID)
	testutil.FailErr(t, "clear B again", err)
	if clearedBAgain {
		t.Fatal("second ClearDecision(B) returned true, want false")
	}

	// Corrupt active row must fail on ClearDecision and Clear (never silently discarded).
	testutil.FailErr(t, "put C", s.Put(ctx, reqA))
	_, err = database.ExecContext(ctx,
		`UPDATE worker_decisions SET decision_json = '{"worker_id":"wrong-job","child_session_id":"child-1"}' WHERE child_session_id = 'child-1'`)
	testutil.FailErr(t, "corrupt active decision", err)
	if _, err := s.ClearDecision(ctx, "child-1", decA.DecisionID); err == nil {
		t.Fatal("ClearDecision succeeded on corrupt active row, want error")
	}
	if err := s.Clear(ctx, "child-1"); err == nil {
		t.Fatal("Clear succeeded on corrupt active row, want error")
	}
}
