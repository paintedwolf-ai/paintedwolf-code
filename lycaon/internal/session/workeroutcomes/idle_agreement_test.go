package workeroutcomes_test

import (
	"database/sql"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/pkg/api"
)

// The host's wake rule and the readable requirement agree on whether a session's
// workers are idle, for every job status, result and delivery.
func TestBothIdleRulesAgree(t *testing.T) {
	ctx := t.Context()
	store := testdbfixture.Open(t, "store.db")
	services := worker.NewSQLServices(store, 1)
	jobs := worker.NewSQLStore(store)
	now := time.Now().UTC().Format(time.RFC3339Nano)
	seen := map[bool]int{}
	for _, status := range []api.WorkerStatus{
		api.WorkerStatusPending, api.WorkerStatusRunning, api.WorkerStatusWaiting, api.WorkerStatusHeld,
		api.WorkerStatusComplete, api.WorkerStatusFailed, api.WorkerStatusCanceled,
	} {
		for _, result := range []string{"", `{"status":"complete"}`, `{"status":"needs_decision"}`} {
			for _, delivered := range []bool{false, true} {
				id := string(status) + result
				if delivered {
					id += "-delivered"
				}
				testdbseed.InsertSession(t, store, id, testdbseed.DefaultProjectID)
				_, err := store.ExecContext(ctx, `
					INSERT INTO worker_jobs (id, project_id, parent_session_id, agent_type, prompt, brief, status, result_json, created_at)
					VALUES (?1, ?2, ?1, 'implementer', '', '', ?3, ?4, ?5)`,
					id, testdbseed.DefaultProjectID, string(status), sql.NullString{String: result, Valid: result != ""}, now)
				testutil.FailErr(t, "seed job "+id, err)
				if delivered {
					testutil.FailErr(t, "deliver "+id, jobs.MarkOutcomeDelivered(ctx, id))
				}
				wake, err := workeroutcomes.ParentSessionWorkerCycleIdle(ctx, services.Tasks, testdbseed.DefaultProjectID, id, "")
				testutil.FailErr(t, "evaluate the wake rule for "+id, err)
				tx, err := store.BeginReadTx(ctx)
				testutil.FailErr(t, "begin read", err)
				readable, err := workeroutcomes.TxWorkerCycleIsIdle(ctx, tx, id)
				testutil.FailErr(t, "evaluate the requirement for "+id, err)
				testutil.FailErr(t, "end read", tx.Rollback())
				if wake != readable {
					t.Errorf("%s: wake rule idle = %v, requirement idle = %v", id, wake, readable)
				}
				seen[readable]++
			}
		}
	}
	if seen[true] == 0 || seen[false] == 0 {
		t.Fatalf("cases idle and busy = %v, want both", seen)
	}
}
