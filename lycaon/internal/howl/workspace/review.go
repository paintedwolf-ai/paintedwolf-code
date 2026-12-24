package workspace

import (
	"context"

	"database/sql"

	"encoding/json"
	"errors"
	"io/fs"
	"maps"
	"path/filepath"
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
	MovedSources          []string `json:",omitempty"`
	RefusedTargets        []string `json:",omitempty"`
	ClaimedBy             string   `json:",omitempty"`
	JournalIDs            []string
}
type Propose func(context.Context, relation.Intent) (relation.Preview, []string, error)

type Reviews struct {
	f       *Frame
	entry   Entry
	propose Propose
	publish Publish
	observe ObservePublication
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

// WithObserve configures durable source-journal observation for crash recovery.
func (r *Reviews) WithObserve(o ObservePublication) *Reviews {
	if r != nil {
		r.observe = o
	}
	return r
}

func (r *Reviews) CanPreview() bool { return r != nil && r.propose != nil }
func (r *Reviews) CanApply() bool   { return r != nil && r.propose != nil && r.publish != nil }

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
			free, err := claimWrite(ctx, filepath.Join(d.dir, ledgerName))
			if err != nil {
				return err
			}
			defer free()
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

// target is the JSON list of what a request acts on. A later request replaces
// an earlier ready plan when they share any of it.
func target(in relation.Intent) (string, error) {
	names := in.Targets()
	kind := "retarget"
	switch {
	case in.Apply != nil:
		kind, names = "apply", []string{in.Apply.PlanID + ":" + in.PlanID}
	case len(in.Rename) > 0:
		kind = "rename"
	}
	for i, name := range names {
		names[i] = kind + ":" + name
	}
	b, err := json.Marshal(names)
	return string(b), err
}

func (r *Reviews) proposal(ctx context.Context, in relation.Intent) (Review, error) {
	if r.propose == nil || in.RootID != r.entry.Key || !in.ValidID() || in.SnapshotID == "" || in.OperationID == "" || (len(in.Rename) == 0) == (len(in.Retarget) == 0) {
		return Review{}, ErrUnavailable
	}
	p, bases, err := r.propose(ctx, in)
	if err != nil {
		return Review{}, err
	}
	result := Review{Intent: in, State: "refused", Reason: p.Reason, MovedSources: slices.Clone(p.MovedSources), RefusedTargets: slices.Clone(p.RefusedTargets)}
	if p.Reason != "" {
		if len(result.MovedSources) > 0 {
			result.Reason = "stale_source:" + strings.Join(result.MovedSources, ",")
		}
		return result, nil
	}
	if len(in.SourceDigests) > 0 {
		movedSet := map[string]bool{}
		for _, h := range p.Hunks {
			if want, ok := in.SourceDigests[h.Path]; ok && want != "" && want != h.Digest {
				movedSet[h.Path] = true
			}
		}
		if len(movedSet) > 0 {
			moved := slices.Sorted(maps.Keys(movedSet))
			return Review{Intent: in, State: "refused", Reason: "stale_source:" + strings.Join(moved, ","), MovedSources: moved}, nil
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
	if !isTerminalReviewState(applied.State) {
		if err != nil {
			return err
		}
		return ErrUnavailable
	}
	return durableOutcomeError(planID, applied, err)
}

func (r *Reviews) reconcileApplying(ctx context.Context, planID, digest string) (Review, error) {
	if r.observe == nil {
		return Review{}, ErrUnavailable
	}
	rec, err := r.Reconcile(ctx, planID, digest, r.observe)
	if err != nil {
		return Review{}, err
	}
	if rec.State == "applied" {
		return rec, nil
	}
	if !isTerminalReviewState(rec.State) {
		return Review{}, ErrUnavailable
	}
	return rec, durableOutcomeError(planID, rec, nil)
}

func (r *Reviews) insertPending(ctx context.Context, in relation.Intent) error {
	pending, err := json.Marshal(Review{Intent: in, State: "pending"})
	if err != nil {
		return err
	}
	targets, err := target(in)
	if err != nil {
		return err
	}
	return r.access(ctx, true, func(tx *sql.Tx) error {
		count, size, _, err := reviewUsage(ctx, tx, in.PlanID)
		if err != nil || count >= maxReviews || size+len(pending) > maxReviewBytes {
			if err := r.discardRetired(ctx, tx); err != nil {
				return err
			}
			count, size, _, err = reviewUsage(ctx, tx, in.PlanID)
		}
		if err != nil || count >= maxReviews || size+len(pending) > maxReviewBytes {
			return shell.ErrQuota
		}
		_, err = tx.ExecContext(ctx, "INSERT INTO reviews VALUES(?,?,?,?,'pending',?,0) ON CONFLICT(plan) DO NOTHING", in.RootID, r.entry.root.Authority, in.PlanID, targets, pending)
		return err
	})
}

// stored returns the proposal a reviewer named by its id and digest.
func (r *Reviews) stored(ctx context.Context, id, digest string) (Review, error) {
	item, err := r.get(ctx, id)
	if errors.Is(err, sql.ErrNoRows) || err == nil && item.Digest != digest {
		return Review{}, ErrUnavailable
	}
	return item, err
}

func (r *Reviews) Enqueue(ctx context.Context, in relation.Intent) error {
	defer r.Close()
	if err := r.reserve(ctx, maxProposalBytes); err != nil {
		return err
	}
	if in.RootID != r.entry.Key || !in.ValidID() {
		return ErrUnavailable
	}
	if err := r.adoptRetired(ctx, in); err != nil {
		return err
	}
	if in.Apply != nil {
		return r.enqueueApply(ctx, in)
	}
	if r.propose == nil {
		return ErrUnavailable
	}
	if !in.PreviewOnly && r.publish == nil {
		return &shell.IntentOutcomeError{PlanID: in.PlanID, State: "refused", Reason: "apply_unavailable", Err: ErrUnavailable}
	}
	if prior, err := r.get(ctx, in.PlanID); err == nil && prior.State != "pending" {
		switch prior.State {
		case "applied":
			return nil
		case "applying":
			if len(prior.JournalIDs) == 0 {
				applied, err := r.decideClaimed(ctx, prior, prior.Digest, r.publish)
				if err == nil && applied.State == "applied" {
					return nil
				}
				if !isTerminalReviewState(applied.State) {
					if err != nil {
						return err
					}
					return ErrUnavailable
				}
				return durableOutcomeError(in.PlanID, applied, err)
			}
			_, err := r.reconcileApplying(ctx, in.PlanID, prior.Digest)
			return err
		case "ready":
			if !in.PreviewOnly {
				return r.applyCommitted(ctx, in.PlanID, prior.Digest)
			}
			return nil
		default:
			return &shell.IntentOutcomeError{PlanID: in.PlanID, State: prior.State, Reason: prior.Reason, MovedSources: prior.MovedSources, Durable: true}
		}
	} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err := r.insertPending(ctx, in); err != nil {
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
		return &shell.IntentOutcomeError{PlanID: in.PlanID, State: review.State, Reason: review.Reason, MovedSources: review.MovedSources, Durable: true}
	}
	if !in.PreviewOnly && review.State == "ready" {
		return r.applyCommitted(ctx, in.PlanID, review.Digest)
	}
	return nil
}

func (r *Reviews) save(ctx context.Context, item Review, from string) error {
	b, err := json.Marshal(item)
	if err != nil {
		return ErrUnavailable
	}
	targets, err := target(item.Intent)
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
			_, err = tx.ExecContext(ctx, "UPDATE reviews SET state='canceled' WHERE owner=? AND authority=? AND plan<>? AND state='ready' AND EXISTS(SELECT 1 FROM json_each(reviews.target) AS old JOIN json_each(?) AS new ON old.value=new.value)", r.entry.Key, r.entry.root.Authority, in.PlanID, targets)
		}
		return err
	})
}
