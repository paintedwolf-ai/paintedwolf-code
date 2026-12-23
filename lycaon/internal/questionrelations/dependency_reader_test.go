package questionrelations_test

import (
	"database/sql"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/questionrelations"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/pkg/api"
)

type dependency struct{ target, state, reason string }

func reading(t *testing.T, store *db.Store, sessionID string) questionrelations.ReaderContext {
	t.Helper()
	tx, err := store.BeginTx(t.Context(), &sql.TxOptions{ReadOnly: true})
	testutil.FailErr(t, "begin read", err)
	t.Cleanup(func() { _ = tx.Rollback() })
	return questionrelations.ReaderContext{
		Tx: tx, Guards: idleGuards(true, false),
		Reach: recordrelations.Reach{Topology: recordrelations.Topology{SessionID: sessionID, IsWorker: sessionID != "coord"}},
	}
}

func dependencies(t *testing.T, store *db.Store, sessionID string) map[string]dependency {
	t.Helper()
	rc := reading(t, store, sessionID)
	defer func() { _ = rc.Tx.Rollback() }()
	rows, err := questionrelations.ReadRequirements(t.Context(), rc, recordrelations.Request{Equal: map[string]any{"kind": "dependency"}})
	testutil.FailErr(t, "read dependencies", err)
	out := map[string]dependency{}
	for _, row := range rows {
		d := dependency{target: *row.Target, state: row.State}
		if row.Reason != nil {
			d.reason = *row.Reason
		}
		out[*row.Subject+"/"+*row.Target] = d
	}
	return out
}

func workerTasks(t *testing.T, store *db.Store, sessionID string) map[string]bool {
	t.Helper()
	rc := reading(t, store, sessionID)
	defer func() { _ = rc.Tx.Rollback() }()
	tasks, err := questionrelations.ReadTasks(t.Context(), rc, recordrelations.Request{Equal: map[string]any{"kind": "worker"}})
	testutil.FailErr(t, "read tasks", err)
	visible := map[string]bool{}
	for _, task := range tasks {
		visible[task.Id] = true
	}
	return visible
}

func seedJob(t *testing.T, store *db.Store, id, childSession, resultJSON, merge, scope string) {
	t.Helper()
	seedSession(t, store, childSession, "coord")
	_, err := store.ExecContext(t.Context(), `
		INSERT INTO worker_jobs (id, project_id, parent_session_id, child_session_id, agent_type, prompt, brief, status, result_json, merge_status, scope_json, created_at)
		VALUES (?, ?, 'coord', ?, 'implementer', '', '', 'complete', ?, NULLIF(?, ''), ?, ?)`,
		id, testdbseed.DefaultProjectID, childSession, resultJSON, merge, scope, time.Now().UTC().Format(time.RFC3339Nano))
	testutil.FailErr(t, "seed "+id, err)
}

// Every status a worker's job can report decides both ways of declaring it a
// prerequisite, with and without changes to start from.
func TestDependenciesFollowTheirPrerequisitesOutcome(t *testing.T) {
	for _, status := range api.AllWorkerSummaryStatusValues() {
		mapped, err := questionrelations.MapWorkerStatus(string(status))
		testutil.FailErr(t, "map status", err)
		for _, changed := range []bool{false, true} {
			store := openTestDB(t)
			seedSession(t, store, "coord", "")
			merge := ""
			if changed {
				merge = "pending"
			}
			seedJob(t, store, "producer", "s-producer", `{"status":"`+string(status)+`"}`, merge, "")
			_, err := store.ExecContext(t.Context(), `INSERT INTO worker_results (id, worker_job_id, status, created_at) VALUES ('result', 'producer', 'complete', ?)`, time.Now().UTC().Format(time.RFC3339Nano))
			testutil.FailErr(t, "seed result", err)
			seedJob(t, store, "after", "s-after", "", "", "")
			seedJob(t, store, "based", "s-based", "", "", `{"mode":"write","base_overlay_id":"producer"}`)
			seedJob(t, store, "begun", "s-begun", "", "", "")
			_, err = store.ExecContext(t.Context(), `UPDATE worker_jobs SET started_at = created_at WHERE id = 'begun'`)
			testutil.FailErr(t, "start a waiting job", err)
			for _, waiting := range []string{"after", "based", "begun"} {
				_, err := store.ExecContext(t.Context(), `INSERT INTO worker_prerequisites (worker_job_id, prerequisite_id) VALUES (?, 'producer')`, waiting)
				testutil.FailErr(t, "declare prerequisite", err)
			}

			want := dependency{target: "producer", state: "met"}
			switch {
			case mapped.State != questionrelations.TaskDone:
				want.state, want.reason = "open", questionrelations.DependencyRunning
			case mapped.Outcome != questionrelations.OutcomeSucceeded:
				want.state, want.reason = "blocked", questionrelations.DependencyFailed
			}
			based := want
			if want.state == "met" && !changed {
				based.state, based.reason = "blocked", questionrelations.DependencyNoResult
			}
			got := dependencies(t, store, "coord")
			begun := dependency{target: "producer", state: "met"}
			if len(got) != 3 || got["after/producer"] != want || got["based/producer"] != based || got["begun/producer"] != begun {
				t.Fatalf("%s, changed=%v: %+v, want %+v and %+v", status, changed, got, want, based)
			}
			own, tasks := dependencies(t, store, "s-after"), workerTasks(t, store, "s-after")
			if len(own) != 1 || own["after/producer"] != want || !tasks["producer"] || !tasks["after"] || tasks["based"] {
				t.Fatalf("a worker reads %+v and tasks %+v", own, tasks)
			}
			if none, tasks := dependencies(t, store, "s-producer"), workerTasks(t, store, "s-producer"); len(none) != 0 || len(tasks) != 1 {
				t.Fatalf("a prerequisite reads %+v and tasks %+v", none, tasks)
			}
		}
	}
}

// A prerequisite is met exactly when the queue would start the job that waits
// for it, whatever the producer may change and wherever its changes are.
func TestAPrerequisiteIsMetWhenTheQueueStartsTheJob(t *testing.T) {
	for _, mode := range []api.TaskScopeMode{api.TaskScopeModeRead, api.TaskScopeModeWrite} {
		for _, merge := range []api.WorkerMergeStatus{
			"", api.WorkerMergeStatusPending, api.WorkerMergeStatusApplying, api.WorkerMergeStatusMerged, api.WorkerMergeStatusRebasing,
			api.WorkerMergeStatusOrphaned, api.WorkerMergeStatusRejected, api.WorkerMergeStatusAborted,
		} {
			store := openTestDB(t)
			seedSession(t, store, "coord", "")
			seedJob(t, store, "producer", "s-producer", `{"status":"complete"}`, string(merge), `{"mode":"`+string(mode)+`"}`)
			_, err := store.ExecContext(t.Context(), `INSERT INTO worker_results (id, worker_job_id, status, created_at) VALUES ('result', 'producer', 'complete', ?)`, time.Now().UTC().Format(time.RFC3339Nano))
			testutil.FailErr(t, "seed result", err)
			seedJob(t, store, "after", "s-after", "", "", "")
			_, err = store.ExecContext(t.Context(), `UPDATE worker_jobs SET status = 'pending' WHERE id = 'after'`)
			testutil.FailErr(t, "queue the waiting job", err)
			_, err = store.ExecContext(t.Context(), `INSERT INTO worker_prerequisites (worker_job_id, prerequisite_id) VALUES ('after', 'producer')`)
			testutil.FailErr(t, "declare prerequisite", err)
			row := dependencies(t, store, "coord")["after/producer"]
			claimed, err := worker.NewSQLServices(store, 1).Queue.ClaimNext(t.Context(), worker.ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
			testutil.FailErr(t, "claim", err)
			if (row.state == "met") != (claimed != nil) || (row.state == "met") != (row.reason == "") {
				t.Fatalf("%s producer with %q changes reads %+v and the queue starts %+v", mode, merge, row, claimed)
			}
		}
	}
}

func TestAnUnreadablePrerequisiteIsUnknown(t *testing.T) {
	store := openTestDB(t)
	seedSession(t, store, "coord", "")
	seedJob(t, store, "odd", "s-odd", `{"status":"not a status"}`, "", "")
	seedJob(t, store, "waiting", "s-waiting", "", "", `{"mode":"write","base_overlay_id":"never-recorded"}`)
	_, err := store.ExecContext(t.Context(), `INSERT INTO worker_prerequisites (worker_job_id, prerequisite_id) VALUES ('waiting', 'odd')`)
	testutil.FailErr(t, "declare prerequisite", err)
	got := dependencies(t, store, "coord")
	for _, target := range []string{"never-recorded", "odd"} {
		if row := got["waiting/"+target]; row.state != "unknown" || row.reason != questionrelations.DependencyEvaluationFailed {
			t.Fatalf("%s reads %+v", target, row)
		}
	}
}
