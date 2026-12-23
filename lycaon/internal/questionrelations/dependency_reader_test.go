package questionrelations_test

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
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
			if status == api.WorkerSummaryStatusOpen {
				// The queue starts what waits for a round that ended with work left open.
				want = dependency{target: "producer", state: "met"}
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
// for it, whatever its producer reports, may change and has landed.
func TestAPrerequisiteIsMetWhenTheQueueStartsTheJob(t *testing.T) {
	store := openTestDB(t)
	seedSession(t, store, "coord", "")
	run := func(query string, args ...any) {
		t.Helper()
		_, err := store.ExecContext(t.Context(), query, args...)
		testutil.FailErr(t, "seed", err)
	}
	pairs := 0
	for _, status := range api.AllWorkerSummaryStatusValues() {
		for _, mode := range []api.TaskScopeMode{api.TaskScopeModeRead, api.TaskScopeModeWrite} {
			for _, merge := range []api.WorkerMergeStatus{
				"", api.WorkerMergeStatusPending, api.WorkerMergeStatusApplying, api.WorkerMergeStatusMerged, api.WorkerMergeStatusRebasing,
				api.WorkerMergeStatusOrphaned, api.WorkerMergeStatusRejected, api.WorkerMergeStatusAborted,
			} {
				name := fmt.Sprintf("%s-%s-%s", status, mode, merge)
				producer, waiting := "producer-"+name, "waiting-"+name
				seedJob(t, store, producer, "s-"+producer, `{"status":"`+string(status)+`"}`, string(merge), `{"mode":"`+string(mode)+`"}`)
				run(`INSERT INTO worker_results (id, worker_job_id, status, created_at) VALUES (?, ?, 'complete', ?)`, "r-"+name, producer, time.Now().UTC().Format(time.RFC3339Nano))
				seedJob(t, store, waiting, "s-"+waiting, "", "", "")
				run(`UPDATE worker_jobs SET status = 'pending' WHERE id = ?`, waiting)
				run(`INSERT INTO worker_prerequisites (worker_job_id, prerequisite_id) VALUES (?, ?)`, waiting, producer)
				pairs++
			}
		}
	}
	declared := dependencies(t, store, "coord")
	if len(declared) != pairs {
		t.Fatalf("%d of %d prerequisites are listed", len(declared), pairs)
	}
	started := map[string]bool{}
	queue := worker.NewSQLServices(store, pairs).Queue
	for {
		claimed, err := queue.ClaimNext(t.Context(), worker.ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
		if errors.Is(err, worker.ErrNoPendingJobs) {
			break
		}
		testutil.FailErr(t, "claim", err)
		started[claimed.ID] = true
	}
	for pair, row := range declared {
		waiting, _, _ := strings.Cut(pair, "/")
		if (row.state == "met") != started[waiting] || (row.state == "met") != (row.reason == "") {
			t.Errorf("%s reads %+v and the queue starting it is %v", pair, row, started[waiting])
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
