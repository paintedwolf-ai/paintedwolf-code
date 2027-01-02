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
	ReasonFileUnreadable         IncompleteReason = "file_unreadable"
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
	// ReasonNotCompleted says that the work behind an answer ended before it was
	// done, with or without part of a result.
	ReasonNotCompleted IncompleteReason = "not_completed"
	// ReasonNotStarted says that the work an answer needs was never done.
	ReasonNotStarted IncompleteReason = "not_started"
	// ReasonWithheldKind names a kind of rows that the reader may not see, in a
	// relation that has rows of another kind too.
	ReasonWithheldKind IncompleteReason = "withheld_kind"
)

var incompleteReasons = []IncompleteReason{
	ReasonSettling,
	ReasonUnrecordedHistory,
	ReasonShallowHistory,
	ReasonLedgerUnavailable,
	ReasonFileUnreadable,
	ReasonInventoryRevisionMoved,
	ReasonUnobserved,
	ReasonBudget,
	ReasonWithheld,
	ReasonNotRetained,
	ReasonUnreadable,
	ReasonNotCompleted,
	ReasonNotStarted,
	ReasonWithheldKind,
}

// IncompleteReasons returns the closed set of typed incompleteness reasons.
func IncompleteReasons() []IncompleteReason { return slices.Clone(incompleteReasons) }

// Passes reports whether the gap closes by itself, so that a later read can be
// complete although no record changed.
func (r IncompleteReason) Passes() bool {
	return r == ReasonFileUnreadable || r == ReasonSettling || r == ReasonLedgerUnavailable || r == ReasonInventoryRevisionMoved
}

// Allows reports whether a relation with completeness rule c may report reason r.
func (c Completeness) Allows(r IncompleteReason) bool {
	if r == ReasonBudget {
		return true
	}
	switch c {
	case DeliveryOnly:
		return r == ReasonWithheld
	case RetainedBody:
		return r == ReasonSettling || r == ReasonUnrecordedHistory || r == ReasonWithheld || r == ReasonNotRetained || r == ReasonUnreadable || r == ReasonNotCompleted || r == ReasonNotStarted
	case LedgerWindow:
		return r == ReasonFileUnreadable || r == ReasonSettling || r == ReasonUnrecordedHistory || r == ReasonLedgerUnavailable || r == ReasonWithheld || r == ReasonNotRetained
	case GitHistory:
		return r == ReasonShallowHistory || r == ReasonLedgerUnavailable || r == ReasonWithheld
	case InventoryRevision:
		return r == ReasonInventoryRevisionMoved || r == ReasonSettling || r == ReasonWithheld || r == ReasonNotRetained || r == ReasonNotCompleted || r == ReasonNotStarted
	case HostSnapshot:
		return r == ReasonUnobserved
	default:
		return false
	}
}

// MayReport reports whether a read of the relation may be incomplete for reason.
func (r Relation) MayReport(reason IncompleteReason) bool {
	return r.Completeness.Allows(reason) ||
		(len(r.FurtherKinds) > 0 && (reason == ReasonWithheldKind || reason == ReasonUnreadable))
}

// Incomplete reports one typed gap a reader could not enumerate in scope.
type Incomplete struct {
	Reason  IncompleteReason
	Subject string
	Count   int64
}

// CompleteReader is a reader of a relation that is read whole or not at all.
func CompleteReader[T any](read func(context.Context, Request) ([]T, error)) func(context.Context, Request) ([]T, []Incomplete, error) {
	return func(ctx context.Context, req Request) ([]T, []Incomplete, error) {
		rows, err := read(ctx, req)
		return rows, nil, err
	}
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

func validateIncomplete(rel Relation, items []Incomplete) ([]CoverageEntry, error) {
	if len(items) == 0 {
		return nil, nil
	}
	out := make([]CoverageEntry, len(items))
	for i, item := range items {
		if !rel.MayReport(item.Reason) {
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
