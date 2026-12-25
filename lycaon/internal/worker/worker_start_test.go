package worker

import (
	"testing"

	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// A start may replace a worker that somebody closed after the start was
// prepared: the work is free either way, and the first reason stays.
func TestAStartReplacesAWorkerSomebodyJustClosed(t *testing.T) {
	database := testdbfixture.Open(t, "worker_start.db")
	testdbseed.InsertWorkflowRun(t, database, "run-1", "coord-1", testdbseed.DefaultProjectID)
	records := workerrecords.New(database)
	start := PreparedStart{
		Task: api.WorkerTask{ParentSessionID: "coord-1"},
		New: workerrecords.WorkerSpec{
			Name: "second", AgentType: "implementer", ScopeMode: workerrecords.ScopeWrite,
			WorkflowRunID: "run-1", WorkflowPhase: "implement", WorkflowWorkID: "leg",
		},
		opID: "start",
	}
	spec := start.New
	spec.Name = "first"
	first, err := records.CreateWorker(t.Context(), start.actor(), workerrecords.Op{ID: "first"}, spec)
	testutil.FailErr(t, "create the settled worker", err)
	start.Replaces = first.WorkerID
	_, err = records.Close(t.Context(), start.actor(), workerrecords.Op{ID: "person"}, first.WorkerID, "not needed")
	testutil.FailErr(t, "close by a person", err)

	started, err := startingWorker(t.Context(), records, start)
	testutil.FailErr(t, "start", err)
	closed, err := records.Worker(t.Context(), start.actor(), first.WorkerID)
	testutil.FailErr(t, "reload", err)
	if started.Name != "second" || closed.ClosedReason != "not needed" {
		t.Fatalf("started %+v, replaced worker closed as %q", started, closed.ClosedReason)
	}
}
