package worker_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestListByWorkerIgnoresDamagedNeighborAndFailsOnDamagedSelf(t *testing.T) {
	ctx := t.Context()
	sqlDB := testdbfixture.Open(t, "list-by-worker.db")
	testdbseed.InsertSession(t, sqlDB, "parent-1", testdbseed.DefaultProjectID)
	testdbseed.InsertSession(t, sqlDB, "child-1", testdbseed.DefaultProjectID)
	testdbseed.InsertSession(t, sqlDB, "child-2", testdbseed.DefaultProjectID)
	if _, err := sqlDB.ExecContext(ctx, `UPDATE sessions SET parent_session_id = 'parent-1' WHERE id IN ('child-1', 'child-2')`); err != nil {
		t.Fatalf("bind child sessions: %v", err)
	}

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

	if _, err := sqlDB.ExecContext(ctx, `UPDATE worker_jobs SET result_json = '[]' WHERE id = ?`, job2); err != nil {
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
