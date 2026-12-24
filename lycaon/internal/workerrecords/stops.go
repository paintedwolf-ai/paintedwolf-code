package workerrecords

import (
	"context"
	"strings"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/db"
)

// StopRequester says who asked for a stop.
type StopRequester string

const (
	StopByCoordinator StopRequester = "coordinator"
	StopByPerson      StopRequester = "person"
	StopByHost        StopRequester = "host"
)

// Stop is one request to end a job. Its ID tells a repetition, which changes
// nothing, from another stop, which also covers the messages sent in between.
type Stop struct {
	ID     string
	By     StopRequester
	Reason string
}

// NewStop is a stop that nothing repeats under its ID.
func NewStop(by StopRequester, reason string) Stop {
	return Stop{ID: uuid.NewString(), By: by, Reason: reason}
}

// JobStop is what the stops recorded for a job amount to.
type JobStop struct {
	// MessageSeq is the worker's last message at the latest stop.
	MessageSeq    int64
	ByCoordinator bool
	Reason        string
}

// RecordStopTx records a stop for a job that has not ended. The job never
// starts or repeats work afterwards. A person's or the host's stop also fences
// it; a running worker closes out for the coordinator's stop, so that one
// fences the job only when no executor holds it. The result says whether the
// job is fenced.
func RecordStopTx(ctx context.Context, q *db.Queries, jobID string, stop Stop, at string) (bool, error) {
	if _, err := q.InsertWorkerStop(ctx, db.InsertWorkerStopParams{
		ID: stop.ID, RequestedBy: string(stop.By), Reason: strings.TrimSpace(stop.Reason), RequestedAt: at, JobID: jobID,
	}); err != nil {
		return false, err
	}
	if stop.By == StopByCoordinator {
		n, err := q.FenceIdleWorkerJob(ctx, db.FenceIdleWorkerJobParams{RequestedAt: nullString(at), ID: jobID})
		return n == 1, err
	}
	n, err := q.RequestWorkerCancellation(ctx, db.RequestWorkerCancellationParams{RequestedAt: nullString(at), ID: jobID})
	return n == 1, err
}

// ReadJobStop reports the stops recorded for a job, or nil when nobody asked.
func ReadJobStop(ctx context.Context, q *db.Queries, jobID string) (*JobStop, error) {
	rows, err := q.ListWorkerJobStops(ctx, jobID)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	out := &JobStop{}
	for _, row := range rows {
		out.MessageSeq = max(out.MessageSeq, row.MessageSeq)
		out.ByCoordinator = out.ByCoordinator || StopRequester(row.RequestedBy) == StopByCoordinator
		if row.Reason != "" {
			out.Reason = row.Reason
		}
	}
	return out, nil
}

// RequestStop records the coordinator's stop for the worker's unsettled round
// and returns that round's job, or empty when the worker has none.
func (s *Store) RequestStop(ctx context.Context, actor Actor, op Op, workerID, reason string) (string, error) {
	if err := actor.check(); err != nil {
		return "", err
	}
	tx, err := s.handle.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback() }()
	q := s.q.WithTx(tx)
	w, err := coordinatorWorker(ctx, q, actor, workerID)
	if err != nil {
		return "", err
	}
	round, err := q.GetUnsettledWorkerRound(ctx, w.ID)
	if db.IsNoRows(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if _, err := RecordStopTx(ctx, q, round.JobID, Stop{ID: op.ID, By: StopByCoordinator, Reason: reason}, s.stamp()); err != nil {
		return "", err
	}
	return round.JobID, tx.Commit()
}

// RequestedStop returns the reason of the coordinator's stop that the running
// round of childSessionID has yet to close out for.
func (s *Store) RequestedStop(ctx context.Context, childSessionID string) (reason string, requested bool, err error) {
	reason, err = s.q.GetRequestedWorkerStop(ctx, nullString(strings.TrimSpace(childSessionID)))
	if db.IsNoRows(err) {
		return "", false, nil
	}
	return reason, err == nil, err
}
