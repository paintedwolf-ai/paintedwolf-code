package worker

import (
	"context"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/testutil"
	"runtime"
	"testing"

	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestInvestigationAssignmentTransaction(t *testing.T) {
	ctx := t.Context()
	q := newTestQueue(t, 1, testdbseed.DefaultProjectID, "manager", "reviewer", "next")
	enqueue := func() api.WorkerTask {
		t.Helper()
		id, err := q.EnqueueWithProjectID(ctx, testdbseed.DefaultProjectID, api.WorkerTask{ParentSessionID: "manager", AgentType: "implementer", Brief: "review", Prompt: "review", ExecutionTarget: api.ExecutionTargetLocal})
		testutil.FailErr(t, "q.EnqueueWithProjectID failed", err)
		_, err = q.ClaimNext(ctx, ClaimRequest{ClaimedBy: "runner", ExecutionTarget: api.ExecutionTargetLocal})
		testutil.FailErr(t, "q.ClaimNext failed", err)
		if err = q.SetChildSessionID(ctx, id, "reviewer"); err != nil {
			testutil.FailErr(t, "q.SetChildSessionID failed", err)
		}
		task, ok, err := q.ReadTask(ctx, id)
		if err != nil || !ok || task.ClaimToken == "" || task.Attempt < 1 {
			t.Fatalf("missing assignment %v", err)
		}
		return *task
	}
	current := enqueue()
	require := func(task api.WorkerTask, result string, want bool) {
		t.Helper()
		published := false
		err := q.guardInvestigation(ctx, task, result, func() error { published = true; return nil })
		if published != want || (err == nil) != want {
			t.Fatalf("attempt=%d state=%v published=%v error=%v", task.Attempt, task.Status, published, err)
		}
	}
	require(current, "", true)
	stale := current
	stale.Attempt++
	require(stale, "", false)
	stale = current
	stale.ClaimToken = "retired"
	require(stale, "", false)
	// Changing the child while a handoff is being reviewed invalidates it.
	if err := q.SetChildSessionID(ctx, current.ID, "next"); err != nil {
		testutil.FailErr(t, "q.SetChildSessionID failed", err)
	}
	require(current, "", false)
	if err := q.SetChildSessionID(ctx, current.ID, "reviewer"); err != nil {
		testutil.FailErr(t, "q.SetChildSessionID failed", err)
	}
	// A concurrent completion must see the original claim unmodified and
	// cannot settle it until the publication owner releases the store writer.
	entered, release := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	publisher, interrupt := context.WithCancel(ctx)
	defer interrupt()
	stats := q.db.(*db.Store)
	waited := stats.Stats().Writer.WaitCount
	go func() {
		done <- q.guardInvestigation(publisher, current, "", func() error { close(entered); <-release; return nil })
	}()
	<-entered
	stop, cancel := context.WithCancel(ctx)
	cancel()
	if err := q.guardInvestigation(stop, current, "", func() error { t.Fatal("canceled publish"); return nil }); err == nil {
		t.Fatal("cancellation")
	}
	interrupt()
	turnover := make(chan error, 1)
	go func() { turnover <- q.SetChildSessionID(ctx, current.ID, "next") }()
	for stats.Stats().Writer.WaitCount == waited {
		select {
		case err := <-turnover:
			close(release)
			t.Fatal("assignment changed under publication", err)
		default:
			runtime.Gosched()
		}
	}
	if stats.Stats().Writer.InUse != 1 {
		close(release)
		t.Fatal("writer released before publication")
	}
	close(release)
	testutil.FailErr(t, "publish investigation", <-done)
	testutil.FailErr(t, "replace investigator", <-turnover)
	require(current, "", false)
	if err := q.SetChildSessionID(ctx, current.ID, "reviewer"); err != nil {
		testutil.FailErr(t, "q.SetChildSessionID failed", err)
	}
	if ok, err := q.Complete(ctx, &current, api.WorkerResult{Status: "complete"}); !ok || err != nil {
		t.Fatal(ok, err)
	}
	require(current, "", false)
	current.Status = api.WorkerStatusComplete
	var result string
	if err := q.db.QueryRowContext(ctx, "SELECT id FROM worker_results WHERE worker_job_id=?", current.ID).Scan(&result); err != nil {
		testutil.FailErr(t, "q.db.QueryRowContext failed", err)
	}
	require(current, result, true)
	require(current, "foreign", false)
	stale = current
	stale.Attempt++
	require(stale, result, false)
}
