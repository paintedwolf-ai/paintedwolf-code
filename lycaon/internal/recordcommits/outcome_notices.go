package recordcommits

import (
	"context"
	"slices"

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

// OutcomeNoticesState distinguishes the three outcomes of reading declared
// outcome notices for a tool call.
type OutcomeNoticesState int

const (
	// OutcomeNoticesNone means the call wrote nothing or produced no declared notices.
	OutcomeNoticesNone OutcomeNoticesState = iota
	// OutcomeNoticesPresent means one or more declared notices were read cleanly.
	OutcomeNoticesPresent
	// OutcomeNoticesUnknown means the call wrote records, but their outcomes
	// could not be read (query failure or unreadable stored record).
	OutcomeNoticesUnknown
)

// CallOutcomeNoticesResult is the three-state result of reading outcome notices
// for a tool call.
type CallOutcomeNoticesResult struct {
	State            OutcomeNoticesState
	Notices          []OutcomeNotice
	UnknownRelations []recordrelations.Name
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
// at commit time or at invocation end). Calls that wrote no records return
// OutcomeNoticesNone without querying the database.
func (s *Store) CallOutcomeNotices(ctx context.Context, sessionID, toolCallID string) CallOutcomeNoticesResult {
	if s == nil || sessionID == "" || toolCallID == "" {
		return CallOutcomeNoticesResult{State: OutcomeNoticesNone}
	}
	s.mu.Lock()
	key := callKey{sessionID, toolCallID}
	_, wrote := s.wroteCalls[key]
	delete(s.wroteCalls, key)
	s.mu.Unlock()
	if !wrote {
		return CallOutcomeNoticesResult{State: OutcomeNoticesNone}
	}
	rows, err := s.queries.ListRecordCommitsForCall(ctx, db.ListRecordCommitsForCallParams{
		SessionID:  sessionID,
		ToolCallID: toolCallID,
	})
	if err != nil {
		return CallOutcomeNoticesResult{State: OutcomeNoticesUnknown}
	}
	var notices []OutcomeNotice
	var unknownRelations []recordrelations.Name
	unknown := false
	for _, row := range rows {
		r := readRecord(row)
		if r.unreadable {
			unknown = true
			for _, req := range append(slices.Clone(r.CommitRequests), r.EndRequests...) {
				if req.Relation != "" && !slices.Contains(unknownRelations, req.Relation) {
					unknownRelations = append(unknownRelations, req.Relation)
				}
			}
			continue
		}
		notices = append(notices, OutcomeNotices([]Record{r})...)
	}
	if unknown {
		return CallOutcomeNoticesResult{
			State:            OutcomeNoticesUnknown,
			Notices:          notices,
			UnknownRelations: unknownRelations,
		}
	}
	if len(notices) == 0 {
		return CallOutcomeNoticesResult{State: OutcomeNoticesNone}
	}
	return CallOutcomeNoticesResult{
		State:   OutcomeNoticesPresent,
		Notices: notices,
	}
}
