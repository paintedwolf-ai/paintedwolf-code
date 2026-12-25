package workspace

import (
	"context"

	"database/sql"

	"encoding/json"
	"errors"
	"io/fs"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

// Review is the immutable proposal and its disposition. JournalIDs are
// references into the host source ledger, never a second source recovery log.
// Results says what became of each file when not all of them were saved.
type Review struct {
	Intent     relation.Intent
	Preview    relation.Preview
	Bases      []string
	Digest     string
	State      ReviewState
	Reason     relation.ReviewReason
	JournalIDs []string
	Results    []FileResult
}
type Propose func(context.Context, relation.Intent) (relation.Preview, []string, error)

type Reviews struct {
	f       *Frame
	entry   Entry
	propose Propose
	budget  relation.Budget
	release []func()
}

var _ shell.Previews = (*Reviews)(nil)

// Reviews binds a catalog to a committed attachment and recipient. Passing nil
// for propose permits discovery but cannot enqueue or apply a proposal.
func (f *Frame) Reviews(key string, budget relation.Budget, propose Propose) (*Reviews, error) {
	if budget == nil || f == nil || f.area.directory == nil {
		return nil, ErrUnavailable
	}
	for _, e := range append([]Entry{f.records}, f.entries...) {
		if e.Key == key && !e.root.Frozen {
			if e.root.ReadOnly || e.records {
				propose = nil
			}
			return &Reviews{f: f, entry: e, budget: budget, propose: propose}, nil
		}
	}
	return nil, ErrUnavailable
}

func (r *Reviews) access(ctx context.Context, write bool, fn func(*sql.Tx) error) error {
	if write && r.propose == nil {
		return ErrUnavailable
	}
	return r.f.ledgerAccess(ctx, []string{r.entry.Key}, write, fn)
}

func (f *Frame) ledgerAccess(ctx context.Context, keys []string, write bool, fn func(*sql.Tx) error) error {
	return f.Guard(ctx, keys, func() error {
		d := f.area.directory
		done, err := d.pin(ctx, false)
		if err != nil {
			return err
		}
		defer done()
		if !d.persisted() {
			if write {
				return unreadable("missing ledger")
			}
			return nil
		}
		mode := "ro"
		if write {
			mode = "rw"
			free, err := claimWrite(ctx, filepath.Join(d.dir, ledgerName))
			if err != nil {
				return err
			}
			defer free()
		}
		db, err := privateDB(d.dir, mode)
		if err != nil {
			return Unreadable(err)
		}
		defer func() { _ = db.Close() }()
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return Unreadable(err)
		}
		defer func() { _ = tx.Rollback() }()
		if err := fn(tx); errors.Is(err, sql.ErrNoRows) {
			return err
		} else if err != nil {
			return Unreadable(err)
		}
		return Unreadable(tx.Commit())
	})
}

func target(in relation.Intent) string {
	if in.Rename != nil {
		return opaque("rename", in.Rename.DefinitionID)
	}
	var ids []string
	for _, site := range in.Retarget {
		ids = append(ids, site.SiteID)
	}
	return opaque(append([]string{"retarget"}, ids...)...)
}

func (r *Reviews) proposal(ctx context.Context, in relation.Intent) (Review, error) {
	if r.propose == nil || in.RootID != r.entry.Key || !in.ValidID() || in.SnapshotID == "" || in.OperationID == "" || (in.Rename == nil) == (len(in.Retarget) == 0) {
		return Review{}, ErrUnavailable
	}
	p, bases, err := r.propose(ctx, in)
	if err != nil {
		return Review{}, err
	}
	result := Review{Intent: in, State: ReviewRefused, Reason: p.Reason}
	if p.Reason != "" {
		return result, nil
	}
	if p.Digest == "" || len(p.Hunks) == 0 {
		return Review{}, ErrUnavailable
	}
	if len(p.Hunks) > maxReviewRows {
		return Review{Intent: in, State: ReviewRefused, Reason: relation.ReasonPreviewTooLarge}, nil
	}
	var name string
	files, end := 0, 0
	for _, h := range p.Hunks {
		if !fs.ValidPath(h.Path) || h.Path == "." || strings.ContainsAny(h.Path, "\\\x00") || h.Path < name || h.Start < 0 || h.End <= h.Start || h.End-h.Start != len(h.Original) || h.Digest == "" || !utf8.ValidString(h.Original+h.Replacement) {
			return Review{}, ErrUnavailable
		}
		if h.Path != name {
			files++
			name = h.Path
			end = 0
		}
		if h.Start < end {
			return Review{}, ErrUnavailable
		}
		end = h.End
	}
	if len(bases) != files {
		return Review{}, ErrUnavailable
	}
	for _, base := range bases {
		if base == "" {
			return Review{}, ErrUnavailable
		}
	}
	result.Preview, result.Bases, result.State = p, bases, ReviewReady
	wire, err := result.proposalWire()
	if err != nil {
		return Review{}, Unreadable(err)
	}
	if len(wire) > maxProposalBytes {
		return Review{Intent: in, State: ReviewRefused, Reason: relation.ReasonPreviewTooLarge}, nil
	}
	result.Digest = opaque(r.entry.Key, r.entry.root.Authority, string(wire))
	return result, nil
}

func (r *Reviews) get(ctx context.Context, id string) (Review, error) {
	var review Review
	err := r.access(ctx, false, func(tx *sql.Tx) error {
		var n int
		if err := tx.QueryRowContext(ctx, "SELECT length(payload) FROM reviews WHERE owner=? AND authority=? AND plan=?", r.entry.Key, r.entry.root.Authority, id).Scan(&n); err != nil {
			return err
		}
		if n < 0 || n > maxReviewBytes {
			return shell.ErrQuota
		}
		if err := r.reserve(ctx, n); err != nil {
			return err
		}
		var b []byte
		var state ReviewState
		if err := tx.QueryRowContext(ctx, "SELECT state,payload FROM reviews WHERE owner=? AND authority=? AND plan=?", r.entry.Key, r.entry.root.Authority, id).Scan(&state, &b); err != nil {
			return err
		}
		var err error
		review, err = r.decode(b, id, state)
		return err
	})
	if err == nil && review.State == "" {
		err = sql.ErrNoRows
	}
	return review, err
}

func (r *Reviews) Enqueue(ctx context.Context, in relation.Intent) error {
	defer r.Close()
	if err := r.reserve(ctx, maxProposalBytes); err != nil {
		return err
	}
	if in.RootID != r.entry.Key || !in.ValidID() || r.propose == nil {
		return ErrUnavailable
	}
	if prior, err := r.get(ctx, in.PlanID); err == nil && prior.State != ReviewPending {
		return nil
	} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	pending, err := json.Marshal(Review{Intent: in, State: ReviewPending})
	if err != nil {
		return err
	}
	err = r.access(ctx, true, func(tx *sql.Tx) error {
		count, size, _, err := reviewUsage(ctx, tx, in.PlanID)
		if err != nil {
			return err
		}
		if count >= maxReviews || size+len(pending) > maxReviewBytes {
			return shell.ErrQuota
		}
		_, err = tx.ExecContext(ctx, "INSERT INTO reviews VALUES(?,?,?,?,?,?,0) ON CONFLICT(plan) DO NOTHING", in.RootID, r.entry.root.Authority, in.PlanID, target(in), ReviewPending, pending)
		return err
	})
	if err != nil {
		return err
	}
	review, err := r.proposal(ctx, in)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		review = Review{Intent: in, State: ReviewFailed, Reason: relation.ReasonCannotValidateSource}
	}
	_, err = r.save(ctx, review, ReviewPending)
	return err
}

// save moves a proposal on and returns it in the state it was given. A new
// proposal replaces the ready one for the same target. One that goes back to
// ready is itself canceled when another took its place.
func (r *Reviews) save(ctx context.Context, item Review, from ReviewState) (Review, error) {
	b, err := json.Marshal(item)
	if err != nil {
		return Review{}, Unreadable(err)
	}
	err = r.access(ctx, true, func(tx *sql.Tx) error {
		in := item.Intent
		_, size, hunks, err := reviewUsage(ctx, tx, in.PlanID)
		if err != nil {
			return err
		}
		if size+len(b) > maxReviewBytes || hunks+len(item.Preview.Hunks) > maxReviewRows {
			return shell.ErrQuota
		}
		if item.State == ReviewReady && from == ReviewApplying {
			var replaced bool
			if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM reviews WHERE owner=? AND authority=? AND target=? AND plan<>? AND state=?)", r.entry.Key, r.entry.root.Authority, target(in), in.PlanID, ReviewReady).Scan(&replaced); err != nil {
				return err
			}
			if replaced {
				item.State = ReviewCanceled
			}
		}
		res, err := tx.ExecContext(ctx, "UPDATE reviews SET state=?,payload=?,hunks=? WHERE plan=? AND owner=? AND authority=? AND state=?", item.State, b, len(item.Preview.Hunks), in.PlanID, r.entry.Key, r.entry.root.Authority, from)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n != 1 {
			return ErrStale
		}
		if item.State == ReviewReady {
			_, err = tx.ExecContext(ctx, "UPDATE reviews SET state=? WHERE owner=? AND authority=? AND target=? AND plan<>? AND state=?", ReviewCanceled, r.entry.Key, r.entry.root.Authority, target(in), in.PlanID, ReviewReady)
		}
		return err
	})
	if err != nil {
		return Review{}, err
	}
	return item, nil
}
