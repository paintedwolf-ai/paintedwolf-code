package await_test

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// Boot recovery reads every parent whose worker is unsettled or whose settled
// outcome is undelivered, for every job status, and skips a parent whose only
// worker settled, was delivered and was accounted for.
func TestRecoveryCandidatesCoverEveryWorkerStatus(t *testing.T) {
	database := testdbfixture.Open(t, "await_recovery_candidates.db")
	store := &await.Store{DB: database}
	type candidate struct {
		parent string
		want   bool
	}
	var cases []candidate
	for _, status := range api.AllWorkerStatusValues() {
		for _, delivered := range []bool{false, true} {
			parent := "parent-" + string(status)
			if delivered {
				parent += "-delivered"
			}
			testdbseed.InsertSession(t, database, parent, testdbseed.DefaultProjectID)
			job := "job-" + parent
			holdReason := ""
			if status == api.WorkerStatusHeld {
				holdReason = string(workerstate.HeldByPause)
			}
			_, err := database.ExecContext(t.Context(), `INSERT INTO worker_jobs
				(id, project_id, parent_session_id, agent_type, status, hold_reason, prompt, brief, created_at)
				VALUES (?, ?, ?, 'implementer', ?, ?, 'work', 'work', '2026-05-01T12:00:00Z')`,
				job, testdbseed.DefaultProjectID, parent, string(status), holdReason)
			testutil.FailErr(t, "insert worker job", err)
			if status.IsTerminal() {
				var deliveredAt any
				if delivered {
					deliveredAt = "2026-05-01T12:01:00Z"
				}
				_, err = database.ExecContext(t.Context(),
					`INSERT INTO worker_results (id, worker_job_id, status, created_at, delivered_at) VALUES (?, ?, ?, '2026-05-01T12:00:30Z', ?)`,
					"res-"+job, job, string(status), deliveredAt)
				testutil.FailErr(t, "insert worker result", err)
				if delivered {
					_, err = database.ExecContext(t.Context(), `INSERT INTO workers
						(id, project_id, session_id, name, agent_type, scope_mode, operation_id, created_at, updated_at)
						VALUES (?, ?, ?, 'worker', 'implementer', 'write', ?, ?, ?)`,
						"worker-"+job, testdbseed.DefaultProjectID, parent, "create-"+job, deliveredAt, deliveredAt)
					testutil.FailErr(t, "insert worker", err)
					_, err = database.ExecContext(t.Context(), `INSERT INTO worker_rounds
						(worker_id, ordinal, job_id, execution_target, operation_id, created_at, settled_at, checkpoint_id)
						VALUES (?, 1, ?, 'local', ?, ?, ?, '')`,
						"worker-"+job, job, "admit-"+job, deliveredAt, deliveredAt)
					testutil.FailErr(t, "insert worker round", err)
					_, err = database.ExecContext(t.Context(),
						`INSERT INTO worker_result_dispositions (result_id, worker_id, accounted_operation_id, accounted_at) VALUES (?, ?, ?, ?)`,
						"res-"+job, "worker-"+job, "account-"+job, deliveredAt)
					testutil.FailErr(t, "account for the worker result", err)
				}
			}
			cases = append(cases, candidate{parent: parent, want: !status.IsTerminal() || !delivered})
		}
	}
	parents, err := store.ParentSessionsWithWorkerState(t.Context())
	testutil.FailErr(t, "recovery candidates", err)
	for _, c := range cases {
		if got := slices.Contains(parents, c.parent); got != c.want {
			t.Errorf("%s: candidate = %v, want %v", c.parent, got, c.want)
		}
	}
}

// Delivered terminal rounds with undecided overlay changes remain boot recovery
// candidates regardless of whether the round completed, failed, or was canceled.
func TestRecoveryCandidatesIncludeFailedAndCanceledPendingOverlays(t *testing.T) {
	database := testdbfixture.Open(t, "await_recovery_undecided.db")
	store := &await.Store{DB: database}
	for _, status := range []api.WorkerStatus{api.WorkerStatusComplete, api.WorkerStatusFailed, api.WorkerStatusCanceled} {
		parent := "parent-pending-" + string(status)
		testdbseed.InsertSession(t, database, parent, testdbseed.DefaultProjectID)
		job := "job-" + parent
		_, err := database.ExecContext(t.Context(), `INSERT INTO worker_jobs
			(id, project_id, parent_session_id, agent_type, status, scope_json, workspace_relpath, merge_status, prompt, brief, created_at)
			VALUES (?, ?, ?, 'implementer', ?, '{"mode":"write"}', 'lane', 'pending', 'work', 'work', '2026-05-01T12:00:00Z')`,
			job, testdbseed.DefaultProjectID, parent, string(status))
		testutil.FailErr(t, "insert worker job", err)
		_, err = database.ExecContext(t.Context(),
			`INSERT INTO worker_results (id, worker_job_id, status, created_at, delivered_at) VALUES (?, ?, ?, '2026-05-01T12:00:30Z', '2026-05-01T12:01:00Z')`,
			"res-"+job, job, string(status))
		testutil.FailErr(t, "record delivery", err)
	}
	parents, err := store.ParentSessionsWithWorkerState(t.Context())
	testutil.FailErr(t, "recovery candidates", err)
	for _, status := range []api.WorkerStatus{api.WorkerStatusComplete, api.WorkerStatusFailed, api.WorkerStatusCanceled} {
		parent := "parent-pending-" + string(status)
		if !slices.Contains(parents, parent) {
			t.Errorf("%s: expected boot recovery candidate for pending overlay", parent)
		}
	}
}
