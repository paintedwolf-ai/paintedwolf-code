package progressclosure

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// AcknowledgementRows applies the result_acknowledgements relation. A row
// accounts for a worker's result by its handle.
type AcknowledgementRows struct{ Closure *Service }

// AcknowledgementPreparer states with each row whether the worker behind the
// result stopped with work left. The roster is read outside the commit's
// transaction.
type AcknowledgementPreparer struct {
	Closure  *Service
	Database *db.Store
}

var (
	_ recordcommits.Preparer = AcknowledgementPreparer{}
	_ recordcommits.Service  = (*AcknowledgementRows)(nil)
	_ recordcommits.Notified = (*AcknowledgementRows)(nil)
)

// Prepare leaves a row without a worker's result to Validate.
func (p AcknowledgementPreparer) Prepare(ctx context.Context, c recordcommits.Commit, requests []recordrelations.WriteRequest) ([]json.RawMessage, error) {
	results, err := p.results(ctx, c, requests)
	if err != nil {
		return nil, err
	}
	actor := coordinatorOf(c)
	out := make([]json.RawMessage, len(requests))
	for i, result := range results {
		worker, err := p.Closure.stoppedWorker(ctx, actor, result)
		if err != nil {
			return nil, err
		}
		if worker == "" {
			continue
		}
		if out[i], err = json.Marshal(api.ResultWorkerState{Worker: worker, WorkerStoppedWithWorkLeft: true}); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// results are the handles of the rows' results, empty where there is none.
func (p AcknowledgementPreparer) results(ctx context.Context, c recordcommits.Commit, requests []recordrelations.WriteRequest) ([]string, error) {
	tx, err := p.Database.BeginReadTx(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	out := make([]string, len(requests))
	for i, r := range requests {
		result, err := p.Closure.acknowledged(ctx, tx, c, r)
		var unknown *recordrelations.RequestInvalidError
		if err != nil && !errors.As(err, &unknown) {
			return nil, err
		}
		out[i] = result.ResultID
	}
	return out, nil
}

// Act states the update_progress call that accounts for the task's result.
func (a *AcknowledgementRows) Act(r recordrelations.WriteRequest) (recordcommits.Act, error) {
	return recordcommits.Act{Args: map[string]any{"acknowledge_results": []any{r.Values["result_ref"]}}}, nil
}

// Validate refuses a handle without a worker's result.
func (a *AcknowledgementRows) Validate(ctx context.Context, tx *sql.Tx, c recordcommits.Commit, _ recordcommits.Owed, requests []recordrelations.WriteRequest) error {
	for _, r := range requests {
		if _, err := a.Closure.acknowledged(ctx, tx, c, r); err != nil {
			return err
		}
	}
	return nil
}

// Apply accounts for the results. One that was accounted for stays as it is.
func (a *AcknowledgementRows) Apply(ctx context.Context, tx *sql.Tx, c recordcommits.Commit, requests []recordrelations.WriteRequest) ([]recordcommits.RowResult, error) {
	out := make([]recordcommits.RowResult, len(requests))
	for i, r := range requests {
		result, err := a.Closure.acknowledged(ctx, tx, c, r)
		if err != nil {
			return nil, err
		}
		out[i] = recordcommits.RowResult{RowID: result.ResultID, JobID: result.JobID, Facts: r.Prepared}
		if !result.Accounted {
			if err := a.Closure.accounts.AccountJobsTx(ctx, tx, []string{result.JobID}); err != nil {
				return nil, err
			}
			out[i].Changed, out[i].Outcome = true, string(progress.WriteAccounted)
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

func coordinatorOf(c recordcommits.Commit) workerrecords.Actor {
	return workerrecords.Actor{SessionID: c.SessionID, Role: workerrecords.RoleCoordinator, PrincipalID: c.Principal}
}

// acknowledged returns the worker result that a row stands for.
func (s *Service) acknowledged(ctx context.Context, tx *sql.Tx, c recordcommits.Commit, r recordrelations.WriteRequest) (workerrecords.WorkerResultRow, error) {
	id, _ := r.Values["result_ref"].(string)
	if r.Op != recordrelations.RequestInsert || id == "" {
		return workerrecords.WorkerResultRow{}, fmt.Errorf("result_acknowledgements rows do not take %s of %q", r.Op, id)
	}
	ref, err := s.accounts.ResolveResultForAckTx(ctx, tx, coordinatorOf(c), id)
	if err != nil && !errors.Is(err, workerrecords.ErrResultNotFound) {
		return workerrecords.WorkerResultRow{}, err
	}
	var results []workerrecords.WorkerResultRow
	if err == nil {
		if results, err = workerrecords.ReadWorkerResultsTx(ctx, tx, c.SessionID, false, ref.JobID); err != nil {
			return workerrecords.WorkerResultRow{}, err
		}
	}
	at := slices.IndexFunc(results, func(w workerrecords.WorkerResultRow) bool { return w.ResultID == id })
	if at < 0 {
		return workerrecords.WorkerResultRow{}, &recordrelations.RequestInvalidError{Table: string(r.Relation), Reason: string(recordrelations.ReasonResultUnknown), RowID: id}
	}
	return results[at], nil
}
