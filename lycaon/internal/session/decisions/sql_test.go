package decisions

import (
	"testing"

	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestSQLSurvivesReconstruction(t *testing.T) {
	database := testdbfixture.Open(t, "store.db")
	testdbseed.InsertWorkerJob(t, database, "job-1", "child-1")

	store := NewSQL(database)
	testutil.FailErr(t, "put decision", store.Put(t.Context(), api.WorkerDecisionRequest{
		ChildSessionID: "child-1", WorkerID: "job-1", Question: "Choose one",
		Options: []string{"A", "B"}, BlockerClass: api.WorkerBlockerDecision,
	}))

	reopened := NewSQL(database)
	decision, ok, err := reopened.Get(t.Context(), "child-1")
	testutil.FailErr(t, "get decision", err)
	if !ok || decision.WorkerID != "job-1" || len(decision.Options) != 2 {
		t.Fatalf("decision = %+v ok=%v", decision, ok)
	}
}

func TestSQLPutGetClear(t *testing.T) {
	ctx := t.Context()
	database := testdbfixture.Open(t, "store.db")
	testdbseed.InsertWorkerJob(t, database, "job-1", "c1")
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
	testdbseed.InsertWorkerJob(t, database, "job-1", "child-1")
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

func TestSQLDecisionIdentityRetryReplacementAndDelayedClear(t *testing.T) {
	ctx := t.Context()
	database := testdbfixture.Open(t, "store.db")
	testdbseed.InsertWorkerJob(t, database, "job-1", "child-1")
	s := NewSQL(database)

	req := api.WorkerDecisionRequest{
		ChildSessionID: "child-1", WorkerID: "job-1", Question: "Ship A or B?",
		Options: []string{"A", "B"}, BlockerClass: api.WorkerBlockerDecision,
	}
	testutil.FailErr(t, "first put", s.Put(ctx, req))
	first, ok, err := s.Get(ctx, "child-1")
	testutil.FailErr(t, "get first", err)
	if !ok || first.DecisionID == "" {
		t.Fatalf("first decision missing DecisionID: %+v ok=%v", first, ok)
	}

	// Idempotent retry must preserve the same decision_id and write no second opened row.
	testutil.FailErr(t, "retry put", s.Put(ctx, req))
	retried, ok, err := s.Get(ctx, "child-1")
	testutil.FailErr(t, "get retried", err)
	if !ok || retried.DecisionID != first.DecisionID {
		t.Fatalf("retried DecisionID = %q, want %q", retried.DecisionID, first.DecisionID)
	}
	var openedCount int
	testutil.FailErr(t, "count opened", database.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM worker_decision_log WHERE transition = 'opened' AND job_id = 'job-1'`).Scan(&openedCount))
	if openedCount != 1 {
		t.Fatalf("opened count after retry = %d, want 1", openedCount)
	}

	// Replacement on the same job clears the first decision and links retry_of.
	req2 := api.WorkerDecisionRequest{
		ChildSessionID: "child-1", WorkerID: "job-1", Question: "Ship C instead?",
		Options: []string{"C", "D"}, BlockerClass: api.WorkerBlockerDecision,
	}
	testutil.FailErr(t, "replacement put", s.Put(ctx, req2))
	second, ok, err := s.Get(ctx, "child-1")
	testutil.FailErr(t, "get second", err)
	if !ok || second.DecisionID == "" || second.DecisionID == first.DecisionID {
		t.Fatalf("replacement DecisionID = %q, want distinct from %q", second.DecisionID, first.DecisionID)
	}
	var retryOf string
	testutil.FailErr(t, "read retry_of", database.QueryRowContext(ctx,
		`SELECT COALESCE(retry_of, '') FROM worker_decision_log WHERE decision_id = ? AND transition = 'opened'`,
		second.DecisionID).Scan(&retryOf))
	if retryOf != first.DecisionID {
		t.Fatalf("retry_of = %q, want %q", retryOf, first.DecisionID)
	}

	// Failed binding (unknown job) rolls back cleanly without modifying active row or ledger.
	if err := s.Put(ctx, api.WorkerDecisionRequest{
		ChildSessionID: "child-1", WorkerID: "job-missing", Question: "Should fail",
		Options: []string{"X"}, BlockerClass: api.WorkerBlockerDecision,
	}); err == nil {
		t.Fatal("put with missing job succeeded, want error")
	}

	// Delayed clear transitions the exact active decision_id to cleared.
	testutil.FailErr(t, "delayed clear", s.Clear(ctx, "child-1"))
	var clearedCount int
	testutil.FailErr(t, "count cleared", database.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM worker_decision_log WHERE decision_id = ? AND transition = 'cleared'`,
		second.DecisionID).Scan(&clearedCount))
	if clearedCount != 1 {
		t.Fatalf("cleared count for %s = %d, want 1", second.DecisionID, clearedCount)
	}
}
