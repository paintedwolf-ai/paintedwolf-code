package worker

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	sessiondecisions "github.com/lycaon/lycaon/internal/session/decisions"
	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestSQLQueueEnqueueReturnsJobID(t *testing.T) {
	sqlDB := testdbfixture.Open(t, "store.db")

	testdbseed.InsertSession(t, sqlDB, "parent-1", testdbseed.DefaultProjectID)
	q := NewSQLServices(sqlDB, 2).Queue
	id, err := q.EnqueueWithProjectID(context.Background(), testdbseed.DefaultProjectID, api.WorkerTask{
		ParentSessionID: "parent-1",
		ProjectID:       testdbseed.DefaultProjectID,
		AgentType:       "implementer",
		Prompt:          "do work",
		Brief:           "Do work",
		ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "q.EnqueueWithProjectID failed", err)
	if id == "" {
		t.Fatal("Enqueue returned empty job id")
	}
	select {
	case <-q.RunnableWake():
	default:
		t.Fatal("committed enqueue did not wake the local claimer")
	}
	got, ok := q.reads.Get(id)
	if !ok || got.ID != id {
		t.Fatalf("Get(%q) = %#v ok=%v", id, got, ok)
	}
}

func TestReadTaskSeparatesAbsentRowFromReadFailure(t *testing.T) {
	q := newTestQueue(t, 1, testdbseed.DefaultProjectID)
	task, found, err := q.reads.ReadTask(t.Context(), "absent")
	if err != nil || found || task != nil {
		t.Fatalf("absent task=%v found=%t err=%v", task, found, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	task, found, err = q.reads.ReadTask(ctx, "absent")
	if !errors.Is(err, context.Canceled) || found || task != nil {
		t.Fatalf("canceled task=%v found=%t err=%v", task, found, err)
	}
}

func TestReadTaskPreservesHydrationFailure(t *testing.T) {
	project := testdbseed.DefaultProjectID
	q := newTestQueue(t, 1, project, "parent")
	id, err := q.EnqueueWithProjectID(t.Context(), project, api.WorkerTask{
		ParentSessionID: "parent", AgentType: "code-reviewer", Prompt: "Review.", Brief: "Review.",
		ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "enqueue review job", err)
	task, found, err := q.reads.ReadTask(t.Context(), id)
	if err != nil || !found || task == nil || task.ID != id || task.EffectiveScope().IsWrite() {
		t.Fatalf("persisted review task found=%t err=%v", found, err)
	}
	_, err = q.store.db.ExecContext(t.Context(), "UPDATE worker_jobs SET created_at = ? WHERE id = ?", "invalid timestamp", id)
	testutil.FailErr(t, "set unreadable creation time", err)
	task, found, err = q.reads.ReadTask(t.Context(), id)
	var parseErr *time.ParseError
	if !errors.As(err, &parseErr) || found || task != nil {
		t.Fatalf("task with unreadable timestamp found=%t err=%v", found, err)
	}
}

func TestSQLQueuePublishEnqueuedWakesClaimer(t *testing.T) {
	sqlDB := testdbfixture.Open(t, "store.db")

	q := NewSQLServices(sqlDB, 1).Queue
	q.PublishEnqueued(t.Context(), "job-1")
	select {
	case <-q.RunnableWake():
	default:
		t.Fatal("published enqueue did not wake the claimer")
	}
}

func TestSQLQueuePersistsOutcomeDeliveryAcknowledgement(t *testing.T) {
	database := testdbfixture.Open(t, "store.db")
	testdbseed.InsertSession(t, database, "parent-1", testdbseed.DefaultProjectID)
	queue := NewSQLServices(database, 1).Queue
	id, err := queue.EnqueueWithProjectID(t.Context(), testdbseed.DefaultProjectID, api.WorkerTask{
		ParentSessionID: "parent-1", ProjectID: testdbseed.DefaultProjectID,
		AgentType: "implementer", Prompt: "do work", Brief: "Do work",
		ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "enqueue worker", err)
	claimed, err := queue.ClaimNext(t.Context(), ClaimRequest{
		ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "claim worker", err)
	completed, err := queue.Complete(t.Context(), claimed, api.WorkerResult{Status: "complete"})
	testutil.FailErr(t, "complete worker", err)
	if !completed {
		t.Fatal("current claim did not complete worker")
	}

	reopened := NewSQLServices(database, 1).Queue
	pending, err := reopened.reads.ListPendingOutcomes(t.Context())
	testutil.FailErr(t, "list pending outcomes", err)
	if len(pending) != 1 || pending[0].ID != id {
		t.Fatalf("pending outcomes = %+v", pending)
	}
	testutil.FailErr(t, "acknowledge outcome", reopened.MarkOutcomeDelivered(t.Context(), id))
	pending, err = NewSQLServices(database, 1).Queue.reads.ListPendingOutcomes(t.Context())
	testutil.FailErr(t, "list acknowledged outcomes", err)
	if len(pending) != 0 {
		t.Fatalf("pending outcomes after acknowledgement = %+v", pending)
	}
}

func TestSQLQueueDecisionSuspendsWithoutTerminalResult(t *testing.T) {
	database := testdbfixture.Open(t, "store.db")
	testdbseed.InsertSession(t, database, "parent-1", testdbseed.DefaultProjectID)
	queue := NewSQLServices(database, 1).Queue
	id, err := queue.EnqueueWithProjectID(t.Context(), testdbseed.DefaultProjectID, api.WorkerTask{
		ParentSessionID: "parent-1", ProjectID: testdbseed.DefaultProjectID,
		AgentType: "implementer", Prompt: "ask", Brief: "Ask",
		ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "enqueue worker", err)
	claimed, err := queue.ClaimNext(t.Context(), ClaimRequest{
		ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "claim worker", err)

	testdbseed.InsertSession(t, database, "child-1", testdbseed.DefaultProjectID)
	_, err = database.ExecContext(t.Context(), `UPDATE worker_jobs SET child_session_id = ? WHERE id = ?`, "child-1", id)
	testutil.FailErr(t, "bind child", err)
	testutil.FailErr(t, "record decision", sessiondecisions.NewSQL(database).Put(t.Context(), api.WorkerDecisionRequest{ChildSessionID: "child-1", WorkerID: id, Question: "Choose", Options: []string{"A", "B"}}))
	won, err := queue.Complete(t.Context(), claimed, api.WorkerResult{Status: "needs_decision", Summary: "choose"})
	testutil.FailErr(t, "suspend worker", err)
	if !won {
		t.Fatal("decision suspension lost its claim")
	}
	task, ok := queue.reads.Get(id)
	if !ok || task.Status != api.WorkerStatusHeld {
		t.Fatalf("decision task = %+v want held", task)
	}
	var results int
	testutil.FailErr(t, "count terminal results", database.QueryRowContext(
		t.Context(), `SELECT COUNT(*) FROM worker_results WHERE worker_job_id = ?`, id,
	).Scan(&results))
	if results != 0 {
		t.Fatalf("terminal results = %d want 0", results)
	}
	var attemptStatus string
	testutil.FailErr(t, "read attempt status", database.QueryRowContext(
		t.Context(), `SELECT status FROM worker_attempts WHERE worker_job_id = ?`, id,
	).Scan(&attemptStatus))
	if attemptStatus != "suspended" {
		t.Fatalf("attempt status = %q want suspended", attemptStatus)
	}
	pending, err := queue.reads.ListPendingOutcomes(t.Context())
	testutil.FailErr(t, "list pending checkpoint", err)
	if len(pending) != 1 || pending[0].ID != id {
		t.Fatalf("pending checkpoints = %+v", pending)
	}
}

func newTestQueue(t testing.TB, maxRunning int, projectID string, sessionIDs ...string) *SQLQueue {
	t.Helper()
	database := testdbfixture.Open(t, "workers.db")
	testdbseed.InsertProject(t, database, projectID)
	for _, id := range sessionIDs {
		testdbseed.InsertSession(t, database, id, projectID)
	}
	return newTestQueueOnDatabase(database, maxRunning)
}

func newTestQueueOnDatabase(database db.Handle, maxRunning int) *SQLQueue {
	queue := NewSQLServices(database, maxRunning).Queue
	root := db.DataDir(database)
	queue.Branches.SetBaselineStore(workspacebaseline.New(database, sourceblob.New(filepath.Join(root, "source-content")), filepath.Join(root, "worker-baselines")))
	return queue
}
