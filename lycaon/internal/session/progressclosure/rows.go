package progressclosure

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// AcknowledgementRows applies the result_acknowledgements relation. A row
// accounts for a worker's result as update_progress does.
type AcknowledgementRows struct{ Closure *Service }

var (
	_ recordcommits.Service  = (*AcknowledgementRows)(nil)
	_ recordcommits.Notified = (*AcknowledgementRows)(nil)
)

// Validate refuses a task without a worker's result.
func (a *AcknowledgementRows) Validate(ctx context.Context, tx *sql.Tx, c recordcommits.Commit, _ recordcommits.Owed, requests []recordrelations.WriteRequest) error {
	for _, r := range requests {
		if _, err := acknowledged(ctx, tx, c, r); err != nil {
			return err
		}
	}
	return nil
}

// Apply accounts for the results. One that was accounted for stays as it is.
func (a *AcknowledgementRows) Apply(ctx context.Context, tx *sql.Tx, c recordcommits.Commit, requests []recordrelations.WriteRequest) ([]recordcommits.RowResult, error) {
	actor := workerrecords.Actor{SessionID: c.SessionID, Role: workerrecords.RoleCoordinator, PrincipalID: c.Principal}
	out := make([]recordcommits.RowResult, len(requests))
	for i, r := range requests {
		result, err := acknowledged(ctx, tx, c, r)
		if err != nil {
			return nil, err
		}
		out[i] = recordcommits.RowResult{RowID: result.JobID, JobID: result.JobID}
		if !result.Accounted {
			if err := a.Closure.accounts.AccountJobsTx(ctx, tx, []string{result.JobID}); err != nil {
				return nil, err
			}
			out[i].Changed, out[i].Outcome = true, string(progress.WriteAccounted)
		}
		worker, err := a.Closure.stoppedWorker(ctx, actor, result.ResultID)
		if err != nil {
			return nil, err
		}
		if worker != "" {
			if out[i].Facts, err = json.Marshal(api.ResultWorkerState{Worker: worker, WorkerStoppedWithWorkLeft: true}); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

// Committed releases the checklist's wait for the accounted results.
func (a *AcknowledgementRows) Committed(_ context.Context, c recordcommits.Commit, rows []recordcommits.RowResult) {
	jobs := make([]string, len(rows))
	for i, row := range rows {
		jobs[i] = row.JobID
	}
	a.Closure.Release(c.SessionID, jobs)
}

// acknowledged returns the worker result that a row stands for.
func acknowledged(ctx context.Context, tx *sql.Tx, c recordcommits.Commit, r recordrelations.WriteRequest) (workerrecords.WorkerResultRow, error) {
	id, _ := r.Values["task_id"].(string)
	if r.Op != recordrelations.RequestInsert || id == "" {
		return workerrecords.WorkerResultRow{}, fmt.Errorf("result_acknowledgements rows do not take %s of %q", r.Op, id)
	}
	results, err := workerrecords.ReadWorkerResultsTx(ctx, tx, c.SessionID, false, id)
	if err != nil {
		return workerrecords.WorkerResultRow{}, err
	}
	at := slices.IndexFunc(results, func(w workerrecords.WorkerResultRow) bool { return w.ResultID != "" })
	if at < 0 {
		return workerrecords.WorkerResultRow{}, &recordrelations.RequestInvalidError{Table: string(r.Relation), Reason: "result_unknown", RowID: id}
	}
	return results[at], nil
}
