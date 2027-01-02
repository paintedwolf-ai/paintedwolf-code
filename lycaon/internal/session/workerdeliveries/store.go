// Package workerdeliveries keeps the accepted report of each worker job. A job
// delivers once, by a row of the deliveries relation.
package workerdeliveries

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/pkg/api"
)

// Delivery is the accepted report of one worker job.
type Delivery struct {
	JobID      string
	Report     *api.WorkerReportAcceptance
	ToolCallID string
	// SourceRevision and SourceRootDigest name the workspace content when the
	// job delivered. Both are empty when it could not be read.
	SourceRevision   string
	SourceRootDigest string
	AcceptedAt       time.Time
}

// Reader finds a job's delivery.
type Reader interface {
	// Get reports false only for a job that has delivered nothing.
	Get(ctx context.Context, jobID string) (Delivery, bool, error)
}

// Find returns a job's delivery, or nil when it has delivered nothing.
func Find(ctx context.Context, r Reader, jobID string) (*Delivery, error) {
	if r == nil {
		return nil, errors.New("worker delivery reader unavailable")
	}
	d, found, err := r.Get(ctx, jobID)
	if err != nil || !found {
		return nil, err
	}
	return &d, nil
}

// Store is the durable home of deliveries.
type Store struct {
	db      db.Handle
	queries *db.Queries
}

var _ Reader = (*Store)(nil)

// New binds a store to the main database.
func New(handle db.Handle) *Store { return &Store{db: handle, queries: db.New(handle)} }

// Get reads the delivery of a job.
func (s *Store) Get(ctx context.Context, jobID string) (Delivery, bool, error) {
	return Read(ctx, s.queries, jobID)
}

// Read reads the delivery of a job inside the caller's transaction.
func Read(ctx context.Context, q *db.Queries, jobID string) (Delivery, bool, error) {
	row, err := q.GetWorkerDelivery(ctx, jobID)
	if errors.Is(err, sql.ErrNoRows) {
		return Delivery{}, false, nil
	}
	if err != nil {
		return Delivery{}, false, fmt.Errorf("read worker delivery: %w", err)
	}
	d, err := decode(row)
	return d, err == nil, err
}

// OfSession lists what the jobs of a worker's session delivered, oldest first.
func (s *Store) OfSession(ctx context.Context, sessionID string) ([]Delivery, error) {
	rows, err := s.queries.ListSessionWorkerDeliveries(ctx, sql.NullString{String: sessionID, Valid: true})
	if err != nil {
		return nil, fmt.Errorf("list worker deliveries: %w", err)
	}
	out := make([]Delivery, len(rows))
	for i, row := range rows {
		if out[i], err = decode(row); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// accept records a job's report. A job that has delivered is refused.
func accept(ctx context.Context, q *db.Queries, d Delivery) error {
	if err := complete(d.Report); err != nil {
		return err
	}
	if d.JobID == "" || d.Report.WorkerID != d.JobID {
		return fmt.Errorf("report of job %q does not belong to job %q", d.Report.WorkerID, d.JobID)
	}
	raw, err := json.Marshal(d.Report)
	if err != nil {
		return fmt.Errorf("encode worker report: %w", err)
	}
	n, err := q.InsertWorkerDelivery(ctx, db.InsertWorkerDeliveryParams{
		JobID: d.JobID, ReportJson: string(raw), ToolCallID: d.ToolCallID, AcceptedAt: timelayout.Format(time.Now().UTC()),
	})
	if err != nil {
		return fmt.Errorf("record worker delivery: %w", err)
	}
	if n == 0 {
		return errDelivered(d.JobID)
	}
	return nil
}

// Seal names the workspace content a job delivered. The first answer stays.
func (s *Store) Seal(ctx context.Context, jobID, revision, rootDigest string) error {
	if revision == "" || rootDigest == "" {
		return nil
	}
	return s.queries.SealWorkerDelivery(ctx, db.SealWorkerDeliveryParams{SourceRevision: revision, SourceRootDigest: rootDigest, JobID: jobID})
}

// errDelivered refuses a second report of one job.
func errDelivered(jobID string) *toolrejection.ToolReject {
	return &toolrejection.ToolReject{Code: policycode.CompleteLegRoundDelivered, Data: map[string]any{"reason": "round_delivered", "job_id": jobID}}
}

func complete(r *api.WorkerReportAcceptance) error {
	if r == nil || r.WorkerID == "" || r.Report == nil || r.Grounding == nil {
		return errors.New("worker report is incomplete")
	}
	return nil
}

func decode(row db.WorkerDeliveries) (Delivery, error) {
	d := Delivery{
		JobID: row.JobID, ToolCallID: row.ToolCallID,
		SourceRevision: row.SourceRevision, SourceRootDigest: row.SourceRootDigest,
	}
	if err := json.Unmarshal([]byte(row.ReportJson), &d.Report); err != nil {
		return Delivery{}, fmt.Errorf("decode the report of job %q: %w", row.JobID, err)
	}
	if err := complete(d.Report); err != nil {
		return Delivery{}, fmt.Errorf("job %q: %w", row.JobID, err)
	}
	var err error
	if d.AcceptedAt, err = time.Parse(time.RFC3339Nano, row.AcceptedAt); err != nil {
		return Delivery{}, fmt.Errorf("read when job %q delivered: %w", row.JobID, err)
	}
	return d, nil
}
