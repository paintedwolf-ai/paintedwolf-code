package store

import (
	"context"
	"encoding/json"
	"errors"
	"slices"

	"github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/pkg/api"
)

// ErrWorkerNoticeObsolete rolls back a kick that lost its claim during staging.
var ErrWorkerNoticeObsolete = errors.New("worker notice no longer pending")

var errPresentationConflict = errors.New("worker result presentation changed during output replay")

type workerRoutes map[string]db.InsertWorkerResultPresentationParams

// The output and its presentations share a transaction. Only the committed
// batch can retire tickets on the admitted lease.
func settleWorkerPresentations(ctx context.Context, q *db.Queries, out ModelOutput, replay bool) ([]api.WorkerResultRef, error) {
	if !replay && len(out.WorkerNotices) == 0 && len(out.WorkerResults) == 0 && len(out.WorkerSummaries) == 0 {
		return nil, nil
	}
	routes := workerRoutes{}
	for _, messageID := range out.WorkerNotices {
		id, err := q.ReadWorkerResultNotice(ctx, db.ReadWorkerResultNoticeParams{SessionID: out.SessionID, MessageID: messageID})
		if db.IsNoRows(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		owner, err := q.ReadWorkerPresentationOwner(ctx, db.ReadWorkerPresentationOwnerParams{ResultID: id, ParentSessionID: db.NullString(out.SessionID)})
		if db.IsNoRows(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if owner.Presented.Valid && owner.OutputID != out.ID {
			continue
		}
		routes[id] = db.InsertWorkerResultPresentationParams{ResultID: id, OutputID: db.NullString(out.ID), NoticeID: messageID}
	}
	batch, err := routes.addBatch(ctx, q, out)
	if err != nil {
		return nil, err
	}
	if err := routes.addSummaries(ctx, q, out); err != nil {
		return nil, err
	}
	if replay {
		return batch, routes.checkReplay(ctx, q, out)
	}
	for _, route := range routes {
		if err := q.InsertWorkerResultPresentation(ctx, route); err != nil {
			return nil, err
		}
	}
	return batch, nil
}

func (routes workerRoutes) addBatch(ctx context.Context, q *db.Queries, out ModelOutput) ([]api.WorkerResultRef, error) {
	if out.ResumeLease == "" || len(out.WorkerResults) == 0 || len(out.WorkerClaims) == 0 {
		return nil, nil
	}
	raw, err := q.ReadWorkerResumeWinner(ctx, db.ReadWorkerResumeWinnerParams{SessionID: out.SessionID, LeaseID: out.ResumeLease, AttemptID: out.TurnAttemptID})
	if db.IsNoRows(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var winner await.Condition
	if err := json.Unmarshal([]byte(raw.String), &winner); err != nil {
		return nil, err
	}
	if winner.Kind != await.AllWorkersIdle {
		return nil, nil
	}
	var batch []api.WorkerResultRef
	for _, ref := range out.WorkerResults {
		// A summary beside its own kick is repeated context.
		if _, seen := routes[ref.ResultID]; seen {
			continue
		}
		owner, err := q.ReadWorkerPresentationOwner(ctx, db.ReadWorkerPresentationOwnerParams{ResultID: ref.ResultID, ParentSessionID: db.NullString(out.SessionID)})
		if db.IsNoRows(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if owner.JobID != ref.JobID || owner.Status != string(api.WorkerStatusComplete) || owner.Attempt <= 0 || (ref.Attempt != 0 && int(owner.Attempt) != ref.Attempt) {
			continue
		}
		if owner.Presented.Valid && owner.OutputID != out.ID || !owner.Presented.Valid && owner.AccountedAt.Valid {
			continue
		}
		if _, ok := out.WorkerClaims[await.WorkerClaim{JobID: owner.JobID, Attempt: int(owner.Attempt)}]; !ok {
			continue
		}
		ref.Attempt = int(owner.Attempt)
		batch = append(batch, ref)
		routes[ref.ResultID] = db.InsertWorkerResultPresentationParams{ResultID: ref.ResultID, OutputID: db.NullString(out.ID), LeaseID: out.ResumeLease}
	}
	return batch, nil
}

// addSummaries records results shown via persisted worker_summary messages in
// the request when neither a kick notice nor an all_workers_idle batch claim
// already recorded them.
func (routes workerRoutes) addSummaries(ctx context.Context, q *db.Queries, out ModelOutput) error {
	for _, messageID := range out.WorkerSummaries {
		row, err := q.ReadWorkerSummaryMessage(ctx, db.ReadWorkerSummaryMessageParams{
			SessionID: out.SessionID,
			MessageID: messageID,
		})
		if db.IsNoRows(err) {
			continue
		}
		if err != nil {
			return err
		}
		if row.ResultID == "" || row.JobID == "" {
			continue
		}
		if _, seen := routes[row.ResultID]; seen {
			continue
		}
		owner, err := q.ReadWorkerPresentationOwner(ctx, db.ReadWorkerPresentationOwnerParams{
			ResultID:        row.ResultID,
			ParentSessionID: db.NullString(out.SessionID),
		})
		if db.IsNoRows(err) {
			continue
		}
		if err != nil {
			return err
		}
		if owner.JobID != row.JobID {
			continue
		}
		if owner.Presented.Valid && owner.OutputID != out.ID {
			continue
		}
		routes[row.ResultID] = db.InsertWorkerResultPresentationParams{
			ResultID:  row.ResultID,
			OutputID:  db.NullString(out.ID),
			SummaryID: messageID,
		}
	}
	return nil
}

// A retained route still proves replay identity after a lease, notice or
// attempt is pruned. It cannot release a new ticket.
func (routes workerRoutes) checkReplay(ctx context.Context, q *db.Queries, out ModelOutput) error {
	stored, err := q.ListWorkerResultPresentations(ctx, db.NullString(out.ID))
	if err != nil {
		return err
	}
	for _, record := range stored {
		if route, found := routes[record.ResultID]; found {
			if record.LeaseID != route.LeaseID || record.NoticeID != route.NoticeID || record.SummaryID != route.SummaryID {
				return errPresentationConflict
			}
			delete(routes, record.ResultID)
			continue
		}
		if record.NoticeID != "" && slices.Contains(out.WorkerNotices, record.NoticeID) {
			continue
		}
		if record.SummaryID != "" && slices.Contains(out.WorkerSummaries, record.SummaryID) {
			continue
		}
		if record.LeaseID == "" || record.LeaseID != out.ResumeLease || !slices.ContainsFunc(out.WorkerResults, func(ref api.WorkerResultRef) bool {
			return ref.ResultID == record.ResultID && ref.JobID == record.WorkerJobID && (!record.Attempt.Valid || ref.Attempt == 0 || int64(ref.Attempt) == record.Attempt.Int64)
		}) {
			return errPresentationConflict
		}
	}
	if len(routes) != 0 {
		return errPresentationConflict
	}
	return nil
}

// WorkerPresentation reads the winning claim even before a result is shown.
func (s *Repositories) WorkerPresentation(ctx context.Context, sessionID, jobID string) (int, bool, error) {
	row, err := s.core.queries.ReadCommittedWorkerPresentation(ctx, db.ReadCommittedWorkerPresentationParams{JobID: jobID, ParentSessionID: db.NullString(sessionID)})
	if db.IsNoRows(err) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return int(row.Attempt.Int64), row.Presented.Valid, nil
}
