package worker

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/llm/providerretry"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestProviderOutageDelaysWorkerClaimsAcrossRestart(t *testing.T) {
	ctx := t.Context()
	db := testdbfixture.Open(t, "queue.db")
	testdbseed.InsertSession(t, db, "parent", testdbseed.DefaultProjectID)
	now := time.Now()
	open := func() *SQLQueue {
		q := NewSQLServices(db, 8).Queue
		q.store.now = func() time.Time { return now }
		return q
	}
	q := open()
	enqueue := func() string {
		id, err := q.EnqueueWithProjectID(ctx, testdbseed.DefaultProjectID, api.WorkerTask{ParentSessionID: "parent", ProjectID: testdbseed.DefaultProjectID, AgentType: "implementer", Prompt: "fixture", Brief: "fixture", ExecutionTarget: api.ExecutionTargetLocal})
		testutil.FailErr(t, "enqueue", err)
		return id
	}
	claim := func() *api.WorkerTask {
		task, err := q.ClaimNext(ctx, ClaimRequest{ClaimedBy: "local", ExecutionTarget: api.ExecutionTargetLocal})
		testutil.FailErr(t, "claim", err)
		return task
	}
	none := func() {
		t.Helper()
		if _, err := q.ClaimNext(ctx, ClaimRequest{ClaimedBy: "local"}); !errors.Is(err, ErrNoPendingJobs) {
			t.Fatalf("unexpected claim during outage: %v", err)
		}
	}
	var sends atomic.Int32
	var status atomic.Int32
	status.Store(http.StatusBadGateway)
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		sends.Add(1)
		w.WriteHeader(int(status.Load()))
		fmt.Fprint(w, "<html>raw gateway diagnostics</html>")
	}))
	defer gateway.Close()
	request := func(task *api.WorkerTask) {
		resp, err := gateway.Client().Get(gateway.URL)
		testutil.FailErr(t, "request", err)
		resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			won, err := q.Complete(ctx, task, api.WorkerResult{Status: "complete", Summary: "done"})
			testutil.FailErr(t, "complete", err)
			if !won {
				t.Fatal("lost completion")
			}
			return
		}
		e := providerretry.ExhaustedHTTPError("route-a", "model", resp.StatusCode, 1, errors.New("<html>raw gateway diagnostics</html>"))
		won, err := q.Retry(ctx, task, e)
		testutil.FailErr(t, "retry", err)
		if !won {
			t.Fatal("lost retry transition")
		}
		got, _ := q.Get(task.ID)
		if got.Failure == nil || got.Failure.UpstreamStatus != 502 || strings.Contains(got.Error, "<html>") {
			t.Fatalf("unsafe or missing failure: %+v", got)
		}
	}
	ids := make([]string, 4)
	for i := range ids {
		ids[i] = enqueue()
	}
	for range ids {
		request(claim())
	}
	q = open()
	now = now.Add(8 * time.Second)
	none()
	if sends.Load() != 4 {
		t.Fatalf("short outage sent %d", sends.Load())
	}
	for _, id := range ids {
		job, _ := q.Get(id)
		if job.Attempt != 1 {
			t.Fatalf("budget spent: %+v", job)
		}
	}
	// A new healthy route can run while every delayed retry is waiting.
	healthy := enqueue()
	other := claim()
	if other.ID != healthy {
		t.Fatal("unrelated route blocked")
	}
	won, err := q.Complete(ctx, other, api.WorkerResult{Status: "complete", Summary: "healthy"})
	testutil.FailErr(t, "healthy", err)
	if !won {
		t.Fatal("healthy claim lost")
	}
	now = now.Add(5 * time.Second)
	probe := claim()
	none()
	request(probe)
	none()
	// One failed probe moves the remaining sibling deadlines together.
	if sends.Load() != 5 {
		t.Fatalf("burst of recovery probes: %d", sends.Load())
	}
	canceled := ""
	for _, id := range ids {
		if id != probe.ID {
			canceled = id
			break
		}
	}
	testutil.FailErr(t, "cancel delayed job", q.Cancel(ctx, canceled, nil))
	now = now.Add(25 * time.Second)
	status.Store(http.StatusOK)
	for range 3 {
		a := claim()
		none()
		request(a)
	}
	none()
	if sends.Load() != 8 {
		t.Fatalf("wrong physical send count: %d", sends.Load())
	}
}

func TestOutagePacingPreservesOtherUpstreamPolicies(t *testing.T) {
	q := NewSQLServices(testdbfixture.Open(t, "worker.db"), 1).Queue
	for _, status := range []int{400, 429, 503} {
		err := providerretry.ExhaustedHTTPError("route", "model", status, 1, errors.New("<html>private gateway</html>"))
		task := &api.WorkerTask{Attempt: 1, ClaimToken: "claim"}
		msg, f := q.executionFailure(task, err, true)
		if f.UpstreamStatus != status || f.RetryNotBeforeMs != 0 || strings.Contains(msg, "<html>") {
			t.Fatalf("status %d: %s %+v", status, msg, f)
		}
		if status == 400 && workerAttemptRetryable(task, err) {
			t.Fatal("permanent error treated as retryable")
		}
	}
}
