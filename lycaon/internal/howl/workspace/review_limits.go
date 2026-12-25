package workspace

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"

	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

// Limits of one database's proposals. A proposal belongs to its database in
// every stage and mode of the chat. One nobody decided yet is kept for the
// person who decides it and counts until then. A settled one is history. It is
// kept while there is room and never counts against a request.
//
// Nothing else reads a settled proposal: undo and file history follow the
// source journal, which a proposal only points to, and a retried operation is
// recognized by its receipt in the database.
const (
	maxReviews       = 128
	maxReviewBytes   = 2 << 20
	maxReviewRows    = 4096
	maxProposalBytes = 768 << 10
)

const undecidedStates = "state IN (SELECT value FROM json_each(?))"

type reviewUse struct{ rows, bytes, hunks int }

func (u reviewUse) fits() bool {
	return u.rows <= maxReviews && u.bytes <= maxReviewBytes && u.hunks <= maxReviewRows
}

const countUse = "SELECT count(*),coalesce(sum(length(payload)),0),coalesce(sum(hunks),0) FROM reviews WHERE owner=?"

func (u *reviewUse) scan(row *sql.Row) error { return row.Scan(&u.rows, &u.bytes, &u.hunks) }

func planList(items []relation.Intent) (string, error) {
	ids := make([]string, len(items))
	for i, in := range items {
		ids[i] = in.PlanID
	}
	return jsonList(ids)
}

func jsonList[T any](values []T) (string, error) {
	b, err := json.Marshal(values)
	return string(b), err
}

// undecidedList is the states in which a person can still do something with a
// proposal. Such a proposal keeps its room, whatever the chat may do now.
func undecidedList() (string, error) {
	var states []ReviewState
	for _, state := range AllReviewStateValues() {
		if len(state.Actions()) != 0 {
			states = append(states, state)
		}
	}
	return jsonList(states)
}

func (r *Reviews) undecided(ctx context.Context, tx *sql.Tx, except []relation.Intent) (use reviewUse, err error) {
	ids, err := planList(except)
	if err != nil {
		return use, err
	}
	states, err := undecidedList()
	if err != nil {
		return use, err
	}
	err = use.scan(tx.QueryRowContext(ctx, countUse+" AND "+undecidedStates+" AND plan NOT IN (SELECT value FROM json_each(?))", r.entry.Key, states, ids))
	return use, err
}

// giveWay removes the settled proposals that the new requests need the room
// of, oldest first. A request still in the database's outbox stays, because its
// proposal is how it is recognized.
func (r *Reviews) giveWay(ctx context.Context, tx *sql.Tx, waiting []relation.Intent) error {
	ids, err := planList(waiting)
	if err != nil {
		return err
	}
	states, err := undecidedList()
	if err != nil {
		return err
	}
	for {
		var use reviewUse
		if err := use.scan(tx.QueryRowContext(ctx, countUse, r.entry.Key)); err != nil || use.fits() {
			return err
		}
		res, err := tx.ExecContext(ctx, "DELETE FROM reviews WHERE rowid=(SELECT rowid FROM reviews WHERE owner=? AND NOT "+undecidedStates+" AND plan NOT IN (SELECT value FROM json_each(?)) ORDER BY rowid LIMIT 1)", r.entry.Key, states, ids)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n == 0 {
			return err
		}
	}
}

func (r *Reviews) reserve(ctx context.Context, n int) error {
	// JSON decoding, original wire bytes, integrity checks, quoted snippets and
	// the transient SQL values overlap for a bounded portion of a shell call.
	release, err := r.budget.Reserve(ctx, r.entry.Key, int64(16*n+16384))
	if err != nil {
		return err
	}
	r.release = append(r.release, release)
	return nil
}

// Close releases the current statement's result projection once consumed.
func (r *Reviews) Close() {
	for _, release := range r.release {
		release()
	}
	r.release = nil
}

// proposalWire binds the original ready proposal, regardless of later
// disposition or journal updates. Normalize only this value copy.
func (item Review) proposalWire() ([]byte, error) {
	item.Digest, item.State, item.Reason, item.JournalIDs, item.Results = "", ReviewReady, "", nil, nil
	return json.Marshal(item)
}

func (r *Reviews) decode(b []byte, id string, state ReviewState) (Review, error) {
	var item Review
	if len(b) > maxReviewBytes || json.Unmarshal(b, &item) != nil || item.Intent.RootID != r.entry.Key || item.Intent.PlanID != id || !item.Intent.ValidID() || !item.State.ofSource(item.Reason) || item.State != state && !(state == ReviewCanceled && item.State == ReviewReady) {
		return Review{}, corrupt("invalid saved proposal")
	}
	if item.Digest != "" {
		wire, err := item.proposalWire()
		if err != nil || r.digest(wire) != item.Digest {
			return Review{}, corrupt("invalid saved proposal")
		}
	} else if len(item.Preview.Hunks) != 0 || len(item.Bases) != 0 || state != ReviewRefused && state != ReviewFailed {
		return Review{}, corrupt("invalid saved proposal")
	}
	if len(item.Results) != 0 {
		if len(item.Results) != len(item.Bases) {
			return Review{}, corrupt("invalid publication results")
		}
		for _, res := range item.Results {
			if !slices.Contains(allFileResultValues, res) {
				return Review{}, corrupt("invalid publication results")
			}
		}
	}
	item.State = state
	return item, nil
}
