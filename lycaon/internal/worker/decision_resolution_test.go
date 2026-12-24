package worker

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/eventoutbox"
	"github.com/lycaon/lycaon/internal/events"
	sessiondecisions "github.com/lycaon/lycaon/internal/session/decisions"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// suspendOnDecision sends a worker that stops with a question, and returns its
// job and its chat.
func suspendOnDecision(t *testing.T, queue *SQLQueue, task api.WorkerTask) (jobID, childID string) {
	t.Helper()
	jobID = sendWorker(t, queue, task)
	claimed, err := queue.ClaimNext(t.Context(), ClaimRequest{ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(t, "claim worker", err)
	childID = openWorkerChat(t, queue, jobID)
	testutil.FailErr(t, "put decision", sessiondecisions.NewSQL(queue.store.db).Put(t.Context(), api.WorkerDecisionRequest{
		ChildSessionID: childID, WorkerID: jobID, Question: "Choose one", Options: []string{"A", "B"},
	}))
	won, err := queue.Complete(t.Context(), claimed, api.WorkerResult{Status: "needs_decision", Summary: "needs a choice"})
	testutil.FailErr(t, "suspend worker", err)
	if !won {
		t.Fatal("suspension lost its claim")
	}
	testutil.FailErr(t, "ack decision checkpoint", queue.MarkOutcomeDelivered(t.Context(), jobID))
	return jobID, childID
}

func TestSQLDecisionResolverRollsBackEveryWrite(t *testing.T) {
	database := testdbfixture.Open(t, "store.db")
	testdbseed.InsertSession(t, database, "parent-1", testdbseed.DefaultProjectID)
	queue := NewSQLServices(database, 1).Queue
	_, child := suspendOnDecision(t, queue, api.WorkerTask{ParentSessionID: "parent-1", AgentType: "implementer", Prompt: "fixture", Brief: "fixture"})
	decisions := sessiondecisions.NewSQL(database)
	_, err := database.ExecContext(t.Context(), `
		CREATE TRIGGER reject_decision_message BEFORE INSERT ON messages
		BEGIN SELECT RAISE(ABORT, 'reject decision message'); END`)
	testutil.FailErr(t, "create rejecting trigger", err)

	messages := sessionstore.NewSQL(database)
	outbox := eventoutbox.New(database, nil)
	messages.SetEventOutbox(outbox, &events.Publisher{})
	queue.SetEventOutbox(outbox)
	resolver := NewSQLDecisionResolver(messages, queue)
	decision, ok, err := decisions.Get(t.Context(), child)
	testutil.FailErr(t, "get decision", err)
	if !ok {
		t.Fatal("decision missing before resolution")
	}
	err = resolver.Resolve(t.Context(), decision, api.Message{
		Role: api.MessageRoleUser, Content: "Decision: A",
	})
	if err == nil {
		t.Fatal("resolution succeeded despite transcript failure")
	}
	var jobs int
	testutil.FailErr(t, "count jobs", database.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM worker_jobs`).Scan(&jobs))
	if jobs != 1 {
		t.Fatalf("worker jobs = %d want 1", jobs)
	}
	if _, ok, getErr := decisions.Get(t.Context(), child); getErr != nil || !ok {
		t.Fatalf("decision after rollback: ok=%v err=%v", ok, getErr)
	}
}

func TestSQLDecisionResolverRequeuesSameWorkerWithBranchContinuity(t *testing.T) {
	database := testdbfixture.Open(t, "store.db")
	testdbseed.InsertSession(t, database, "parent-1", testdbseed.DefaultProjectID)

	queue := NewSQLServices(database, 1).Queue
	_, child := suspendOnDecision(t, queue, api.WorkerTask{
		ID: "job-1", ParentSessionID: "parent-1", AgentType: "implementer",
		Prompt: "fixture", Brief: "fixture", OverlayID: "job-1",
	})
	workspaceRoot := filepath.Join(testbaseline.DataDir(t, database), "worker-branches", "job-1")
	baseline := testbaseline.Durable(t, "root", database, "job-1", t.TempDir())
	bound, err := queue.store.SetWorkerWorkspace(t.Context(), "job-1", workspaceRoot, baseline)
	testutil.FailErr(t, "bind worker workspace", err)
	if !bound {
		t.Fatal("workspace bind lost unexpectedly")
	}
	_, err = database.ExecContext(t.Context(), `
		UPDATE worker_jobs SET tool_loops_used = 5, tool_calls_used = 17 WHERE id = 'job-1'`)
	testutil.FailErr(t, "seed durable worker progress", err)

	decisions := sessiondecisions.NewSQL(database)
	decision, ok, err := decisions.Get(t.Context(), child)
	testutil.FailErr(t, "reload normalized decision", err)
	if !ok {
		t.Fatal("normalized decision missing")
	}
	messages := sessionstore.NewSQL(database)
	outbox := eventoutbox.New(database, nil)
	messages.SetEventOutbox(outbox, &events.Publisher{})
	queue.SetEventOutbox(outbox)

	err = NewSQLDecisionResolver(messages, queue).Resolve(t.Context(), decision, api.Message{
		Role: api.MessageRoleUser, Content: "Decision: A",
	})
	testutil.FailErr(t, "resolve decision", err)
	task, ok := queue.reads.Get("job-1")
	if !ok || task == nil {
		t.Fatal("resumed worker missing")
	}
	if task.Status != api.WorkerStatusPending || task.ChildSessionID != child || task.OverlayID != "job-1" {
		t.Fatalf("resumed worker identity = %+v", task)
	}
	if task.WorkspaceRoot != workspaceRoot || task.WorkspaceBaselinePath != baseline {
		t.Fatalf("resumed branch = root %q baseline %q", task.WorkspaceRoot, task.WorkspaceBaselinePath)
	}
	if task.ToolLoopsUsed != 5 || task.ToolCallsUsed != 17 {
		t.Fatalf("resumed counters = loops %d calls %d", task.ToolLoopsUsed, task.ToolCallsUsed)
	}
	if task.Result != nil || task.CompletedAt != nil {
		t.Fatalf("completed state survived resume: result=%+v completed=%v", task.Result, task.CompletedAt)
	}
	var jobs int
	testutil.FailErr(t, "count jobs", database.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM worker_jobs`).Scan(&jobs))
	if jobs != 1 {
		t.Fatalf("worker jobs = %d want 1", jobs)
	}
	if _, ok, getErr := decisions.Get(t.Context(), child); getErr != nil || ok {
		t.Fatalf("decision after resolution: ok=%v err=%v", ok, getErr)
	}
	var delivered int
	testutil.FailErr(t, "count stale checkpoint deliveries", database.QueryRowContext(
		t.Context(), `SELECT COUNT(*) FROM worker_outcome_deliveries WHERE worker_job_id = 'job-1'`,
	).Scan(&delivered))
	if delivered != 0 {
		t.Fatalf("stale checkpoint deliveries = %d want 0", delivered)
	}
}

func TestSQLDecisionResolverRequiresSharedDatabase(t *testing.T) {
	database := testdbfixture.Open(t, "workers.db")
	otherDatabase := testdbfixture.Open(t, "messages.db")
	messages := sessionstore.NewSQL(database)
	queue := NewSQLServices(database, 1).Queue
	for name, resolver := range map[string]*SQLDecisionResolver{
		"missing repositories": NewSQLDecisionResolver(nil, queue),
		"missing queue":        NewSQLDecisionResolver(messages, nil),
		"different database":   NewSQLDecisionResolver(sessionstore.NewSQL(otherDatabase), queue),
	} {
		t.Run(name, func(t *testing.T) {
			err := resolver.Resolve(t.Context(), api.WorkerDecisionRequest{}, api.Message{})
			if err == nil || !strings.Contains(err.Error(), "not configured") {
				t.Fatalf("invalid transaction dependencies = %v", err)
			}
		})
	}
}
