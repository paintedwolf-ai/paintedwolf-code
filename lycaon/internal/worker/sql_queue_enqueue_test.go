package worker

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	sessiondecisions "github.com/lycaon/lycaon/internal/session/decisions"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerrecords"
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
	got, ok := q.Get(id)
	if !ok || got.ID != id {
		t.Fatalf("Get(%q) = %#v ok=%v", id, got, ok)
	}
}

func TestReadTaskSeparatesAbsentRowFromReadFailure(t *testing.T) {
	q := newTestQueue(t, 1, testdbseed.DefaultProjectID)
	task, found, err := q.ReadTask(t.Context(), "absent")
	if err != nil || found || task != nil {
		t.Fatalf("absent task=%v found=%t err=%v", task, found, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	task, found, err = q.ReadTask(ctx, "absent")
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
	task, found, err := q.ReadTask(t.Context(), id)
	if err != nil || !found || task == nil || task.ID != id || task.EffectiveScope().IsWrite() {
		t.Fatalf("persisted review task found=%t err=%v", found, err)
	}
	_, err = q.store.db.ExecContext(t.Context(), "UPDATE worker_jobs SET created_at = ? WHERE id = ?", "invalid timestamp", id)
	testutil.FailErr(t, "set unreadable creation time", err)
	task, found, err = q.ReadTask(t.Context(), id)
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
	pending, err := reopened.ListPendingOutcomes(t.Context())
	testutil.FailErr(t, "list pending outcomes", err)
	if len(pending) != 1 || pending[0].ID != id {
		t.Fatalf("pending outcomes = %+v", pending)
	}
	testutil.FailErr(t, "acknowledge outcome", reopened.MarkOutcomeDelivered(t.Context(), id))
	pending, err = NewSQLServices(database, 1).Queue.ListPendingOutcomes(t.Context())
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
	task, ok := queue.Get(id)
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
	pending, err := queue.ListPendingOutcomes(t.Context())
	testutil.FailErr(t, "list pending checkpoint", err)
	if len(pending) != 1 || pending[0].ID != id {
		t.Fatalf("pending checkpoints = %+v", pending)
	}
}

func TestWorkerJobFileListIntegrity(t *testing.T) {
	ctx := t.Context()
	database := testdbfixture.Open(t, "files.db")
	testdbseed.InsertSession(t, database, "parent", testdbseed.DefaultProjectID)
	q := NewSQLServices(database, 4).Queue
	task := api.WorkerTask{
		ParentSessionID: "parent", ProjectID: testdbseed.DefaultProjectID,
		AgentType: "implementer", Prompt: "first", Brief: "First", Files: []string{"file", " "},
	}
	var invalid *workerrecords.TextListError
	if _, err := q.Enqueue(ctx, task); !errors.As(err, &invalid) || invalid.Index != 1 {
		t.Errorf("enqueue invalid files: %v", err)
	}
	task.Files = []string{" good "}
	id, err := q.Enqueue(ctx, task)
	testutil.FailErr(t, "enqueue good files", err)
	if row, ok := q.Get(id); !ok || !slices.Equal(row.Files, []string{"good"}) {
		t.Errorf("files after admission %+v", row)
	}
	store := func(raw any) {
		t.Helper()
		_, err := database.ExecContext(ctx, "UPDATE worker_jobs SET files_json=? WHERE id=?", raw, id)
		testutil.FailErr(t, "set files", err)
	}
	for _, raw := range []any{nil, "", "null", "[]"} {
		store(raw)
		if row, ok, err := q.ReadTask(ctx, id); err != nil || !ok || len(row.Files) != 0 {
			t.Fatalf("read absent %v: %+v %v", raw, row, err)
		}
	}
	claim := ClaimRequest{ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal}
	for _, raw := range []string{`["first",null]`, `["first"," "]`, `["first",7]`} {
		store(raw)
		if _, err := q.Branches.ClaimWorkerBranch(ctx, id); !errors.Is(err, db.ErrDamaged) {
			t.Fatalf("branch claim for %s: %v", raw, err)
		}
		if _, err := q.ClaimNext(ctx, claim); !errors.Is(err, ErrNoPendingJobs) {
			t.Fatalf("queue claim for %s: %v", raw, err)
		}
	}
	store(`["fixed"]`)
	row, err := q.ClaimNext(ctx, claim)
	testutil.FailErr(t, "claim repaired worker", err)
	if !slices.Equal(row.Files, []string{"fixed"}) || row.Attempt != 1 {
		t.Fatalf("repaired task %+v", row)
	}
}
