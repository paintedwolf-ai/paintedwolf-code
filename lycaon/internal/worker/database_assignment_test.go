package worker

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

func requireNoDatabaseAssignment(t *testing.T, ctx context.Context, reads *TaskReads, project, parent, child string, want error) {
	t.Helper()
	id, attempt, err := reads.DatabaseAssignment(ctx, project, parent, child)
	if id != "" || attempt != 0 || !errors.Is(err, want) {
		t.Fatalf("assignment for %q/%q/%q = (%q, %d, %v), want no assignment and %v", project, parent, child, id, attempt, err, want)
	}
	for _, other := range []error{workspace.ErrStale, workspace.ErrUnreadable, workspace.ErrUnavailable, context.Canceled} {
		if !errors.Is(want, other) && errors.Is(err, other) {
			t.Fatalf("assignment error %v also reports %v", err, other)
		}
	}
}

func TestDatabaseAssignmentDistinguishesMissingAndFailedReads(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	project := testdbseed.DefaultProjectID
	q := newTestQueue(t, 1, project, "parent", "child")
	requireNoDatabaseAssignment(t, ctx, nil, project, "parent", "child", workspace.ErrUnavailable)
	requireNoDatabaseAssignment(t, ctx, q.reads, project, "parent", "child", workspace.ErrStale)

	stopped, cancel := context.WithCancel(ctx)
	cancel()
	requireNoDatabaseAssignment(t, stopped, q.reads, project, "parent", "child", context.Canceled)
	testutil.FailErr(t, "close worker database", q.store.db.Close())
	requireNoDatabaseAssignment(t, ctx, q.reads, project, "parent", "child", workspace.ErrUnreadable)
}

func claimedDatabaseWorker(t *testing.T) (*SQLQueue, *api.WorkerTask) {
	t.Helper()
	ctx := t.Context()
	project := testdbseed.DefaultProjectID
	q := newTestQueue(t, 1, project, "parent", "child", "other")
	id, err := q.EnqueueWithProjectID(ctx, project, api.WorkerTask{
		ParentSessionID: "parent", ChildSessionID: "child", AgentType: "implementer",
		Brief: "review", Prompt: "review", ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "enqueue worker", err)
	requireNoDatabaseAssignment(t, ctx, q.reads, project, "parent", "child", workspace.ErrStale)
	task, err := q.ClaimNext(ctx, ClaimRequest{ClaimedBy: "runner", ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(t, "claim worker", err)
	if task.ID != id || task.ParentSessionID != "parent" || task.ChildSessionID != "child" || task.ProjectID != project || task.Attempt != 1 || task.LeaseExpiresAt == nil {
		t.Fatalf("claim = %+v", task)
	}
	q.store.now = func() time.Time { return task.LeaseExpiresAt.Add(-time.Nanosecond) }
	requireDatabaseClaim(t, q.reads, task)
	return q, task
}

func requireDatabaseClaim(t *testing.T, reads *TaskReads, task *api.WorkerTask) {
	t.Helper()
	requireDatabaseRun(t, reads, task, task.Attempt)
}

func requireDatabaseRun(t *testing.T, reads *TaskReads, task *api.WorkerTask, want int) {
	t.Helper()
	id, run, err := reads.DatabaseAssignment(t.Context(), task.ProjectID, task.ParentSessionID, task.ChildSessionID)
	testutil.FailErr(t, "resolve worker database", err)
	if id != task.ID || run != int64(want) {
		t.Fatalf("assignment = (%q, %d), want (%q, %d)", id, run, task.ID, want)
	}
}

func TestDatabaseAssignmentFollowsTheCurrentClaim(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	q, task := claimedDatabaseWorker(t)
	requireNoDatabaseAssignment(t, ctx, q.reads, "elsewhere", "parent", "child", workspace.ErrStale)
	requireNoDatabaseAssignment(t, ctx, q.reads, task.ProjectID, "other", "child", workspace.ErrStale)
	requireNoDatabaseAssignment(t, ctx, q.reads, task.ProjectID, "parent", "other", workspace.ErrStale)
	won, err := q.Retry(ctx, task, errors.New("worker stopped"))
	testutil.FailErr(t, "release worker for retry", err)
	if !won {
		t.Fatal("retry did not release the claim")
	}
	requireNoDatabaseAssignment(t, ctx, q.reads, task.ProjectID, "parent", "child", workspace.ErrStale)
	next, err := q.ClaimNext(ctx, ClaimRequest{ClaimedBy: "replacement", ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(t, "claim next attempt", err)
	if next.ID != task.ID || next.Attempt != 2 || next.LeaseExpiresAt == nil {
		t.Fatalf("next claim = %+v", next)
	}
	q.store.now = func() time.Time { return next.LeaseExpiresAt.Add(-time.Nanosecond) }
	requireDatabaseClaim(t, q.reads, next)
	q.store.now = func() time.Time { return *next.LeaseExpiresAt }
	requireNoDatabaseAssignment(t, ctx, q.reads, task.ProjectID, "parent", "child", workspace.ErrStale)
}

// A wait ends an attempt and not the work on the job: what the worker started
// before it goes on with the same databases, until an attempt is lost.
func TestDatabaseAssignmentOutlastsAWait(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	q, task := claimedDatabaseWorker(t)
	claim := func() *api.WorkerTask {
		t.Helper()
		next, err := q.ClaimNext(ctx, ClaimRequest{ClaimedBy: "runner", ExecutionTarget: api.ExecutionTargetLocal})
		testutil.FailErr(t, "claim worker", err)
		q.store.now = func() time.Time { return next.LeaseExpiresAt.Add(-time.Nanosecond) }
		return next
	}
	for range 2 {
		won, err := q.Park(ctx, task)
		testutil.FailErr(t, "park worker", err)
		if !won {
			t.Fatal("the worker did not park")
		}
		requireDatabaseRun(t, q.reads, task, 1)
		_, err = q.store.queries.ResumeWaitingWorkerJob(ctx, task.ID)
		testutil.FailErr(t, "end the wait", err)
		requireDatabaseRun(t, q.reads, task, 1)
		task = claim()
		requireDatabaseRun(t, q.reads, task, 1)
	}
	_, err := q.Retry(ctx, task, errors.New("worker stopped"))
	testutil.FailErr(t, "lose the attempt", err)
	requireNoDatabaseAssignment(t, ctx, q.reads, task.ProjectID, "parent", "child", workspace.ErrStale)
	requireDatabaseRun(t, q.reads, claim(), 4)
}

func TestDatabaseAssignmentFollowsTheStatusOfTheJob(t *testing.T) {
	t.Parallel()
	for _, waits := range []bool{false, true} {
		q, task := claimedDatabaseWorker(t)
		if waits {
			_, err := q.store.db.ExecContext(t.Context(), "UPDATE worker_attempts SET status = ? WHERE worker_job_id = ?", db.WorkerAttemptStatusSuspended, task.ID)
			testutil.FailErr(t, "end the attempt in a wait", err)
		}
		for _, status := range api.AllWorkerStatusValues() {
			reason := ""
			if status == api.WorkerStatusHeld {
				reason = string(workerstate.HeldByPause)
			}
			_, err := q.store.db.ExecContext(t.Context(), "UPDATE worker_jobs SET status = ?, hold_reason = ? WHERE id = ?", status, reason, task.ID)
			testutil.FailErr(t, "set worker status "+string(status), err)
			if status == api.WorkerStatusRunning || waits && !status.IsTerminal() {
				requireDatabaseClaim(t, q.reads, task)
			} else {
				requireNoDatabaseAssignment(t, t.Context(), q.reads, task.ProjectID, "parent", "child", workspace.ErrStale)
			}
			_, err = q.store.db.ExecContext(t.Context(), "UPDATE worker_jobs SET cancel_requested_at = ? WHERE id = ?", timelayout.Format(task.CreatedAt), task.ID)
			testutil.FailErr(t, "request a stop", err)
			requireNoDatabaseAssignment(t, t.Context(), q.reads, task.ProjectID, "parent", "child", workspace.ErrStale)
			_, err = q.store.db.ExecContext(t.Context(), "UPDATE worker_jobs SET cancel_requested_at = NULL WHERE id = ?", task.ID)
			testutil.FailErr(t, "withdraw the stop", err)
		}
	}
}

func TestDatabaseAssignmentRequiresReadableLiveLease(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	q, task := claimedDatabaseWorker(t)
	expiry := timelayout.Format(*task.LeaseExpiresAt)
	for _, tc := range []struct {
		name   string
		token  string
		until  any
		cancel any
	}{
		{"unclaimed", "", expiry, nil},
		{"cancellation requested", task.ClaimToken, expiry, expiry},
		{"missing expiry", task.ClaimToken, nil, nil},
	} {
		_, err := q.store.db.ExecContext(ctx, "UPDATE worker_jobs SET claim_token = ?, lease_expires_at = ?, cancel_requested_at = ? WHERE id = ?", tc.token, tc.until, tc.cancel, task.ID)
		testutil.FailErr(t, tc.name, err)
		requireNoDatabaseAssignment(t, ctx, q.reads, task.ProjectID, "parent", "child", workspace.ErrStale)
	}
	_, err := q.store.db.ExecContext(ctx, "UPDATE worker_jobs SET claim_token = ?, lease_expires_at = ?, cancel_requested_at = NULL WHERE id = ?", task.ClaimToken, "damaged", task.ID)
	testutil.FailErr(t, "damage lease", err)
	id, attempt, err := q.reads.DatabaseAssignment(ctx, task.ProjectID, "parent", "child")
	var parse *time.ParseError
	if id != "" || attempt != 0 || !errors.Is(err, workspace.ErrUnreadable) || errors.Is(err, workspace.ErrStale) || !errors.As(err, &parse) {
		t.Fatalf("damaged lease = (%q, %d, %v)", id, attempt, err)
	}
	_, err = q.store.db.ExecContext(ctx, "UPDATE worker_jobs SET lease_expires_at = ? WHERE id = ?", expiry, task.ID)
	testutil.FailErr(t, "restore readable expiry", err)
	requireDatabaseClaim(t, q.reads, task)
}
