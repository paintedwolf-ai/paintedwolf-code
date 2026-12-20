package workspace

import (
	"context"

	"database/sql"

	"encoding/json"
	"errors"
	"io/fs"
	"maps"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

// Review is the immutable proposal and its disposition. JournalIDs are
// references into the host source ledger, never a second source recovery log.
type Review struct {
	Intent                relation.Intent
	Preview               relation.Preview
	Bases                 []string
	Digest, State, Reason string
	JournalIDs            []string
}
type Propose func(context.Context, relation.Intent) (relation.Preview, []string, error)

type Reviews struct {
	f       *Frame
	entry   Entry
	propose Propose
	publish Publish
	budget  relation.Budget
	release []func()
}

// WithPublish configures commit-time application for preview=0 and apply_requests.
func (r *Reviews) WithPublish(p Publish) *Reviews {
	if r != nil && r.propose != nil {
		r.publish = p
	}
	return r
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
				return ErrUnavailable
			}
			return nil
		}
		mode := "ro"
		if write {
			mode = "rw"
		}
		db, err := privateDB(d.dir, mode)
		if err != nil {
			return ErrUnavailable
		}
		defer func() { _ = db.Close() }()
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return ErrUnavailable
		}
		defer func() { _ = tx.Rollback() }()
		if err := fn(tx); err != nil {
			return err
		}
		if tx.Commit() != nil {
			return ErrUnavailable
		}
		return nil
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
	result := Review{Intent: in, State: "refused", Reason: p.Reason}
	if p.Reason != "" {
		if p.Reason == "stale_snapshot" && len(in.SourceDigests) > 0 {
			result.Reason = "stale_source:" + strings.Join(slices.Sorted(maps.Keys(in.SourceDigests)), ",")
		}
		return result, nil
	}
	if len(in.SourceDigests) > 0 {
		for _, h := range p.Hunks {
			if want, ok := in.SourceDigests[h.Path]; ok && want != "" && want != h.Digest {
				return Review{Intent: in, State: "refused", Reason: "stale_source:" + h.Path}, nil
			}
		}
	}
	if p.Digest == "" || len(p.Hunks) == 0 || len(p.Hunks) > 4096 {
		return Review{}, ErrUnavailable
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
	result.Preview, result.Bases, result.State = p, bases, "ready"
	wire, err := result.proposalWire()
	if err != nil {
		return Review{}, ErrUnavailable
	}
	if len(wire) > maxProposalBytes {
		return Review{Intent: in, State: "refused", Reason: "preview_too_large"}, nil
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
		var state string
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

func (r *Reviews) applyCommitted(ctx context.Context, planID, digest string) error {
	applied, err := r.Decide(ctx, planID, digest, true, r.publish)
	if err == nil && applied.State == "applied" {
		return nil
	}
	state := applied.State
	if state == "" {
		state = "failed"
	}
	reason := applied.Reason
	if reason == "" && err != nil {
		reason = err.Error()
	}
	return &shell.IntentOutcomeError{PlanID: planID, State: state, Reason: reason, Err: err}
}

func (r *Reviews) Enqueue(ctx context.Context, in relation.Intent) error {
	defer r.Close()
	if err := r.reserve(ctx, maxProposalBytes); err != nil {
		return err
	}
	if in.RootID != r.entry.Key || !in.ValidID() {
		return ErrUnavailable
	}
	if in.Apply != nil {
		if r.publish == nil || in.Apply.PlanID == "" || in.Apply.Digest == "" {
			return &shell.IntentOutcomeError{PlanID: in.Apply.PlanID, State: "refused", Reason: "apply_unavailable", Err: ErrUnavailable}
		}
		return r.applyCommitted(ctx, in.Apply.PlanID, in.Apply.Digest)
	}
	if r.propose == nil {
		return ErrUnavailable
	}
	if prior, err := r.get(ctx, in.PlanID); err == nil && prior.State != "pending" {
		switch prior.State {
		case "applied":
			return nil
		case "ready":
			if !in.PreviewOnly && r.publish != nil {
				return r.applyCommitted(ctx, in.PlanID, prior.Digest)
			}
			return nil
		default:
			if r.publish != nil {
				return &shell.IntentOutcomeError{PlanID: in.PlanID, State: prior.State, Reason: prior.Reason}
			}
			return nil
		}
	} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	pending, err := json.Marshal(Review{Intent: in})
	if err != nil {
		return err
	}
	err = r.access(ctx, true, func(tx *sql.Tx) error {
		count, size, _, err := reviewUsage(ctx, tx, in.PlanID)
		if err != nil || count >= maxReviews || size+len(pending) > maxReviewBytes {
			return shell.ErrQuota
		}
		_, err = tx.ExecContext(ctx, "INSERT INTO reviews VALUES(?,?,?,?,'pending',?,0) ON CONFLICT(plan) DO NOTHING", in.RootID, r.entry.root.Authority, in.PlanID, target(in), pending)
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
		review = Review{Intent: in, State: "failed", Reason: "cannot_validate_source"}
	}
	if err := r.save(ctx, review, "pending"); err != nil {
		return err
	}
	if review.State == "refused" || review.State == "failed" {
		if r.publish != nil {
			return &shell.IntentOutcomeError{PlanID: in.PlanID, State: review.State, Reason: review.Reason}
		}
		return nil
	}
	if !in.PreviewOnly && r.publish != nil && review.State == "ready" {
		return r.applyCommitted(ctx, in.PlanID, review.Digest)
	}
	return nil
}

func (r *Reviews) save(ctx context.Context, item Review, from string) error {
	b, err := json.Marshal(item)
	if err != nil {
		return ErrUnavailable
	}
	return r.access(ctx, true, func(tx *sql.Tx) error {
		in := item.Intent
		_, size, hunks, err := reviewUsage(ctx, tx, in.PlanID)
		if err != nil || size+len(b) > maxReviewBytes || hunks+len(item.Preview.Hunks) > maxReviewRows {
			return shell.ErrQuota
		}
		res, err := tx.ExecContext(ctx, "UPDATE reviews SET state=?,payload=?,hunks=? WHERE plan=? AND owner=? AND authority=? AND state=?", item.State, b, len(item.Preview.Hunks), in.PlanID, r.entry.Key, r.entry.root.Authority, from)
		if err != nil {
			return ErrUnavailable
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			return ErrStale
		}
		if item.State == "ready" {
			_, err = tx.ExecContext(ctx, "UPDATE reviews SET state='canceled' WHERE owner=? AND authority=? AND target=? AND plan<>? AND state='ready'", r.entry.Key, r.entry.root.Authority, target(in), in.PlanID)
		}
		return err
	})
}
