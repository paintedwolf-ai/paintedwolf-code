// Package owedtest stores finished worker rounds as their settlement leaves them.
package owedtest

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/owedresults"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// Finished names a worker and the handle of the result its round delivered.
type Finished struct {
	WorkerID string
	Handle   string
}

// Finish runs job as a round of the session's worker, creating the worker on its
// first round. The round completes and the session is owed its result.
func Finish(t testing.TB, database *db.Store, session, worker, job string) Finished {
	t.Helper()
	return FinishAs(t, database, session, worker, job, api.WorkerStatusComplete)
}

// FinishAs is Finish for a round that ended with the given status.
func FinishAs(t testing.TB, database *db.Store, session, worker, job string, status api.WorkerStatus) Finished {
	t.Helper()
	ctx, records := t.Context(), workerrecords.New(database)
	coordinator := workerrecords.Actor{SessionID: session, Role: workerrecords.RoleCoordinator, PrincipalID: session}
	now := timelayout.Format(time.Now().UTC())
	started, err := records.StartWorkerRound(ctx, workerrecords.StartWorkerRequest{
		Actor: coordinator, WorkerOp: workerrecords.Op{ID: "create:" + worker}, RoundOp: workerrecords.Op{ID: "round:" + job},
		WorkerSpec: workerrecords.WorkerSpec{Name: worker, AgentType: "implementer", ScopeMode: workerrecords.ScopeWrite},
		RoundSpec:  workerrecords.RoundSpec{JobID: job, ExecutionTarget: "local"},
		InsertJob: func(ctx context.Context, tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `
				INSERT INTO worker_jobs (id, project_id, parent_session_id, agent_type, status, prompt, brief, created_at)
				SELECT ?, project_id, id, 'implementer', 'running', 'prompt', 'brief', ? FROM sessions WHERE id = ?`, job, now, session)
			return err
		},
	})
	testutil.FailErr(t, "start round "+job, err)
	result, err := json.Marshal(api.WorkerResult{Status: string(status), Summary: "Report of " + worker})
	testutil.FailErr(t, "encode result "+job, err)
	out := Finished{WorkerID: started.Worker.WorkerID, Handle: fmt.Sprintf("%s#%d", worker, started.Round.Ordinal)}
	inTx(t, database, func(tx *sql.Tx) {
		_, err := tx.ExecContext(ctx, `UPDATE worker_jobs SET status = ?, result_json = ?, completed_at = ? WHERE id = ?`, string(status), string(result), now, job)
		testutil.FailErr(t, "finish job "+job, err)
		_, err = tx.ExecContext(ctx, `INSERT INTO worker_results (id, worker_job_id, status, result_json, created_at) VALUES (?, ?, ?, ?, ?)`,
			out.Handle, job, string(status), string(result), now)
		testutil.FailErr(t, "insert result "+out.Handle, err)
		_, err = db.New(tx).SettleWorkerRoundByJob(ctx, db.SettleWorkerRoundByJobParams{SettledAt: db.NullString(now), JobID: job})
		testutil.FailErr(t, "settle round "+job, err)
		testutil.FailErr(t, "owe the result of "+job, owedresults.OpenResultTx(ctx, tx, job))
	})
	return out
}

// Show records that the message ref showed the session the results of jobs.
func Show(t testing.TB, database *db.Store, session, ref string, jobs ...string) {
	t.Helper()
	inTx(t, database, func(tx *sql.Tx) {
		shown, err := owedresults.CloseSourcesTx(t.Context(), tx, session, ref, map[owedresults.Kind][]string{owedresults.KindWorkerResult: jobs})
		testutil.FailErr(t, "show results", err)
		if len(shown) != len(jobs) {
			t.Fatalf("showed %v of %v", shown, jobs)
		}
	})
}

func inTx(t testing.TB, database *db.Store, write func(*sql.Tx)) {
	t.Helper()
	tx, err := database.BeginTx(t.Context(), nil)
	testutil.FailErr(t, "begin", err)
	defer func() { _ = tx.Rollback() }()
	write(tx)
	testutil.FailErr(t, "commit", tx.Commit())
}

// Owe completes job, whose round has settled, and owes its session the result.
func Owe(t testing.TB, database *db.Store, job string) {
	t.Helper()
	inTx(t, database, func(tx *sql.Tx) {
		_, err := tx.ExecContext(t.Context(), `UPDATE worker_jobs SET status = 'complete', result_json = '{"status":"complete"}' WHERE id = ?`, job)
		testutil.FailErr(t, "complete job "+job, err)
		testutil.FailErr(t, "owe the result of "+job, owedresults.OpenResultTx(t.Context(), tx, job))
	})
}

// Checklist tells which results a session's checklist waits for.
type Checklist interface {
	Reconciliation(ctx context.Context, session string) (*progress.Reconciliation, error)
}

// Waiting lists the results the session's checklist waits for.
func Waiting(t testing.TB, checklist Checklist, session string) []progress.UnaccountedResult {
	t.Helper()
	waiting, err := checklist.Reconciliation(t.Context(), session)
	testutil.FailErr(t, "read the results the checklist waits for", err)
	if waiting == nil {
		return nil
	}
	return waiting.Unaccounted
}
