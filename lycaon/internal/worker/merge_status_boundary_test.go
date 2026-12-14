package worker

import (
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker/jobstate"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestWorkerMergeStatusBoundaryReadsAndWrites(t *testing.T) {
	database := testdbfixture.Open(t, "workers.db")
	testdbseed.InsertSession(t, database, "parent", testdbseed.DefaultProjectID)
	services := NewSQLServices(database, 2)
	q := services.Queue
	prom := services.Promotions
	ctx := t.Context()

	producer := api.WorkerTask{
		WorkspacePath:   t.TempDir(),
		ParentSessionID: "parent",
		ProjectID:       testdbseed.DefaultProjectID,
		Prompt:          "produce",
		Brief:           "produce",
		AgentType:       "implementer",
		Scope:           &api.TaskScope{Mode: api.TaskScopeModeWrite},
	}
	producerID, err := q.Enqueue(ctx, producer)
	testutil.FailErr(t, "enqueue producer", err)

	consumer := producer
	consumer.Brief = "consume"
	consumer.AfterWorkers = []string{producerID}
	consumerID, err := q.Enqueue(ctx, consumer)
	testutil.FailErr(t, "enqueue consumer", err)

	// Write boundary refuses unknown merge status without mutating stored row.
	if err := prom.SetMergeStatus(ctx, producerID, api.WorkerMergeStatus("bogus_status")); err == nil {
		t.Fatal("SetMergeStatus accepted unknown status; expected error")
	}
	if err := prom.SetMergeStatuses(ctx, []MergeStatusUpdate{{JobID: producerID, Status: api.WorkerMergeStatus("bogus_status")}}); err == nil {
		t.Fatal("SetMergeStatuses accepted unknown status; expected error")
	}

	// Legitimate absence (NULL / empty) on stored read succeeds and preserves empty MergeStatus.
	row, err := db.New(database).GetWorkerJob(ctx, producerID)
	testutil.FailErr(t, "get producer row", err)
	task, err := (jobstate.Reader{}).FromRow(ctx, database, row)
	testutil.FailErr(t, "FromRow empty merge_status", err)
	if task.MergeStatus != "" {
		t.Fatalf("expected empty MergeStatus for NULL/absent column, got %q", task.MergeStatus)
	}

	// Declared merge statuses succeed on stored read.
	for _, valid := range []api.WorkerMergeStatus{
		api.WorkerMergeStatusPending,
		api.WorkerMergeStatusApplying,
		api.WorkerMergeStatusMerged,
		api.WorkerMergeStatusRebasing,
		api.WorkerMergeStatusOrphaned,
		api.WorkerMergeStatusRejected,
		api.WorkerMergeStatusAborted,
	} {
		testutil.FailErr(t, "set valid merge status", prom.SetMergeStatus(ctx, producerID, valid))
		row, err := db.New(database).GetWorkerJob(ctx, producerID)
		testutil.FailErr(t, "get producer row", err)
		got, err := (jobstate.Reader{}).FromRow(ctx, database, row)
		testutil.FailErr(t, "FromRow valid merge_status", err)
		if got.MergeStatus != valid {
			t.Fatalf("FromRow MergeStatus = %q, want %q", got.MergeStatus, valid)
		}
	}

	// Corrupt persisted merge_status on the task row itself is refused before task decisions.
	_, err = database.ExecContext(ctx, `UPDATE worker_jobs SET status='complete', merge_status='corrupt_persisted' WHERE id=?`, producerID)
	testutil.FailErr(t, "inject corrupt merge_status", err)
	badRow, err := db.New(database).GetWorkerJob(ctx, producerID)
	testutil.FailErr(t, "get corrupt producer row", err)
	if _, err := (jobstate.Reader{}).FromRow(ctx, database, badRow); err == nil {
		t.Fatal("FromRow accepted unknown persisted merge_status on task; expected error")
	}

	// Corrupt persisted merge_status on a prerequisite row is refused before prerequisite decisions.
	consumerRow, err := db.New(database).GetWorkerJob(ctx, consumerID)
	testutil.FailErr(t, "get consumer row", err)
	if _, err := (jobstate.Reader{}).FromRow(ctx, database, consumerRow); err == nil {
		t.Fatal("FromRow accepted unknown persisted merge_status on prerequisite; expected error")
	}
}
