package worker

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/session/workercontext"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func localClaim(ctx context.Context, q *SQLQueue) (*api.WorkerTask, error) {
	return q.ClaimNext(ctx, ClaimRequest{
		ProjectID:       testdbseed.DefaultProjectID,
		ExecutionTarget: api.ExecutionTargetLocal,
		ClaimedBy:       "test-claimer",
	})
}

func TestGetLatestByChildSessionIDReturnsNewestRun(t *testing.T) {
	q := newTestQueue(t, 2, testdbseed.DefaultProjectID, "parent", "child-1")
	created := time.Now().UTC()
	for _, task := range []api.WorkerTask{
		{ID: "job-old", ChildSessionID: "child-1", CreatedAt: created},
		{ID: "job-new", ChildSessionID: "child-1", CreatedAt: created.Add(time.Second)},
	} {
		task.AgentType = "implementer"
		task.ParentSessionID = "parent"
		task.ProjectID = testdbseed.DefaultProjectID
		task.Prompt = "fixture"
		task.Brief = "fixture"
		task.ExecutionTarget = api.ExecutionTargetLocal
		_, err := q.EnqueueWithProjectID(t.Context(), task.ProjectID, task)
		testutil.FailErr(t, "enqueue worker run", err)
	}

	got, ok := q.reads.GetLatestByChildSessionID(t.Context(), "child-1")
	if !ok || got.ID != "job-new" {
		t.Fatalf("worker run = %+v, %v", got, ok)
	}
}

func TestConcurrentWorkerCap(t *testing.T) {
	q := newTestQueue(t, 5, testdbseed.DefaultProjectID, "s")
	ctx := context.Background()

	for i := 0; i < 10; i++ {
		_, _ = q.EnqueueWithProjectID(ctx, testdbseed.DefaultProjectID, api.WorkerTask{AgentType: "implementer",
			Prompt:          "fixture",
			Brief:           "fixture",
			ParentSessionID: "s",
			ProjectID:       testdbseed.DefaultProjectID,
			ExecutionTarget: api.ExecutionTargetLocal,
		})
	}

	var wg sync.WaitGroup
	claimed := make(chan string, 10)
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			task, err := localClaim(ctx, q)
			if err == nil {
				claimed <- task.ID
			}
		}()
	}
	wg.Wait()
	close(claimed)

	var count int
	for range claimed {
		count++
	}
	if count != 5 {
		t.Fatalf("claimed %d, want 5", count)
	}
}

func TestRunnerTargetNotClaimedLocally(t *testing.T) {
	q := newTestQueue(t, 10, testdbseed.DefaultProjectID, "s")
	ctx := context.Background()

	_, err := q.EnqueueWithProjectID(ctx, testdbseed.DefaultProjectID, api.WorkerTask{AgentType: "implementer",
		Prompt:          "fixture",
		Brief:           "fixture",
		ParentSessionID: "s",
		ProjectID:       testdbseed.DefaultProjectID,
		ExecutionTarget: api.ExecutionTargetRunner,
		RunnerID:        "runner-a",
	})
	testutil.FailErr(t, "q.EnqueueWithProjectID failed", err)

	if _, err := localClaim(ctx, q); !errors.Is(err, ErrNoPendingJobs) {
		t.Fatalf("err = %v", err)
	}
}

// Exercise every wire lifecycle state, including durable waits that release
// the claim. Lease membership uses a fixed queue clock, never elapsed time.
func TestDatabaseWorkerEligibility(t *testing.T) {
	now := time.Unix(100, 0).UTC()
	s := SQLStore{now: func() time.Time { return now }}
	job := db.WorkerJobs{ID: "id", ProjectID: "proj", ParentSessionID: db.NullString("parent"), ChildSessionID: db.NullString("child"), Attempt: 1, ClaimToken: db.NullString("token"), LeaseExpiresAt: db.NullString(now.AddDate(0, 0, 1).Format(time.RFC3339Nano))}
	valid := func(row db.WorkerJobs) bool { return s.validDatabaseJob(row, "proj", "parent", "child") }
	for _, status := range api.AllWorkerStatusValues() {
		job.Status = string(status)
		want := status == api.WorkerStatusRunning || status == api.WorkerStatusComplete
		if valid(job) != want {
			t.Errorf("assignment status %s eligible, want %v", status, want)
		}
		cancelled := job
		cancelled.CancelRequestedAt = db.NullString("requested")
		if valid(cancelled) {
			t.Errorf("canceled assignment remained eligible as %s", status)
		}
	}
	job.Status = string(api.WorkerStatusRunning)
	for _, change := range []func(*db.WorkerJobs){
		func(j *db.WorkerJobs) { j.Attempt = 0 },
		func(j *db.WorkerJobs) { j.ClaimToken = db.NullString("") },
		func(j *db.WorkerJobs) { j.ProjectID = "other" },
		func(j *db.WorkerJobs) { j.ChildSessionID = db.NullString("other") },
		func(j *db.WorkerJobs) { j.ParentSessionID = db.NullString("other") },
		func(j *db.WorkerJobs) { j.LeaseExpiresAt = db.NullString("malformed") },
		func(j *db.WorkerJobs) { j.LeaseExpiresAt = db.NullString(now.Format(time.RFC3339Nano)) },
	} {
		changed := job
		change(&changed)
		if valid(changed) {
			t.Fatal("ineligible job retained authority")
		}
	}
}

// A worker without a job of its own is told apart from a job that cannot be read.
func TestDatabaseAssignmentTellsNoJobFromAFailedRead(t *testing.T) {
	q := newTestQueue(t, 1, testdbseed.DefaultProjectID, "parent", "child")
	_, err := q.EnqueueWithProjectID(t.Context(), testdbseed.DefaultProjectID, api.WorkerTask{
		ID: "job", AgentType: "implementer", ParentSessionID: "parent", ChildSessionID: "child",
		ProjectID: testdbseed.DefaultProjectID, Prompt: "fixture", Brief: "fixture", ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "enqueue worker run", err)
	assignment := func(ctx context.Context, child string) error {
		_, _, _, err := q.reads.DatabaseAssignment(ctx, testdbseed.DefaultProjectID, "parent", child, "")
		return err
	}
	for name, child := range map[string]string{"job not started": "child", "no job": "nobody"} {
		if err := assignment(t.Context(), child); !errors.Is(err, workercontext.ErrNoAssignment) {
			t.Errorf("%s: %v, want no assignment", name, err)
		}
	}
	_, err = localClaim(t.Context(), q)
	testutil.FailErr(t, "claim the job", err)
	testutil.FailErr(t, "read the running job", assignment(t.Context(), "child"))

	stopped, stop := context.WithCancel(t.Context())
	stop()
	if err := assignment(stopped, "child"); err == nil || errors.Is(err, workercontext.ErrNoAssignment) {
		t.Errorf("a read that failed answers %v", err)
	}
}
