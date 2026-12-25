package workerrecords

import (
	"context"
	"database/sql"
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
	// Withdraws closes the worker as well, once its round has settled.
	Withdraws bool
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
	Withdraws     bool
	Reason        string
}

// RecordStopTx records a stop for a job that has not ended. The job never
// starts or repeats work afterwards. A person's or the host's stop also fences
// it; a running worker closes out for the coordinator's stop, so that one
// fences the job only when no executor holds it. The result says whether the
// job is fenced.
func RecordStopTx(ctx context.Context, q *db.Queries, jobID string, stop Stop, at string) (bool, error) {
	withdraws := int64(0)
	if stop.Withdraws {
		withdraws = 1
	}
	if _, err := q.InsertWorkerStop(ctx, db.InsertWorkerStopParams{
		ID: stop.ID, RequestedBy: string(stop.By), Reason: strings.TrimSpace(stop.Reason), Withdraws: withdraws, RequestedAt: at, JobID: jobID,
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
		out.add(row)
	}
	return out, nil
}

func (j *JobStop) add(row db.WorkerStops) {
	j.MessageSeq = max(j.MessageSeq, row.MessageSeq)
	j.ByCoordinator = j.ByCoordinator || StopRequester(row.RequestedBy) == StopByCoordinator
	j.Withdraws = j.Withdraws || row.Withdraws != 0
	if row.Reason != "" {
		j.Reason = row.Reason
	}
}

// JobStop reads what the stops recorded for a job amount to, or nil.
func (s *Store) JobStop(ctx context.Context, jobID string) (*JobStop, error) {
	return ReadJobStop(ctx, s.q, jobID)
}

// SessionStops reads the stops of every job a session started, by job.
func (s *Store) SessionStops(ctx context.Context, sessionID string) (map[string]*JobStop, error) {
	rows, err := s.q.ListSessionWorkerStops(ctx, nullString(sessionID))
	if err != nil {
		return nil, err
	}
	out := map[string]*JobStop{}
	for _, row := range rows {
		if out[row.WorkerJobID] == nil {
			out[row.WorkerJobID] = &JobStop{}
		}
		out[row.WorkerJobID].add(row)
	}
	return out, nil
}

// RequestStop records the coordinator's stop for the worker's unsettled round
// and returns that round's job, or empty when the worker has none.
func (s *Store) RequestStop(ctx context.Context, actor Actor, op Op, workerID, reason string) (string, error) {
	return s.requestStop(ctx, actor, workerID, Stop{ID: op.ID, By: StopByCoordinator, Reason: reason})
}

// Withdraw stops a worker that has not run and closes it, at once or together
// with the settlement of its waiting round, whose job it returns.
func (s *Store) Withdraw(ctx context.Context, actor Actor, op Op, workerID, reason string) (string, error) {
	jobID, err := s.requestStop(ctx, actor, workerID, Stop{ID: op.ID, By: StopByCoordinator, Reason: reason, Withdraws: true})
	if err != nil || jobID != "" {
		return jobID, err
	}
	_, err = s.Close(ctx, actor, op, workerID, withdrawalReason(reason))
	return "", err
}

func (s *Store) requestStop(ctx context.Context, actor Actor, workerID string, stop Stop) (string, error) {
	if err := actor.check(); err != nil {
		return "", err
	}
	var jobID string
	err := s.transact(ctx, func(q *db.Queries, _ *sql.Tx) error {
		w, err := coordinatorWorker(ctx, q, actor, workerID)
		if err != nil {
			return err
		}
		round, err := q.GetUnsettledWorkerRound(ctx, w.ID)
		if db.IsNoRows(err) {
			return nil
		}
		if err != nil {
			return err
		}
		jobID = round.JobID
		_, err = RecordStopTx(ctx, q, jobID, stop, s.stamp())
		return err
	})
	if err != nil {
		return "", err
	}
	return jobID, nil
}

// SettleWithdrawal closes a worker whose withdrawal its last round has now
// settled for. Any other worker stays open.
func SettleWithdrawal(ctx context.Context, q *db.Queries, w db.Workers, stop *JobStop, now string) error {
	if stop == nil || !stop.Withdraws || w.ClosedAt.Valid {
		return nil
	}
	return closeWorker(ctx, q, w.ID, w.SessionID, withdrawalReason(stop.Reason), now)
}

func withdrawalReason(reason string) string {
	if reason = strings.TrimSpace(reason); reason != "" {
		return reason
	}
	return CloseWithdrawn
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
