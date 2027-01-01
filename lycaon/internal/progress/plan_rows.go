package progress

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/timelayout"
)

// ItemWrite inserts a plan item, changes one or takes one out.
type ItemWrite struct {
	// Number is the item's, from MintItem for a new one.
	Number uint64
	Label  string
	State  string
	// Position is the wanted place, from 1. Nil leaves the place to the plan.
	Position *int64
	// Was is the item an update or removal was written against, and nil for a new item.
	Was *ItemWrite
	// Remove takes the item out of the plan.
	Remove bool
}

// CheckWrite declares a check for an item. It replaces the item's current one.
type CheckWrite struct {
	// Number is the check's, from MintCheck.
	Number uint64
	Item   uint64
	Spec   ObjectiveSpec
}

// Writes are the rows one commit asks for. They are judged together.
type Writes struct {
	// TurnID is the turn whose receipts may decide the declared checks.
	TurnID string
	// ReportTurn says that OnReportTurn holds for that turn.
	ReportTurn bool
	Items      []ItemWrite
	Checks     []CheckWrite
}

// WriteRefusal is a decision about the item or check that Number names. It is
// zero for one about the whole plan.
type WriteRefusal struct {
	Reason WriteRefusalReason
	Number uint64
	Check  bool
}

func (e *WriteRefusal) Error() string { return "plan write refused: " + string(e.Reason) }

// WriteRefusalReason says why a plan write was refused.
type WriteRefusalReason string

const (
	WriteTooManyRows          WriteRefusalReason = "too_many_rows"
	WriteNoOpenItem           WriteRefusalReason = "no_open_item"
	WritePendingAfterOptional WriteRefusalReason = "pending_after_optional"
	WriteLabelInvalid         WriteRefusalReason = "label_invalid"
	WriteItemUnknown          WriteRefusalReason = "item_unknown"
	WriteCheckInvalid         WriteRefusalReason = "check_invalid"
	WriteStaleBasis           WriteRefusalReason = "stale_basis"
	WriteNoWorkflow           WriteRefusalReason = "workflow_required"
	// WriteReportTurn is a change other than closing items on a turn that reports.
	WriteReportTurn WriteRefusalReason = "report_turn"
)

// Written is what a commit did to the plan.
type Written struct {
	// Outcomes has one entry for each written item, in order.
	Outcomes []WriteOutcome
	// Pending are the items that are still to be done afterwards.
	Pending []uint64
}

// WriteOutcome is what became of one written row.
type WriteOutcome string

const (
	WriteUnchanged    WriteOutcome = "unchanged"
	WriteAdded        WriteOutcome = "added"
	WriteUpdated      WriteOutcome = "updated"
	WriteRemoved      WriteOutcome = "removed"
	WriteStateChanged WriteOutcome = "state_changed"
	WriteCompleted    WriteOutcome = "completed"
	// WriteAccounted is a worker's result that the plan no longer waits for.
	WriteAccounted WriteOutcome = "accounted"
)

// MintItem gives out the session's next item number, for good.
func (s *SQLStore) MintItem(ctx context.Context, sessionID string) (int64, error) {
	return s.mint(ctx, func(q *db.Queries, now string) (int64, error) {
		return q.MintSessionProgressItem(ctx, db.MintSessionProgressItemParams{SessionID: normalizeKey(sessionID), UpdatedAt: now})
	})
}

// MintCheck gives out the session's next check number, for good.
func (s *SQLStore) MintCheck(ctx context.Context, sessionID string) (int64, error) {
	return s.mint(ctx, func(q *db.Queries, now string) (int64, error) {
		return q.MintSessionProgressCheck(ctx, db.MintSessionProgressCheckParams{SessionID: normalizeKey(sessionID), UpdatedAt: now})
	})
}

// mint needs a transaction, because a query outside one runs on a read-only
// connection even when it writes.
func (s *SQLStore) mint(ctx context.Context, next func(*db.Queries, string) (int64, error)) (number int64, err error) {
	err = db.InTx(ctx, s.database, nil, nil, func(q *db.Queries, _ *sql.Tx) error {
		number, err = next(q, timelayout.Format(time.Now()))
		return err
	})
	return number, err
}

// CheckWritesTx refuses writes that WriteTx would refuse now.
func (s *SQLStore) CheckWritesTx(ctx context.Context, tx *sql.Tx, sessionID string, writes Writes) error {
	key := normalizeKey(sessionID)
	before, err := querySnapshot(ctx, tx, key)
	if err != nil {
		return err
	}
	if _, _, err := applyWrites(key, before, writes); err != nil {
		return err
	}
	_, err = planRun(ctx, db.New(tx), key, before.RunID)
	return writeRefusal(err)
}

// WriteTx changes the plan in the caller's transaction and appends the same
// transcript message as any other change of it. The caller has the session's Hold and calls
// Announce once the transaction has committed.
func (s *SQLStore) WriteTx(ctx context.Context, tx *sql.Tx, sessionID string, writes Writes) (Written, error) {
	key := normalizeKey(sessionID)
	before, err := querySnapshot(ctx, tx, key)
	if err != nil {
		return Written{}, err
	}
	next, outcomes, err := applyWrites(key, before, writes)
	if err != nil {
		return Written{}, err
	}
	after, err := writePlan(ctx, tx, key, before, next, "")
	if err != nil {
		return Written{}, writeRefusal(err)
	}
	out := Written{Outcomes: outcomes}
	for _, row := range after.Rows {
		if row.State == ProgressStatePending {
			n, err := ItemNumber(row.ID)
			if err != nil {
				return Written{}, err
			}
			out.Pending = append(out.Pending, n)
		}
	}
	messages := transitionMessages(before, after)
	if len(messages) == 0 {
		return out, nil
	}
	return out, s.transcript.AppendMessagesTx(ctx, tx, key, messages...)
}

// Announce tells the observers of a committed WriteTx.
func (s *SQLStore) Announce(ctx context.Context, sessionID string) error {
	key := normalizeKey(sessionID)
	after, err := s.Snapshot(ctx, key)
	if err != nil {
		return err
	}
	NotifyWriteObservers(ctx, WriteEvent{SessionID: key, After: after})
	return nil
}

// writeRefusal says in the terms of rows why a plan was not written.
func writeRefusal(err error) error {
	if passed, ok := errors.AsType[*checkNumberPassedError](err); ok {
		return &WriteRefusal{Reason: WriteStaleBasis, Number: passed.number, Check: true}
	}
	if errors.Is(err, ErrNoWorkflowRun) {
		return &WriteRefusal{Reason: WriteNoWorkflow}
	}
	return err
}

// ItemNumber returns the number in a plan item's ID.
func ItemNumber(id string) (uint64, error) {
	if !IsValidRowID(id) {
		return 0, fmt.Errorf("plan item ID %q has no number", id)
	}
	return strconv.ParseUint(id[1:], 10, 64)
}

// applyWrites returns the plan that writes leave and the outcome of each item.
func applyWrites(session string, before Snapshot, writes Writes) (plan, []WriteOutcome, error) {
	next := before.plan()
	outcomes := make([]WriteOutcome, len(writes.Items))
	placed := map[string]int64{}
	removed := map[string]bool{}
	var added []Row
	for i, w := range writes.Items {
		id := ItemID(w.Number)
		label := strings.TrimSpace(w.Label)
		if !w.Remove && validateAuthorLabel(label) != nil {
			return plan{}, nil, &WriteRefusal{Reason: WriteLabelInvalid, Number: w.Number}
		}
		if w.Was == nil {
			added = append(added, Row{ID: id, Label: label, State: w.State})
			outcomes[i] = WriteAdded
			if w.Position != nil {
				placed[id] = *w.Position
			}
			continue
		}
		at := slices.IndexFunc(next.rows, func(r Row) bool { return r.ID == id })
		if at < 0 || w.stale(next.rows[at], at) {
			return plan{}, nil, &WriteRefusal{Reason: WriteStaleBasis, Number: w.Number}
		}
		if w.Remove {
			removed[id], outcomes[i] = true, WriteRemoved
			continue
		}
		row := &next.rows[at]
		outcomes[i] = w.outcome(*row, at)
		row.Label, row.State = label, w.State
		if w.moves() {
			placed[id] = *w.Position
		}
	}
	next.rows = slices.DeleteFunc(next.rows, func(r Row) bool { return removed[r.ID] })
	next.rows = arrange(next.rows, added, placed)
	if err := applyCheckWrites(session, before, writes, &next); err != nil {
		return plan{}, nil, err
	}
	for _, w := range writes.Items {
		if w.State == ProgressStateNA && !w.Remove {
			next.rows[slices.IndexFunc(next.rows, func(r Row) bool { return r.ID == ItemID(w.Number) })].skipCheck()
		}
	}
	return next, outcomes, checkPlan(writes.ReportTurn, before.Rows, next.rows)
}

// moves reports whether an update asks for another place.
func (w ItemWrite) moves() bool {
	return w.Position != nil && (w.Was.Position == nil || *w.Position != *w.Was.Position)
}

// stale reports whether the item is no longer the one the update was written
// against. Its place counts only when the update changes it.
func (w ItemWrite) stale(now Row, at int) bool {
	return now.Label != w.Was.Label || now.State != w.Was.State ||
		w.moves() && w.Was.Position != nil && *w.Was.Position != int64(at+1)
}

func (w ItemWrite) outcome(now Row, at int) WriteOutcome {
	switch {
	case now.State == ProgressStatePending && w.State == ProgressStateDone:
		return WriteCompleted
	case now.State != w.State:
		return WriteStateChanged
	case now.Label != strings.TrimSpace(w.Label), w.moves() && *w.Position != int64(at+1):
		return WriteUpdated
	}
	return WriteUnchanged
}

// arrange puts placed items at their positions and keeps the order of the
// others around them. New items without a position come before the trailing
// optional ones.
func arrange(kept, added []Row, placed map[string]int64) []Row {
	var fixed, rest, open, optional []Row
	for _, r := range kept {
		if _, ok := placed[r.ID]; ok {
			fixed = append(fixed, r)
		} else {
			rest = append(rest, r)
		}
	}
	for _, r := range added {
		switch _, ok := placed[r.ID]; {
		case ok:
			fixed = append(fixed, r)
		case r.State == ProgressStateOptional:
			optional = append(optional, r)
		default:
			open = append(open, r)
		}
	}
	rest = append(slices.Insert(rest, trailingOptionalIndex(rest), open...), optional...)
	slices.SortStableFunc(fixed, func(a, b Row) int { return cmp.Compare(placed[a.ID], placed[b.ID]) })
	out := make([]Row, 0, len(fixed)+len(rest))
	for len(fixed) > 0 {
		if len(rest) > 0 && placed[fixed[0].ID] > int64(len(out)+1) {
			out, rest = append(out, rest[0]), rest[1:]
			continue
		}
		out, fixed = append(out, fixed[0]), fixed[1:]
	}
	return append(out, rest...)
}

func applyCheckWrites(session string, before Snapshot, writes Writes, next *plan) error {
	for _, w := range writes.Checks {
		at := slices.IndexFunc(next.rows, func(r Row) bool { return r.ID == ItemID(w.Item) })
		if at < 0 {
			return &WriteRefusal{Reason: WriteItemUnknown, Number: w.Number, Check: true}
		}
		row := &next.rows[at]
		// A check applied after this one was numbered was not known to it.
		was := slices.IndexFunc(before.Rows, func(r Row) bool { return r.ID == row.ID && r.Verification != nil })
		if was >= 0 && before.Rows[was].Verification.appliedSeq > w.Number {
			return &WriteRefusal{Reason: WriteStaleBasis, Number: w.Number, Check: true}
		}
		objective, err := declareObjective(session, writes.TurnID, row.ID, w.Spec)
		if err != nil {
			return &WriteRefusal{Reason: WriteCheckInvalid, Number: w.Number, Check: true}
		}
		if now := row.Verification; now != nil && (was < 0 || now.CheckID != before.Rows[was].Verification.CheckID) {
			next.replaced = append(next.replaced, Row{ID: row.ID, Verification: now})
		}
		row.Verification = declareCheck(w.Number, objective)
	}
	return nil
}

// validateAuthorLabel checks the text of an item.
func validateAuthorLabel(raw string) error {
	label := strings.TrimSpace(raw)
	if label == "" {
		return fmt.Errorf("row label required")
	}
	if utf8.RuneCountInString(label) > MaxAuthorLabelRunes {
		return fmt.Errorf("row label exceeds %d characters", MaxAuthorLabelRunes)
	}
	return nil
}

func trailingOptionalIndex(rows []Row) int {
	idx := len(rows)
	for idx > 0 && rows[idx-1].State == ProgressStateOptional {
		idx--
	}
	return idx
}
