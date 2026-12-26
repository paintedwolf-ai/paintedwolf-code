package worker_test

import (
	"errors"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/pagecursor"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestSessionWorkerPagesPreserveScopeAndHistoryBoundary(t *testing.T) {

	queue, tasks := newMatrixQueue(t)
	enqueue := func(created time.Time) string {
		id, err := queue.Enqueue(t.Context(), api.WorkerTask{
			ParentSessionID: "parent-1", ProjectID: testdbseed.DefaultProjectID, AgentType: "implementer",
			Prompt: "page fixture", Brief: "fixture", ExecutionTarget: api.ExecutionTargetLocal, CreatedAt: created,
		})
		testutil.FailErr(t, "enqueue worker", err)
		return id
	}
	created := time.Now().UTC().Add(-time.Minute)
	expected := map[string]bool{}
	for range 5 {
		expected[enqueue(created)] = true
	}
	query := worker.SessionPageQuery{ProjectID: testdbseed.DefaultProjectID, SessionID: "parent-1", Limit: 2}
	first, err := tasks.ListSessionPage(t.Context(), query)
	testutil.FailErr(t, "first worker page", err)
	if len(first.Workers) != 2 || first.NextCursor == "" {
		t.Fatalf("first page = %+v", first)
	}
	enqueue(time.Now().UTC().Add(time.Minute))
	seen := map[string]bool{}
	page := first
	for {
		for _, task := range page.Workers {
			if seen[task.ID] || !expected[task.ID] {
				t.Fatalf("unexpected or repeated worker %s", task.ID)
			}
			seen[task.ID] = true
		}
		if page.NextCursor == "" {
			break
		}
		query.Cursor = page.NextCursor
		page, err = tasks.ListSessionPage(t.Context(), query)
		testutil.FailErr(t, "next worker page", err)
	}
	if len(seen) != len(expected) {
		t.Fatalf("read %d workers, want %d", len(seen), len(expected))
	}
	for _, scope := range []worker.SessionPageQuery{
		{ProjectID: "different", SessionID: query.SessionID, Limit: 2, Cursor: first.NextCursor},
		{ProjectID: query.ProjectID, SessionID: "different", Limit: 2, Cursor: first.NextCursor},
		{ProjectID: query.ProjectID, SessionID: query.SessionID, Status: api.WorkerStatusPending, Limit: 2, Cursor: first.NextCursor},
	} {
		_, err := tasks.ListSessionPage(t.Context(), scope)
		if !errors.Is(err, pagecursor.ErrInvalid) {
			t.Fatalf("foreign cursor error=%v", err)
		}
	}

}

func TestSessionWorkerPageLimitContract(t *testing.T) {

	queue, tasks := newMatrixQueue(t)
	_, err := queue.Enqueue(t.Context(), api.WorkerTask{
		ParentSessionID: "parent-1", ProjectID: testdbseed.DefaultProjectID, AgentType: "implementer",
		Prompt: "page fixture", Brief: "fixture", ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "enqueue worker", err)
	for _, limit := range []int{-1, 0, worker.MaxSessionPageSize + 1, int(^uint(0) >> 1)} {
		_, err := tasks.ListSessionPage(t.Context(), worker.SessionPageQuery{
			ProjectID: testdbseed.DefaultProjectID, SessionID: "parent-1", Limit: limit,
		})
		if !errors.Is(err, worker.ErrInvalidPageLimit) {
			t.Fatalf("limit %d: error=%v", limit, err)
		}
	}
	for _, limit := range []int{1, worker.MaxSessionPageSize} {
		page, err := tasks.ListSessionPage(t.Context(), worker.SessionPageQuery{
			ProjectID: testdbseed.DefaultProjectID, SessionID: "parent-1", Limit: limit,
		})
		testutil.FailErr(t, "valid boundary worker page", err)
		if len(page.Workers) != 1 || page.NextCursor != "" {
			t.Fatalf("limit %d: page=%+v", limit, page)
		}
	}
}

func TestSessionWorkerPageFamilyScopeIncludesGrandchildrenAndRejectsMismatchedCursor(t *testing.T) {
	queue, tasks := newMatrixQueue(t)
	ctx := t.Context()
	base := time.Now().UTC().Add(-time.Minute)

	firstID, err := queue.Enqueue(ctx, api.WorkerTask{
		ParentSessionID: "parent-1", ChildSessionID: "child-1", ProjectID: testdbseed.DefaultProjectID,
		AgentType: "implementer", Prompt: "child", Brief: "child", ExecutionTarget: api.ExecutionTargetLocal,
		CreatedAt: base,
	})
	testutil.FailErr(t, "enqueue child", err)
	grandchildID, err := queue.Enqueue(ctx, api.WorkerTask{
		ParentSessionID: "child-1", ProjectID: testdbseed.DefaultProjectID,
		AgentType: "reviewer", Prompt: "grandchild", Brief: "grandchild", ExecutionTarget: api.ExecutionTargetLocal,
		CreatedAt: base.Add(time.Second),
	})
	testutil.FailErr(t, "enqueue grandchild", err)

	direct, err := tasks.ListSessionPage(ctx, worker.SessionPageQuery{
		ProjectID: testdbseed.DefaultProjectID, SessionID: "parent-1", Limit: 10,
	})
	testutil.FailErr(t, "direct page", err)
	if len(direct.Workers) != 1 || direct.Workers[0].ID != firstID {
		t.Fatalf("direct page = %+v, want only %s", direct.Workers, firstID)
	}

	family, err := tasks.ListSessionPage(ctx, worker.SessionPageQuery{
		ProjectID: testdbseed.DefaultProjectID, SessionID: "parent-1", Family: true, Limit: 1,
	})
	testutil.FailErr(t, "family page 1", err)
	if len(family.Workers) != 1 || family.Workers[0].ID != firstID || family.NextCursor == "" {
		t.Fatalf("family page 1 = %+v", family)
	}
	if _, err := tasks.ListSessionPage(ctx, worker.SessionPageQuery{
		ProjectID: testdbseed.DefaultProjectID, SessionID: "parent-1", Family: false, Limit: 1, Cursor: family.NextCursor,
	}); !errors.Is(err, pagecursor.ErrInvalid) {
		t.Fatalf("cross-scope cursor error = %v, want ErrInvalid", err)
	}
	family2, err := tasks.ListSessionPage(ctx, worker.SessionPageQuery{
		ProjectID: testdbseed.DefaultProjectID, SessionID: "parent-1", Family: true, Limit: 1, Cursor: family.NextCursor,
	})
	testutil.FailErr(t, "family page 2", err)
	if len(family2.Workers) != 1 || family2.Workers[0].ID != grandchildID || family2.NextCursor != "" {
		t.Fatalf("family page 2 = %+v, want %s", family2, grandchildID)
	}
}

func TestListByWorkerIgnoresDamagedNeighborAndFailsOnDamagedSelf(t *testing.T) {
	ctx := t.Context()
	sqlDB := testdbfixture.Open(t, "list-by-worker.db")
	testdbseed.InsertSession(t, sqlDB, "parent-1", testdbseed.DefaultProjectID)
	testdbseed.InsertChildSession(t, sqlDB, "child-1", "parent-1")
	testdbseed.InsertChildSession(t, sqlDB, "child-2", "parent-1")

	services := worker.NewSQLServices(sqlDB, 2)
	records := workerrecords.New(sqlDB)
	coord := workerrecords.Actor{SessionID: "parent-1", Role: workerrecords.RoleCoordinator, PrincipalID: "parent-1"}

	w1, err := records.CreateWorker(ctx, coord, workerrecords.Op{ID: "create-w1"}, workerrecords.WorkerSpec{
		Name: "w1", AgentType: "implementer", ScopeMode: "write", ChildSessionID: "child-1",
	})
	testutil.FailErr(t, "create w1", err)
	w2, err := records.CreateWorker(ctx, coord, workerrecords.Op{ID: "create-w2"}, workerrecords.WorkerSpec{
		Name: "w2", AgentType: "implementer", ScopeMode: "write", ChildSessionID: "child-2",
	})
	testutil.FailErr(t, "create w2", err)

	job1, err := services.Queue.Enqueue(ctx, api.WorkerTask{
		ParentSessionID: "parent-1", ChildSessionID: "child-1", ProjectID: testdbseed.DefaultProjectID,
		AgentType: "implementer", Prompt: "p1", Brief: "b1", ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "enqueue job1", err)
	job2, err := services.Queue.Enqueue(ctx, api.WorkerTask{
		ParentSessionID: "parent-1", ChildSessionID: "child-2", ProjectID: testdbseed.DefaultProjectID,
		AgentType: "implementer", Prompt: "p2", Brief: "b2", ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "enqueue job2", err)

	_, err = records.AdmitRound(ctx, coord, workerrecords.Op{ID: "admit-1"}, w1.WorkerID, workerrecords.RoundSpec{
		JobID: job1, ExecutionTarget: "local",
	})
	testutil.FailErr(t, "admit round 1", err)
	_, err = records.AdmitRound(ctx, coord, workerrecords.Op{ID: "admit-2"}, w2.WorkerID, workerrecords.RoundSpec{
		JobID: job2, ExecutionTarget: "local",
	})
	testutil.FailErr(t, "admit round 2", err)

	if _, err := sqlDB.ExecContext(ctx, `UPDATE worker_jobs SET started_at = 'not-a-timestamp' WHERE id = ?`, job2); err != nil {
		t.Fatalf("corrupt neighbor job: %v", err)
	}

	got, err := services.Tasks.ListByWorker(ctx, testdbseed.DefaultProjectID, "parent-1", w1.WorkerID)
	testutil.FailErr(t, "ListByWorker healthy w1", err)
	if len(got) != 1 || got[0].ID != job1 {
		t.Fatalf("ListByWorker(w1) = %+v, want [%s]", got, job1)
	}
	if empty, err := services.Tasks.ListByWorker(ctx, testdbseed.DefaultProjectID, "", w1.WorkerID); err != nil || len(empty) != 0 {
		t.Fatalf("ListByWorker empty session = (%+v, %v), want nil, nil", empty, err)
	}
	if _, err := services.Tasks.ListByWorker(ctx, testdbseed.DefaultProjectID, "parent-1", w2.WorkerID); err == nil {
		t.Fatal("ListByWorker(w2) with damaged job succeeded, want error")
	}
}
