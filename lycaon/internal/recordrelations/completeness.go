package recordrelations

import (
	"context"
	"fmt"
	"slices"
)

// IncompleteReason is the closed set of typed reasons a record read was
// incomplete (status 3).
type IncompleteReason string

const (
	ReasonSettling               IncompleteReason = "settling"
	ReasonUnrecordedHistory      IncompleteReason = "unrecorded_history"
	ReasonShallowHistory         IncompleteReason = "shallow_history"
	ReasonLedgerUnavailable      IncompleteReason = "ledger_unavailable"
	ReasonInventoryRevisionMoved IncompleteReason = "inventory_revision_moved"
	ReasonUnobserved             IncompleteReason = "unobserved"
	ReasonBudget                 IncompleteReason = "budget"
	// ReasonWithheld says that rows this reader may not see were left out. It
	// never says which.
	ReasonWithheld IncompleteReason = "withheld"
	// ReasonNotRetained says that the detail behind a record is no longer kept.
	ReasonNotRetained IncompleteReason = "not_retained"
	// ReasonUnreadable says that a stored record could not be parsed.
	ReasonUnreadable IncompleteReason = "unreadable"
	// ReasonNotCompleted says that the work behind an answer ended without a
	// result.
	ReasonNotCompleted IncompleteReason = "not_completed"
	// ReasonNotStarted says that the work an answer needs was never done.
	ReasonNotStarted IncompleteReason = "not_started"
)

var incompleteReasons = []IncompleteReason{
	ReasonSettling,
	ReasonUnrecordedHistory,
	ReasonShallowHistory,
	ReasonLedgerUnavailable,
	ReasonInventoryRevisionMoved,
	ReasonUnobserved,
	ReasonBudget,
	ReasonWithheld,
	ReasonNotRetained,
	ReasonUnreadable,
	ReasonNotCompleted,
	ReasonNotStarted,
}

// IncompleteReasons returns the closed set of typed incompleteness reasons.
func IncompleteReasons() []IncompleteReason { return slices.Clone(incompleteReasons) }

// ValidIncompleteReason reports whether r is in the closed reason set.
func ValidIncompleteReason(r IncompleteReason) bool {
	return slices.Contains(incompleteReasons, r)
}

// Allows reports whether a relation with completeness rule c may report reason r.
func (c Completeness) Allows(r IncompleteReason) bool {
	if !ValidIncompleteReason(r) {
		return false
	}
	// A read of any relation can meet its limit or rows this reader may not see.
	if r == ReasonBudget || r == ReasonWithheld {
		return true
	}
	switch c {
	case DeliveryOnly:
		return false
	case RetainedBody:
		return r == ReasonSettling || r == ReasonUnrecordedHistory || r == ReasonNotRetained || r == ReasonUnreadable || r == ReasonNotCompleted || r == ReasonNotStarted
	case LedgerWindow:
		return r == ReasonSettling || r == ReasonUnrecordedHistory || r == ReasonLedgerUnavailable || r == ReasonNotRetained
	case GitHistory:
		return r == ReasonShallowHistory || r == ReasonLedgerUnavailable
	case InventoryRevision:
		return r == ReasonInventoryRevisionMoved || r == ReasonSettling || r == ReasonWithheld || r == ReasonNotRetained || r == ReasonNotCompleted || r == ReasonNotStarted
	case HostSnapshot:
		return r == ReasonUnobserved
	default:
		return false
	}
}

// Incomplete reports one typed gap a reader could not enumerate in scope.
type Incomplete struct {
	Reason  IncompleteReason
	Subject string
	Count   int64
}

// CoverageEntry is one row of records.coverage bound to the statement that read
// Relation.
type CoverageEntry struct {
	Relation Name
	Reason   IncompleteReason
	Subject  string
	Count    int64
}

// DistinctReasons lists each reason of entries once, in the closed set's order.
func DistinctReasons(entries []CoverageEntry) []string {
	var out []string
	for _, reason := range IncompleteReasons() {
		if slices.ContainsFunc(entries, func(e CoverageEntry) bool { return e.Reason == reason }) {
			out = append(out, string(reason))
		}
	}
	return out
}

// CompleteReader adapts a reader that returns every row in scope or fails.
func CompleteReader[R any](read func(context.Context, Request) ([]R, error)) func(context.Context, Request) ([]R, []Incomplete, error) {
	return func(ctx context.Context, req Request) ([]R, []Incomplete, error) {
		rows, err := read(ctx, req)
		return rows, nil, err
	}
}

func validateIncomplete(rel Relation, items []Incomplete) ([]CoverageEntry, error) {
	if len(items) == 0 {
		return nil, nil
	}
	out := make([]CoverageEntry, len(items))
	for i, item := range items {
		if !rel.Completeness.Allows(item.Reason) {
			return nil, fmt.Errorf("record relation %s (%s) cannot report incomplete reason %q", rel.Name, rel.Completeness, item.Reason)
		}
		if item.Count < 1 {
			return nil, fmt.Errorf("record relation %s incomplete count must be positive, got %d", rel.Name, item.Count)
		}
		out[i] = CoverageEntry{
			Relation: rel.Name,
			Reason:   item.Reason,
			Subject:  item.Subject,
			Count:    item.Count,
		}
	}
	return out, nil
}

// WorkLimitError reports a read of Relation that stopped at its work limit.
// NarrowBy lists the columns the statement did not filter by equality and whose
// filter makes the reader do less work.
type WorkLimitError struct {
	Relation Name
	NarrowBy []string
	Err      error
}

func (e *WorkLimitError) Error() string { return string(e.Relation) + ": " + e.Err.Error() }
func (e *WorkLimitError) Unwrap() error { return e.Err }
