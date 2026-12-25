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
	ReasonBudget                 IncompleteReason = "budget"
	// ReasonUnreadableRecord names a stored record that no row could be made
	// from; the rows of the others are complete.
	ReasonUnreadableRecord IncompleteReason = "unreadable_record"
	// ReasonWithheldKind names a kind of rows that the reader may not see, in a
	// relation that has rows of another kind too.
	ReasonWithheldKind IncompleteReason = "withheld_kind"
)

var incompleteReasons = []IncompleteReason{
	ReasonSettling,
	ReasonUnrecordedHistory,
	ReasonShallowHistory,
	ReasonLedgerUnavailable,
	ReasonInventoryRevisionMoved,
	ReasonBudget,
	ReasonUnreadableRecord,
	ReasonWithheldKind,
}

// ValidIncompleteReason reports whether r is in the closed reason set.
func ValidIncompleteReason(r IncompleteReason) bool {
	return slices.Contains(incompleteReasons, r)
}

// Passes reports whether the gap closes by itself, so that a later read can be
// complete although no record changed.
func (r IncompleteReason) Passes() bool {
	return r == ReasonSettling || r == ReasonLedgerUnavailable || r == ReasonInventoryRevisionMoved
}

// Allows reports whether a relation with completeness rule c may report reason r.
func (c Completeness) Allows(r IncompleteReason) bool {
	if r == ReasonBudget || r == ReasonUnreadableRecord {
		return true
	}
	switch c {
	case DeliveryOnly:
		return false
	case RetainedBody:
		return r == ReasonUnrecordedHistory
	case LedgerWindow:
		return r == ReasonSettling || r == ReasonUnrecordedHistory || r == ReasonLedgerUnavailable
	case GitHistory:
		return r == ReasonShallowHistory || r == ReasonLedgerUnavailable
	case InventoryRevision:
		return r == ReasonInventoryRevisionMoved
	default:
		return false
	}
}

// MayReport reports whether a read of the relation may be incomplete for reason.
func (r Relation) MayReport(reason IncompleteReason) bool {
	if reason == ReasonWithheldKind {
		return len(r.FurtherKinds) > 0
	}
	return r.Completeness.Allows(reason)
}

// Incomplete reports one typed gap a reader could not enumerate in scope.
type Incomplete struct {
	Reason  IncompleteReason
	Subject string
	Count   int64
}

// CompleteReader adapts a reader that returns every row in scope or fails.
func CompleteReader[R any](read func(context.Context, Request) ([]R, error)) func(context.Context, Request) ([]R, []Incomplete, error) {
	return func(ctx context.Context, req Request) ([]R, []Incomplete, error) {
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
