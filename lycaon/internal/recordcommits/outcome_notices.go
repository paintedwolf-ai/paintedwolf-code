package recordcommits

import (
	"context"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/recordrelations"
)

// OutcomeNotice is a committed row outcome whose relation declares a
// caller-facing notice in its catalog specification.
type OutcomeNotice struct {
	Relation recordrelations.Name `json:"relation"`
	RowID    string               `json:"row"`
	Outcome  string               `json:"outcome"`
}

// OutcomeNotices extracts declared outcome notices from committed records,
// covering both CommitOutcome and EndOutcome parts in statement order.
func OutcomeNotices(records []Record) []OutcomeNotice {
	var out []OutcomeNotice
	for _, rec := range records {
		for _, part := range []*Outcome{rec.CommitOutcome, rec.EndOutcome} {
			if part == nil || (part.Status != StatusApplied && part.Status != StatusUnchanged) {
				continue
			}
			for _, row := range part.Rows {
				if row.Outcome == "" {
					continue
				}
				rel, ok := recordrelations.Lookup(string(row.Relation))
				if !ok || rel.Write == nil || rel.Write.OutcomeNotice(row.Outcome) == "" {
					continue
				}
				out = append(out, OutcomeNotice{
					Relation: row.Relation,
					RowID:    row.RowID,
					Outcome:  row.Outcome,
				})
			}
		}
	}
	return out
}

// CallOutcomeNotices collects all declared outcome notices across every
// committed or settled record written during one tool call (whether settled
// at commit time or at invocation end).
func (s *Store) CallOutcomeNotices(ctx context.Context, sessionID, toolCallID string) ([]OutcomeNotice, error) {
	if s == nil || sessionID == "" || toolCallID == "" {
		return nil, nil
	}
	rows, err := s.queries.ListRecordCommitsForCall(ctx, db.ListRecordCommitsForCallParams{
		SessionID:  sessionID,
		ToolCallID: toolCallID,
	})
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	records := make([]Record, len(rows))
	for i, row := range rows {
		records[i] = readRecord(row)
	}
	return OutcomeNotices(records), nil
}
