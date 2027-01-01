package workerdeliveries

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/pkg/api"
)

// InsertSchema names the operation schema that describes a delivery's columns.
const InsertSchema = "deliveries_insert"

// Rows applies inserts into the deliveries relation. The report is checked when
// its statement commits and recorded when the command ends.
type Rows struct{ store *Store }

// NewRows binds the relation's writes to the store.
func NewRows(store *Store) *Rows { return &Rows{store: store} }

var (
	_ recordcommits.Service  = (*Rows)(nil)
	_ recordcommits.Preparer = RowPreparer{}
)

// RowPreparer checks the reports that one tool call's rows deliver.
type RowPreparer struct {
	// Submit checks a report given as the columns of its row, JSON ones decoded.
	Submit func(ctx context.Context, columns map[string]any) (*api.WorkerReportAcceptance, error)
}

// Prepare returns the accepted report of each row.
func (p RowPreparer) Prepare(ctx context.Context, _ recordcommits.Commit, requests []recordrelations.WriteRequest) ([]json.RawMessage, error) {
	out := make([]json.RawMessage, len(requests))
	for i, r := range requests {
		columns, err := columnValues(r.Values)
		if err != nil {
			return nil, refusal(r, err)
		}
		report, err := p.Submit(ctx, columns)
		if err != nil {
			return nil, refusal(r, err)
		}
		if err := complete(report); err != nil {
			return nil, err
		}
		if out[i], err = json.Marshal(report); err != nil {
			return nil, fmt.Errorf("encode worker report: %w", err)
		}
	}
	return out, nil
}

// Act is the call that delivers what the row says, for the person's rules.
func (*Rows) Act(r recordrelations.WriteRequest) (recordcommits.Act, error) {
	args, err := columnValues(r.Values)
	if err != nil {
		return recordcommits.Act{}, refusal(r, err)
	}
	return recordcommits.Act{Args: args}, nil
}

// columnValues returns what the agent wrote, with the JSON columns decoded. A
// NULL column is left out.
func columnValues(row map[string]any) (map[string]any, error) {
	deliveries, ok := recordrelations.Lookup(string(recordrelations.Deliveries))
	if !ok {
		return nil, errors.New("the deliveries relation is not in the catalog")
	}
	spec := deliveries.Write.Columns
	out := map[string]any{}
	for name, value := range row {
		column := spec[name]
		if value == nil || column.Authority != recordrelations.ColumnAgent {
			continue
		}
		if column.Shape == recordrelations.ShapeJSON {
			text, ok := value.(string)
			if !ok || json.Unmarshal([]byte(text), &value) != nil {
				return nil, &toolrejection.ToolReject{Code: policycode.ToolArgsInvalid, Data: map[string]any{"field": name, "reason": "expected_json"}}
			}
		}
		out[name] = value
	}
	return out, nil
}

// refusal makes a decision about a report one about its row. An error that
// decides nothing stays as it is.
func refusal(r recordrelations.WriteRequest, err error) error {
	reject := toolrejection.AsToolReject(err)
	if reject == nil {
		return err
	}
	return &recordrelations.RequestRefusedError{Relation: r.Relation, Position: r.Position, Code: reject.Code, Data: reject.Data}
}

// Validate refuses a second report of a job, whether the first is recorded,
// owed by an earlier commit or part of this one.
func (s *Rows) Validate(ctx context.Context, tx *sql.Tx, _ recordcommits.Commit, owed recordcommits.Owed, requests []recordrelations.WriteRequest) error {
	if owed.Unreadable {
		return fmt.Errorf("%w: an earlier delivery of the session", recordcommits.ErrPreparedUnreadable)
	}
	delivered := map[string]bool{}
	for _, r := range owed.Requests {
		report, err := prepared(r)
		if err != nil {
			return err
		}
		delivered[report.WorkerID] = true
	}
	q := s.store.queries.WithTx(tx)
	for _, r := range requests {
		report, err := prepared(r)
		if err != nil {
			return err
		}
		id := report.WorkerID
		if !delivered[id] {
			if _, delivered[id], err = Read(ctx, q, id); err != nil {
				return err
			}
		}
		if delivered[id] {
			return refusal(r, errDelivered(id))
		}
		delivered[id] = true
	}
	return nil
}

// Apply records the reports.
func (s *Rows) Apply(ctx context.Context, tx *sql.Tx, c recordcommits.Commit, requests []recordrelations.WriteRequest) ([]recordcommits.RowResult, error) {
	q := s.store.queries.WithTx(tx)
	out := make([]recordcommits.RowResult, len(requests))
	for i, r := range requests {
		report, err := prepared(r)
		if err != nil {
			return nil, err
		}
		if err := accept(ctx, q, Delivery{JobID: report.WorkerID, Report: report, ToolCallID: c.ToolCallID}); err != nil {
			return nil, refusal(r, err)
		}
		out[i] = recordcommits.RowResult{RowID: report.WorkerID, JobID: report.WorkerID, Changed: true, Outcome: string(report.Report.LegStatus)}
	}
	return out, nil
}

// Settled returns the report that a call's records delivered, if any.
func (s *Store) Settled(ctx context.Context, records []recordcommits.Record) (*api.WorkerReportAcceptance, error) {
	for _, r := range records {
		if r.EndOutcome == nil || r.EndOutcome.Status != recordcommits.StatusApplied {
			continue
		}
		for _, row := range r.EndOutcome.Rows {
			if row.Relation != recordrelations.Deliveries {
				continue
			}
			d, found, err := s.Get(ctx, row.JobID)
			if err == nil && !found {
				err = errors.New("the delivery of this call is missing")
			}
			return d.Report, err
		}
	}
	return nil, nil
}

func prepared(r recordrelations.WriteRequest) (*api.WorkerReportAcceptance, error) {
	dec := json.NewDecoder(bytes.NewReader(r.Prepared))
	dec.DisallowUnknownFields()
	var report *api.WorkerReportAcceptance
	err := dec.Decode(&report)
	if err == nil {
		err = complete(report)
	}
	if err != nil {
		return nil, fmt.Errorf("%w: delivery %d: %w", recordcommits.ErrPreparedUnreadable, r.Position, err)
	}
	return report, nil
}
