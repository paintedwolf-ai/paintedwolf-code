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

// ChangeUndone is what a landed change is once a rewind took its files back.
// The landing itself stays recorded as landed.
const ChangeUndone = "undone"

// CurrentChange is what a recorded change state means now: a landing counts
// as landed only until a rewind undoes it.
func CurrentChange(changeState, undoneAt string) string {
	if changeState == ChangeLanded && undoneAt != "" {
		return ChangeUndone
	}
	return changeState
}

// Dispositions a settled result has before its changes reach a change state.
const (
	ResultUnaccounted = "unaccounted"
	ResultAccounted   = "accounted"
	ResultOpen        = "open"
)

// ResultDisposition names what became of a settled result: its current change,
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
	UndoneAt             string             `json:"undone_at,omitempty"`
	ShelveReason         string             `json:"shelve_reason,omitempty"`
	ChangedAt            string             `json:"changed_at,omitempty"`
	CriteriaOutcomes     []CriterionOutcome `json:"criteria_outcomes,omitempty"`
}

// Current is what became of the result's changes as of now.
func (d Disposition) Current() string { return CurrentChange(d.ChangeState, d.UndoneAt) }

func dispositionFromRow(d db.GetWorkerResultDispositionRow) Disposition {
	return Disposition{
		ResultID: d.ResultID, WorkerID: d.WorkerID, AccountedOperationID: d.AccountedOperationID,
		AccountedAt: d.AccountedAt.String, ChangeState: d.ChangeState, ChangeOperationID: d.ChangeOperationID,
		LandedChangeID: d.LandedChangeID.String, UndoneAt: d.UndoneAt, ShelveReason: d.ShelveReason, ChangedAt: d.ChangedAt.String,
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
func accountResultInTx(ctx context.Context, q *db.Queries, tx *sql.Tx, now string, actor Actor, op Op, resultID string) error {
	_, err := runInTx(ctx, q, now, actor, op, "account_result", resultID, tx, func(q *db.Queries, _ *sql.Tx) (Disposition, error) {
		return accountResultRow(ctx, q, now, actor, op, resultID)
	})
	if errors.Is(err, ErrAlreadyAccounted) {
		return nil
	}
	return err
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

// ChangeItem pairs one operation, result, and change update for atomic batching.
type ChangeItem struct {
	Op       Op
	ResultID string
	Change   Change
}

func validateChange(change *Change) error {
	change.LandedChangeID = strings.TrimSpace(change.LandedChangeID)
	change.ShelveReason = strings.TrimSpace(change.ShelveReason)
	change.AccountOperationID = strings.TrimSpace(change.AccountOperationID)
	switch change.State {
	case ChangeLanded:
		if change.LandedChangeID == "" || change.ShelveReason != "" {
			return ErrInvalidDisposition
		}
	case ChangeRejected:
		if change.LandedChangeID != "" || change.ShelveReason != "" {
			return ErrInvalidDisposition
		}
	case ChangeShelved:
		if change.LandedChangeID != "" || change.ShelveReason == "" {
			return ErrInvalidDisposition
		}
	default:
		return ErrInvalidDisposition
	}
	return nil
}

func setChangeInTx(ctx context.Context, q *db.Queries, tx *sql.Tx, now string, actor Actor, item ChangeItem) (Disposition, error) {
	if err := validateChange(&item.Change); err != nil {
		return Disposition{}, err
	}
	return runInTx(ctx, q, now, actor, item.Op, "set_change", []any{item.ResultID, item.Change}, tx, func(q *db.Queries, tx *sql.Tx) (Disposition, error) {
		w, owner, err := resultOwner(ctx, q, actor, item.ResultID)
		if err != nil {
			return Disposition{}, err
		}
		if item.Change.State == ChangeLanded {
			jobID, err := q.GetLandedChangeJobID(ctx, item.Change.LandedChangeID)
			if db.IsNoRows(err) || (err == nil && jobID != owner.WorkerJobID) {
				return Disposition{}, ErrInvalidDisposition
			}
			if err != nil {
				return Disposition{}, err
			}
		}
		n, err := q.SetWorkerResultChangeState(ctx, db.SetWorkerResultChangeStateParams{
			ResultID: item.ResultID, WorkerID: w.ID, ChangeState: item.Change.State, OperationID: item.Op.ID,
			LandedChangeID: nullString(item.Change.LandedChangeID), ShelveReason: item.Change.ShelveReason,
			ChangedAt: nullString(now),
		})
		if err != nil {
			return Disposition{}, err
		}
		if n == 0 {
			return Disposition{}, ErrDispositionFinal
		}
		if item.Change.AccountOperationID != "" {
			if err := accountResultInTx(ctx, q, tx, now, actor, Op{ID: item.Change.AccountOperationID}, item.ResultID); err != nil {
				return Disposition{}, err
			}
		}
		row, err := q.GetWorkerResultDisposition(ctx, item.ResultID)
		return dispositionFromRow(row), err
	})
}

// SetChange records a result's changes as landed, rejected or shelved.
// Shelved changes may later land or be rejected; landed and rejected are final.
// A landing names the landed-change receipt of the result's own job.
func (s *Store) SetChange(ctx context.Context, actor Actor, op Op, resultID string, change Change) (Disposition, error) {
	items, err := s.SetChanges(ctx, actor, []ChangeItem{{Op: op, ResultID: resultID, Change: change}})
	if err != nil {
		return Disposition{}, err
	}
	return items[0], nil
}

// SetChanges applies multiple result change updates in one transaction so
// carried changes and their target commit or roll back together.
func (s *Store) SetChanges(ctx context.Context, actor Actor, items []ChangeItem) ([]Disposition, error) {
	if len(items) == 0 {
		return nil, nil
	}
	for i := range items {
		if err := validateChange(&items[i].Change); err != nil {
			return nil, err
		}
	}
	tx, err := s.handle.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	q := s.q.WithTx(tx)
	now := s.stamp()
	out := make([]Disposition, 0, len(items))
	for _, item := range items {
		d, err := setChangeInTx(ctx, q, tx, now, actor, item)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return out, nil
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
		out = append(out, dispositionFromRow(db.GetWorkerResultDispositionRow(d)))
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
	if err != nil {
		return ResultRef{}, err
	}
	return ResultRef{
		ResultID: strings.TrimSpace(resultID),
		WorkerID: w.ID,
		JobID:    owner.WorkerJobID,
	}, nil
}

// ReadSnapshot starts a consistent read of the records.
func (s *Store) ReadSnapshot(ctx context.Context) (*sql.Tx, error) {
	return db.BeginReadSnapshot(ctx, s.handle)
}

// ChecklistResultsTx lists the results the session's checklist waits for.
func (s *Store) ChecklistResultsTx(ctx context.Context, tx *sql.Tx, sessionID string) ([]db.ListChecklistResultsRow, error) {
	return s.q.WithTx(tx).ListChecklistResults(ctx, sessionID)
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
