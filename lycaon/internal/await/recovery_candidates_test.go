package await_test

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// Boot recovery reads every parent whose worker is unsettled or whose settled
// outcome is undelivered, for every job status, and skips a parent whose only
// worker settled and was delivered.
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
			_, err := database.ExecContext(t.Context(), `INSERT INTO worker_jobs
				(id, project_id, parent_session_id, agent_type, status, prompt, brief, created_at)
				VALUES (?, ?, ?, 'implementer', ?, 'work', 'work', '2026-05-01T12:00:00Z')`,
				job, testdbseed.DefaultProjectID, parent, string(status))
			testutil.FailErr(t, "insert worker job", err)
			if delivered {
				_, err = database.ExecContext(t.Context(), `INSERT INTO worker_outcome_deliveries (worker_job_id, delivered_at) VALUES (?, '2026-05-01T12:01:00Z')`, job)
				testutil.FailErr(t, "record delivery", err)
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

// A result that waits for the coordinator is outstanding whatever holds it up, also
// once its report was delivered and accounted for.
func TestRecoveryCandidatesCoverEveryOpenResult(t *testing.T) {
	database := testdbfixture.Open(t, "await_recovery_open_results.db")
	store := &await.Store{DB: database}
	want := map[string]bool{}
	for _, status := range api.AllWorkerMergeStatusValues() {
		parent := "parent-" + string(status)
		job := "job-" + parent
		testdbseed.InsertSession(t, database, parent, testdbseed.DefaultProjectID)
		for _, statement := range []struct {
			query string
			args  []any
		}{
			{`INSERT INTO worker_jobs
				(id, project_id, parent_session_id, agent_type, status, merge_status, prompt, brief, created_at)
				VALUES (?, ?, ?, 'implementer', ?, ?, 'work', 'work', '2026-05-01T12:00:00Z')`,
				[]any{job, testdbseed.DefaultProjectID, parent, string(api.WorkerStatusComplete), string(status)}},
			{`INSERT INTO worker_outcome_deliveries (worker_job_id, delivered_at) VALUES (?, '2026-05-01T12:01:00Z')`, []any{job}},
		} {
			_, err := database.ExecContext(t.Context(), statement.query, statement.args...)
			testutil.FailErr(t, "seed "+job, err)
		}
		want[parent] = status.IsUnclaimed()
	}
	parents, err := store.ParentSessionsWithWorkerState(t.Context())
	testutil.FailErr(t, "recovery candidates", err)
	for parent, open := range want {
		if got := slices.Contains(parents, parent); got != open {
			t.Errorf("%s: candidate = %v, want %v", parent, got, open)
		}
	}
}
