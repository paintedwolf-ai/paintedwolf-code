package findings

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
)

// RowService applies the shared_findings relation through the store that the
// record_finding tool uses.
type RowService struct{ Store *SQLStore }

var (
	_ recordcommits.Service  = (*RowService)(nil)
	_ recordcommits.Notified = (*RowService)(nil)
	_ recordcommits.Preparer = RowPreparer{}
)

const (
	outcomeAppended  = "appended"
	outcomeUnchanged = "unchanged"
)

// RowPreparer completes the findings of one tool call.
type RowPreparer struct {
	// RootSession has the findings and Author records them.
	RootSession, Author string
	// Ground checks a note's reference against what its author has observed. It
	// refuses the note with an InvalidError. again says that the same row was
	// judged before, and waited since.
	Ground func(ctx context.Context, n Note, again bool) error
}

type preparedRow struct {
	RootSession string `json:"root_session"`
	Author      string `json:"author"`
	Note        Note   `json:"note"`
}

// Prepare checks each finding once, before the commit's transaction. It checks
// all of them, because each one counts for its author, and refuses the commit
// with the first refusal.
func (p RowPreparer) Prepare(ctx context.Context, _ recordcommits.Commit, requests []recordrelations.WriteRequest) ([]json.RawMessage, error) {
	if p.RootSession == "" || p.Author == "" || p.Ground == nil {
		return nil, errors.New("shared findings need a session, an author and the evidence of the author")
	}
	out := make([]json.RawMessage, len(requests))
	var refused error
	for i, r := range requests {
		summary, _ := r.Values["summary"].(string)
		body, _ := r.Values["body"].(string)
		ref, _ := r.Values["ref"].(string)
		note, err := NewNote(summary, body, ref)
		if err == nil {
			err = p.Ground(ctx, note, len(r.Prepared) > 0)
		}
		if err != nil {
			var invalid *InvalidError
			if !errors.As(err, &invalid) {
				return nil, err
			}
			if refused == nil {
				refused = &recordrelations.RequestRefusedError{Relation: r.Relation, Position: r.Position, Code: invalid.Code, Data: invalid.Data}
			}
			continue
		}
		if out[i], err = json.Marshal(preparedRow{RootSession: p.RootSession, Author: p.Author, Note: note}); err != nil {
			return nil, err
		}
	}
	if refused != nil {
		return nil, refused
	}
	return out, nil
}

// Act states the record_finding call of a completed finding.
func (s *RowService) Act(r recordrelations.WriteRequest) (recordcommits.Act, error) {
	row, err := decodeRow(r)
	if err != nil {
		return recordcommits.Act{}, err
	}
	args := map[string]any{"summary": row.Note.Summary, "ref": row.Note.Ref}
	if row.Note.Body != "" {
		args["body"] = row.Note.Body
	}
	return recordcommits.Act{Args: args}, nil
}

// Validate refuses a finding that was never completed.
func (s *RowService) Validate(_ context.Context, _ *sql.Tx, _ recordcommits.Commit, _ recordcommits.Owed, requests []recordrelations.WriteRequest) error {
	for _, r := range requests {
		if _, err := decodeRow(r); err != nil {
			return err
		}
	}
	return nil
}

// Apply records the findings. One its author has already recorded stays as it is.
func (s *RowService) Apply(ctx context.Context, tx *sql.Tx, _ recordcommits.Commit, requests []recordrelations.WriteRequest) ([]recordcommits.RowResult, error) {
	out := make([]recordcommits.RowResult, len(requests))
	for i, r := range requests {
		row, err := decodeRow(r)
		if err != nil {
			return nil, err
		}
		seq, appended, err := s.Store.appendTx(ctx, tx, row.RootSession, row.Author, row.Note.Summary, row.Note.Ref, row.Note.Body)
		if err != nil {
			return nil, err
		}
		out[i] = recordcommits.RowResult{RowID: FormatFindingID(row.RootSession, seq), Changed: appended, Outcome: outcomeUnchanged}
		if appended {
			out[i].Outcome = outcomeAppended
		}
	}
	return out, nil
}

// Committed delivers the events that Apply wrote.
func (s *RowService) Committed(context.Context, recordcommits.Commit, []recordcommits.RowResult) {
	s.Store.outbox.Notify()
}

func decodeRow(r recordrelations.WriteRequest) (preparedRow, error) {
	var row preparedRow
	if r.Op != recordrelations.RequestInsert {
		return row, fmt.Errorf("shared findings do not take %s", r.Op)
	}
	if err := json.Unmarshal(r.Prepared, &row); err != nil {
		return row, fmt.Errorf("%w: shared finding %d: %w", recordcommits.ErrPreparedUnreadable, r.Position, err)
	}
	return row, nil
}
