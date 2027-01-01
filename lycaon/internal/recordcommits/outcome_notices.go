package recordcommits

import (
	"slices"

	"github.com/lycaon/lycaon/internal/recordrelations"
)

// OutcomeNotice is a committed row outcome whose relation declares a
// caller-facing notice in its catalog specification.
type OutcomeNotice struct {
	Relation recordrelations.Name `json:"relation"`
	RowID    string               `json:"row"`
	Outcome  string               `json:"outcome"`
	// Other is the row of somebody else that the notice names.
	Other string `json:"other,omitempty"`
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
// for a tool call at the end of the call.
type CallOutcomeNoticesResult struct {
	State            OutcomeNoticesState
	Notices          []OutcomeNotice
	UnknownRelations []recordrelations.Name
}

// OnEnd registers a callback that receives the call's declared outcome notices
// (including records settled at invocation end) when the last user ends a
// writing call.
func (c *Call) OnEnd(fn func(CallOutcomeNoticesResult)) {
	if c == nil || fn == nil {
		return
	}
	c.mu.Lock()
	c.onEnd = fn
	c.mu.Unlock()
}

func (c *Call) notifyEnd(res CallOutcomeNoticesResult) {
	c.mu.Lock()
	fn := c.onEnd
	c.mu.Unlock()
	if fn != nil {
		fn(res)
	}
}

// LiveCalls reports how many tool calls currently hold an active entry in the
// store. It drops to zero as soon as every call has ended.
func (s *Store) LiveCalls() int {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.live)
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
				if !ok || rel.Write == nil || rel.Write.OutcomeNotice(row.Outcome, row.Other) == "" {
					continue
				}
				out = append(out, OutcomeNotice{
					Relation: row.Relation,
					RowID:    row.RowID,
					Outcome:  row.Outcome,
					Other:    row.Other,
				})
			}
		}
	}
	return out
}

func collectOutcomeNotices(records []Record) CallOutcomeNoticesResult {
	var notices []OutcomeNotice
	var unknownRelations []recordrelations.Name
	unknown := false
	for _, r := range records {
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
