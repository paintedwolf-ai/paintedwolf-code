package workerrecords

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"

	"github.com/lycaon/lycaon/internal/db"
)

// Change states a result's changes can reach.
const (
	ChangeLanded   = "landed"
	ChangeRejected = "rejected"
	ChangeShelved  = "shelved"
)

// Dispositions a settled result has before its changes reach a change state.
const (
	ResultUnaccounted = "unaccounted"
	ResultAccounted   = "accounted"
	ResultOpen        = "open"
)

// ResultDisposition names what became of a settled result: its change state,
// else open for a file result, else whether it was accounted for.
func ResultDisposition(changeState string, fileResult bool, accountedAt string) string {
	switch {
	case changeState != "":
		return changeState
	case fileResult:
		return ResultOpen
	case accountedAt != "":
		return ResultAccounted
	}
	return ResultUnaccounted
}

// CriterionOutcome records whether one typed completion criterion passed when
// a worker round settled.
type CriterionOutcome struct {
	Criterion string `json:"criterion"`
	Passed    bool   `json:"passed"`
	Detail    string `json:"detail,omitempty"`
}

// Disposition is how a result was handled.
type Disposition struct {
	ResultID             string             `json:"result_id"`
	WorkerID             string             `json:"worker_id"`
	AccountedOperationID string             `json:"accounted_operation_id,omitempty"`
	AccountedAt          string             `json:"accounted_at,omitempty"`
	ChangeState          string             `json:"change_state,omitempty"`
	ChangeOperationID    string             `json:"change_operation_id,omitempty"`
	LandedChangeID       string             `json:"landed_change_id,omitempty"`
	ShelveReason         string             `json:"shelve_reason,omitempty"`
	ChangedAt            string             `json:"changed_at,omitempty"`
	CriteriaOutcomes     []CriterionOutcome `json:"criteria_outcomes,omitempty"`
}

func dispositionFromRow(d db.WorkerResultDispositions) Disposition {
	return Disposition{
		ResultID: d.ResultID, WorkerID: d.WorkerID, AccountedOperationID: d.AccountedOperationID,
		AccountedAt: d.AccountedAt.String, ChangeState: d.ChangeState, ChangeOperationID: d.ChangeOperationID,
		LandedChangeID: d.LandedChangeID.String, ShelveReason: d.ShelveReason, ChangedAt: d.ChangedAt.String,
		CriteriaOutcomes: DecodeCriteriaOutcomes(d.CriteriaOutcomesJson),
	}
}

// EncodeCriteriaOutcomes serializes criterion outcomes for storage.
func EncodeCriteriaOutcomes(outcomes []CriterionOutcome) string {
	if len(outcomes) == 0 {
		return "[]"
	}
	raw, err := json.Marshal(outcomes)
	if err != nil {
		return "[]"
	}
	return string(raw)
}

// DecodeCriteriaOutcomes decodes stored criterion outcomes.
func DecodeCriteriaOutcomes(raw string) []CriterionOutcome {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "[]" {
		return nil
	}
	var out []CriterionOutcome
	if err := json.Unmarshal([]byte(raw), &out); err != nil || len(out) == 0 {
		return nil
	}
	return out
}

// A settled result can still be acknowledged after its worker closes.
func resultOwner(ctx context.Context, q *db.Queries, actor Actor, resultID string) (db.Workers, db.GetWorkerResultOwnerRow, error) {
	owner, err := q.GetWorkerResultOwner(ctx, strings.TrimSpace(resultID))
	if db.IsNoRows(err) {
		return db.Workers{}, owner, ErrResultNotFound
	}
	if err != nil {
		return db.Workers{}, owner, err
	}
	w, err := coordinatorWorkerAnyState(ctx, q, actor, owner.WorkerID)
	if errors.Is(err, ErrWorkerNotFound) {
		return db.Workers{}, owner, ErrResultNotFound
	}
	return w, owner, err
}

// SettledJobs checks the same ownership as accounting without acknowledging results.
func (s *Store) SettledJobs(ctx context.Context, sessionID string, jobs []string) (bool, error) {
	actor := Actor{SessionID: sessionID, Role: RoleCoordinator, PrincipalID: sessionID}
	if err := actor.check(); err != nil {
		return false, err
	}
	for _, job := range jobs {
		names, ok, err := s.NamesByJob(ctx, job)
		if err != nil || !ok || names.Handle == "" {
			return false, err
		}
		_, _, err = resultOwner(ctx, s.q, actor, names.Handle)
		if errors.Is(err, ErrResultNotFound) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
	}
	return true, nil
}

// AccountResult acknowledges a result without landing its changes.
func (s *Store) AccountResult(ctx context.Context, actor Actor, op Op, resultID string) (Disposition, error) {
	return run(ctx, s, actor, op, "account_result", resultID, func(q *db.Queries, _ *sql.Tx) (Disposition, error) {
		return accountResultRow(ctx, q, s.stamp(), actor, op, resultID)
	})
}

// A replay returns a prior disposition without writing it in this transaction.
// Only a new acknowledgement belongs on the enclosing operation's receipt.
func accountResultInTx(ctx context.Context, q *db.Queries, tx *sql.Tx, now string, actor Actor, op Op, resultID string) (bool, error) {
	written := false
	_, err := runInTx(ctx, q, now, actor, op, "account_result", resultID, tx, func(q *db.Queries, _ *sql.Tx) (Disposition, error) {
		d, err := accountResultRow(ctx, q, now, actor, op, resultID)
		written = err == nil
		return d, err
	})
	if errors.Is(err, ErrAlreadyAccounted) {
		return false, nil
	}
	return written && err == nil, err
}

func accountResultRow(ctx context.Context, q *db.Queries, now string, actor Actor, op Op, resultID string) (Disposition, error) {
	w, _, err := resultOwner(ctx, q, actor, resultID)
	if err != nil {
		return Disposition{}, err
	}
	n, err := q.AccountWorkerResult(ctx, db.AccountWorkerResultParams{
		ResultID: resultID, WorkerID: w.ID, OperationID: op.ID, AccountedAt: nullString(now),
	})
	if err != nil {
		return Disposition{}, err
	}
	if n == 0 {
		return Disposition{}, ErrAlreadyAccounted
	}
	row, err := q.GetWorkerResultDisposition(ctx, resultID)
	return dispositionFromRow(row), err
}

// Change records what happened to a result's changes.
// When AccountOperationID is set, the result is accounted for in the same
// transaction as the change state update.
type Change struct {
	State              string `json:"state"`
	LandedChangeID     string `json:"landed_change_id,omitempty"`
	ShelveReason       string `json:"shelve_reason,omitempty"`
	AccountOperationID string `json:"account_operation_id,omitempty"`
}

// SetChange records a result's changes as landed, rejected or shelved.
// Shelved changes may later land or be rejected; landed and rejected are final.
// A landing names the landed-change receipt of the result's own job.
func (s *Store) SetChange(ctx context.Context, actor Actor, op Op, resultID string, change Change) (Disposition, error) {
	change.LandedChangeID = strings.TrimSpace(change.LandedChangeID)
	change.ShelveReason = strings.TrimSpace(change.ShelveReason)
	change.AccountOperationID = strings.TrimSpace(change.AccountOperationID)
	switch change.State {
	case ChangeLanded:
		if change.LandedChangeID == "" || change.ShelveReason != "" {
			return Disposition{}, ErrInvalidDisposition
		}
	case ChangeRejected:
		if change.LandedChangeID != "" || change.ShelveReason != "" {
			return Disposition{}, ErrInvalidDisposition
		}
	case ChangeShelved:
		if change.LandedChangeID != "" || change.ShelveReason == "" {
			return Disposition{}, ErrInvalidDisposition
		}
	default:
		return Disposition{}, ErrInvalidDisposition
	}
	return run(ctx, s, actor, op, "set_change", []any{resultID, change}, func(q *db.Queries, tx *sql.Tx) (Disposition, error) {
		w, owner, err := resultOwner(ctx, q, actor, resultID)
		if err != nil {
			return Disposition{}, err
		}
		if change.State == ChangeLanded {
			jobID, err := q.GetLandedChangeJobID(ctx, change.LandedChangeID)
			if db.IsNoRows(err) || (err == nil && jobID != owner.WorkerJobID) {
				return Disposition{}, ErrInvalidDisposition
			}
			if err != nil {
				return Disposition{}, err
			}
		}
		now := s.stamp()
		n, err := q.SetWorkerResultChangeState(ctx, db.SetWorkerResultChangeStateParams{
			ResultID: resultID, WorkerID: w.ID, ChangeState: change.State, OperationID: op.ID,
			LandedChangeID: nullString(change.LandedChangeID), ShelveReason: change.ShelveReason,
			ChangedAt: nullString(now),
		})
		if err != nil {
			return Disposition{}, err
		}
		if n == 0 {
			return Disposition{}, ErrDispositionFinal
		}
		if change.AccountOperationID != "" {
			if _, err := accountResultInTx(ctx, q, tx, now, actor, Op{ID: change.AccountOperationID}, resultID); err != nil {
				return Disposition{}, err
			}
		}
		row, err := q.GetWorkerResultDisposition(ctx, resultID)
		return dispositionFromRow(row), err
	})
}

// Dispositions lists the recorded dispositions of a worker's results.
func (s *Store) Dispositions(ctx context.Context, actor Actor, workerID string) ([]Disposition, error) {
	if err := actor.check(); err != nil {
		return nil, err
	}
	w, _, err := loadWorker(ctx, s.q, actor, workerID)
	if err != nil {
		return nil, err
	}
	rows, err := s.q.ListWorkerResultDispositions(ctx, w.ID)
	if err != nil {
		return nil, err
	}
	out := make([]Disposition, 0, len(rows))
	for _, d := range rows {
		out = append(out, dispositionFromRow(d))
	}
	return out, nil
}

// ResultRef locates a result: its worker, its job and, once landed, its
// landed-change receipt.
type ResultRef struct {
	ResultID       string `json:"result_id"`
	WorkerID       string `json:"worker_id"`
	JobID          string `json:"job_id"`
	LandedChangeID string `json:"landed_change_id,omitempty"`
}

// Result resolves a result for its worker's coordinator, also when the worker is closed: what its
// result still admits is derived from the worker's state.
func (s *Store) Result(ctx context.Context, actor Actor, resultID string) (ResultRef, error) {
	if err := actor.check(); err != nil {
		return ResultRef{}, err
	}
	w, owner, err := resultOwner(ctx, s.q, actor, resultID)
	if err != nil {
		return ResultRef{}, err
	}
	ref := ResultRef{ResultID: strings.TrimSpace(resultID), WorkerID: w.ID, JobID: owner.WorkerJobID}
	landed, err := s.q.GetLandedChangeIDByWorkerJobID(ctx, owner.WorkerJobID)
	switch {
	case err == nil:
		ref.LandedChangeID = landed
	case !db.IsNoRows(err):
		return ResultRef{}, err
	}
	return ref, nil
}

// ResultAnyState resolves a result for its coordinator even after its worker
// has closed.
func (s *Store) ResultAnyState(ctx context.Context, actor Actor, resultID string) (ResultRef, error) {
	if err := actor.check(); err != nil {
		return ResultRef{}, err
	}
	w, owner, err := resultOwner(ctx, s.q, actor, resultID)
	if err != nil {
		return ResultRef{}, err
	}
	ref := ResultRef{ResultID: strings.TrimSpace(resultID), WorkerID: w.ID, JobID: owner.WorkerJobID}
	landed, err := s.q.GetLandedChangeIDByWorkerJobID(ctx, owner.WorkerJobID)
	switch {
	case err == nil:
		ref.LandedChangeID = landed
	case !db.IsNoRows(err):
		return ResultRef{}, err
	}
	return ref, nil
}

// ResolveResultForAckTx resolves a settled result handle for its coordinator
// across both open and closed workers within tx.
func (s *Store) ResolveResultForAckTx(ctx context.Context, tx *sql.Tx, actor Actor, resultID string) (ResultRef, error) {
	if err := actor.check(); err != nil {
		return ResultRef{}, err
	}
	q := s.q
	if tx != nil {
		q = s.q.WithTx(tx)
	}
	w, owner, err := resultOwner(ctx, q, actor, resultID)
	if errors.Is(err, ErrCoordinatorOnly) {
		return ResultRef{}, ErrResultNotFound
	}
	if err != nil {
		return ResultRef{}, err
	}
	return ResultRef{
		ResultID: strings.TrimSpace(resultID),
		WorkerID: w.ID,
		JobID:    owner.WorkerJobID,
	}, nil
}

// AccountJobsTx records durable result accounting for jobIDs inside tx.
func (s *Store) AccountJobsTx(ctx context.Context, tx *sql.Tx, jobIDs []string) error {
	q := s.q
	if tx != nil {
		q = s.q.WithTx(tx)
	}
	now := s.stamp()
	for _, id := range jobIDs {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if _, err := q.AccountWorkerResultsByJob(ctx, db.AccountWorkerResultsByJobParams{
			OperationID: "progress_acknowledgement:" + id,
			AccountedAt: nullString(now),
			JobID:       id,
		}); err != nil {
			return err
		}
	}
	return nil
}
