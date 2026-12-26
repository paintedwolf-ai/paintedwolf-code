package workspace

import (
	"context"
	"database/sql"
	"encoding/json"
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
// Results says what became of each file when not all of them were saved.
type Review struct {
	Intent         relation.Intent
	Preview        relation.Preview
	Bases          []string
	Digest         string
	State          ReviewState
	Reason         relation.ReviewReason
	MovedSources   []string `json:",omitempty"`
	RefusedTargets []string `json:",omitempty"`
	ClaimedBy      string   `json:",omitempty"`
	JournalIDs     []string
	Results        []FileResult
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
				return unreadable("missing ledger")
			}
			return nil
		}
		mode := "ro"
		if write {
			mode = "rw"
		}
		return d.useLedger(ctx, mode, func(db *sql.DB) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			// A canceled transaction is rolled back by a goroutine of database/sql,
			// which the next ledger open can outrun. Roll back synchronously before
			// releasing the turn; statements inside fn still observe ctx.
			tx, err := db.BeginTx(context.WithoutCancel(ctx), nil)
			if err != nil {
				return err
			}
			defer func() { _ = tx.Rollback() }()
			if err := fn(tx); err != nil {
				return err
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			return tx.Commit()
		})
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
	result := Review{Intent: in, State: ReviewRefused, Reason: p.Reason, MovedSources: slices.Clone(p.MovedSources), RefusedTargets: slices.Clone(p.RefusedTargets)}
	if p.Reason != "" {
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
			return Review{Intent: in, State: ReviewRefused, Reason: relation.ReasonStaleSnapshot, MovedSources: moved}, nil
		}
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
	result.Digest = r.digest(wire)
	return result, nil
}

// digest names one proposal of this database. The right to act on it is asked
// when it is shown and again when it is decided, so it is no part of the digest.
func (r *Reviews) digest(wire []byte) string { return opaque(r.entry.Key, string(wire)) }

func (r *Reviews) get(ctx context.Context, id string) (Review, error) {
	var review Review
	err := r.access(ctx, false, func(tx *sql.Tx) error {
		var n int
		if err := tx.QueryRowContext(ctx, "SELECT length(payload) FROM reviews WHERE owner=? AND plan=?", r.entry.Key, id).Scan(&n); err != nil {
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
		if err := tx.QueryRowContext(ctx, "SELECT state,payload FROM reviews WHERE owner=? AND plan=?", r.entry.Key, id).Scan(&state, &b); err != nil {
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
	if err == nil && applied.State == ReviewApplied {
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
	if rec.State == ReviewApplied {
		return rec, nil
	}
	if !isTerminalReviewState(rec.State) {
		return Review{}, ErrUnavailable
	}
	return rec, durableOutcomeError(planID, rec, nil)
}

// waitingReview is what a request stores until its proposal is prepared.
func (r *Reviews) waitingReview(in relation.Intent) ([]byte, error) {
	item := Review{Intent: in, State: ReviewPending}
	wire, err := item.proposalWire()
	if err != nil {
		return nil, err
	}
	item.Digest = r.digest(wire)
	return json.Marshal(item)
}

// Admit refuses a request before it commits when the proposals nobody decided
// yet leave no room for it. The database that holds the requests has a single
// writer, so the requests themselves keep the room until they are stored.
func (r *Reviews) Admit(ctx context.Context, waiting []relation.Intent) error {
	if r.propose == nil {
		return ErrUnavailable
	}
	return r.access(ctx, true, func(tx *sql.Tx) error {
		use, err := r.undecided(ctx, tx, waiting)
		if err != nil {
			return err
		}
		for _, in := range waiting {
			b, err := r.waitingReview(in)
			if err != nil {
				return err
			}
			use.rows, use.bytes = use.rows+1, use.bytes+len(b)
		}
		// A proposal changes at least one place.
		use.hunks++
		if !use.fits() {
			return ErrReviewsFull
		}
		return nil
	})
}

// Enqueue stores the waiting requests in their order, prepares each proposal
// and returns what it could not settle. Admit found the room, so storing never
// asks for it again.
func (r *Reviews) Enqueue(ctx context.Context, waiting []relation.Intent) map[string]error {
	defer r.Close()
	left := map[string]error{}
	states := map[string]ReviewState{}
	var normal []relation.Intent
	for _, in := range waiting {
		if in.Apply != nil {
			if err := r.reserve(ctx, maxProposalBytes); err != nil {
				left[in.PlanID] = err
				continue
			}
			if err := r.enqueueApply(ctx, in); err != nil {
				left[in.PlanID] = err
			}
			continue
		}
		if !in.PreviewOnly && r.publish == nil {
			left[in.PlanID] = &shell.IntentOutcomeError{PlanID: in.PlanID, State: string(ReviewRefused), Reason: "apply_unavailable", Err: ErrUnavailable}
			continue
		}
		normal = append(normal, in)
	}
	if len(normal) == 0 {
		return left
	}
	err := r.reserve(ctx, maxProposalBytes)
	if err == nil {
		err = r.queue(ctx, normal, states)
	}
	for _, in := range normal {
		if err != nil {
			left[in.PlanID] = err
			continue
		}
		switch states[in.PlanID] {
		case ReviewPending:
			if err := r.prepare(ctx, in, normal); err != nil {
				left[in.PlanID] = err
			}
		case ReviewApplied:
			// Already applied.
		case ReviewApplying:
			if prior, getErr := r.get(ctx, in.PlanID); getErr == nil {
				if len(prior.JournalIDs) == 0 {
					applied, decErr := r.decideClaimed(ctx, prior, prior.Digest, r.publish)
					if decErr != nil || applied.State != ReviewApplied {
						if !isTerminalReviewState(applied.State) {
							if decErr != nil {
								left[in.PlanID] = decErr
							} else {
								left[in.PlanID] = ErrUnavailable
							}
						} else {
							left[in.PlanID] = durableOutcomeError(in.PlanID, applied, decErr)
						}
					}
				} else if _, recErr := r.reconcileApplying(ctx, in.PlanID, prior.Digest); recErr != nil {
					left[in.PlanID] = recErr
				}
			} else {
				left[in.PlanID] = getErr
			}
		case ReviewReady:
			if !in.PreviewOnly {
				if prior, getErr := r.get(ctx, in.PlanID); getErr == nil {
					if appErr := r.applyCommitted(ctx, in.PlanID, prior.Digest); appErr != nil {
						left[in.PlanID] = appErr
					}
				} else {
					left[in.PlanID] = getErr
				}
			}
		case ReviewRefused, ReviewFailed, ReviewPartial, ReviewUnconfirmed, ReviewCanceled, ReviewAwaitingApproval, ReviewAuthorized, ReviewDeclined:
			if !in.PreviewOnly {
				if prior, getErr := r.get(ctx, in.PlanID); getErr == nil {
					saved, unsaved := fileOutcomeSplit(prior)
					left[in.PlanID] = &shell.IntentOutcomeError{PlanID: in.PlanID, State: string(prior.State), Reason: string(prior.Reason), MovedSources: prior.MovedSources, SavedFiles: saved, UnsavedFiles: unsaved, Durable: true}
				} else {
					left[in.PlanID] = getErr
				}
			}
		default:
			left[in.PlanID] = ErrUnavailable
		}
	}
	return left
}

func (r *Reviews) queue(ctx context.Context, waiting []relation.Intent, states map[string]ReviewState) error {
	if r.propose == nil {
		return ErrUnavailable
	}
	return r.access(ctx, true, func(tx *sql.Tx) error {
		for _, in := range waiting {
			if in.RootID != r.entry.Key || !in.ValidID() {
				return ErrUnavailable
			}
			targets, err := target(in)
			if err != nil {
				return ErrUnavailable
			}
			payload, err := r.waitingReview(in)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, "INSERT INTO reviews VALUES(?,?,?,?,?,0) ON CONFLICT(plan) DO NOTHING", in.RootID, in.PlanID, targets, ReviewPending, payload); err != nil {
				return err
			}
			var state ReviewState
			if err := tx.QueryRowContext(ctx, "SELECT state FROM reviews WHERE plan=? AND owner=?", in.PlanID, r.entry.Key).Scan(&state); err != nil {
				return err
			}
			states[in.PlanID] = state
		}
		return r.giveWay(ctx, tx, waiting)
	})
}

// prepare settles a stored request. A source that was not read says nothing
// about the request, which then stays waiting.
func (r *Reviews) prepare(ctx context.Context, in relation.Intent, waiting []relation.Intent) error {
	item, err := r.proposal(ctx, in)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if failedRead(err) {
		return err
	}
	if err != nil {
		item = Review{Intent: in, State: ReviewFailed, Reason: relation.ReasonCannotValidateSource}
	}
	if err := r.access(ctx, true, func(tx *sql.Tx) error {
		if item.State == ReviewReady {
			b, err := json.Marshal(item)
			if err != nil {
				return err
			}
			use, err := r.undecided(ctx, tx, []relation.Intent{in})
			if err != nil {
				return err
			}
			use.rows, use.bytes, use.hunks = use.rows+1, use.bytes+len(b), use.hunks+len(item.Preview.Hunks)
			superseded, err := replaced(ctx, tx, in.PlanID)
			if err != nil {
				return err
			}
			switch {
			case superseded:
				item.State = ReviewCanceled
			case !use.fits():
				item = Review{Intent: in, State: ReviewRefused, Reason: relation.ReasonReviewsFull}
			}
		}
		if err := r.update(ctx, tx, item, ReviewPending); err != nil {
			return err
		}
		if item.State == ReviewReady {
			if err := r.cancelOlderOverlappingReady(ctx, tx, in.PlanID); err != nil {
				return err
			}
		}
		return r.giveWay(ctx, tx, waiting)
	}); err != nil {
		return err
	}
	if !in.PreviewOnly {
		if item.State == ReviewRefused || item.State == ReviewFailed || item.State == ReviewPartial || item.State == ReviewUnconfirmed {
			saved, unsaved := fileOutcomeSplit(item)
			return &shell.IntentOutcomeError{PlanID: in.PlanID, State: string(item.State), Reason: string(item.Reason), MovedSources: item.MovedSources, SavedFiles: saved, UnsavedFiles: unsaved, Durable: true}
		}
		if item.State == ReviewReady {
			return r.applyCommitted(ctx, in.PlanID, item.Digest)
		}
	}
	return nil
}

// failedRead reports a read that gave no answer about the source.
func failedRead(err error) bool {
	return err != nil && (!shell.Decided(err) || shell.Kind(err).IsUndecided())
}

// replaced reports whether a newer proposal that shares any target took the
// place of this one, regardless of target order.
func replaced(ctx context.Context, tx *sql.Tx, plan string) (bool, error) {
	replacing, err := jsonList(ReviewStateReplacingValues())
	if err != nil {
		return false, err
	}
	var found bool
	err = tx.QueryRowContext(ctx, `
		SELECT EXISTS(
			SELECT 1 FROM reviews AS mine
			JOIN reviews AS newer ON newer.owner = mine.owner
			WHERE mine.plan = ?
				AND newer.rowid > mine.rowid
				AND newer.state IN (SELECT value FROM json_each(?))
				AND EXISTS(
					SELECT 1 FROM json_each(mine.target) AS a
					JOIN json_each(newer.target) AS b ON a.value = b.value
				)
		)`, plan, replacing).Scan(&found)
	return found, err
}

// cancelOlderOverlappingReady cancels older ready proposals that share any
// target with plan, using the same overlap and age rule as replaced.
func (r *Reviews) cancelOlderOverlappingReady(ctx context.Context, tx *sql.Tx, plan string) error {
	_, err := tx.ExecContext(ctx, `
		UPDATE reviews SET state = ?
		WHERE owner = ?
			AND state = ?
			AND rowid < (SELECT rowid FROM reviews WHERE owner = ? AND plan = ?)
			AND EXISTS(
				SELECT 1 FROM json_each(reviews.target) AS old
				JOIN json_each((SELECT target FROM reviews WHERE owner = ? AND plan = ?)) AS cur
				ON old.value = cur.value
			)`,
		ReviewCanceled, r.entry.Key, ReviewReady, r.entry.Key, plan, r.entry.Key, plan)
	return err
}

// save records a decision or its outcome and returns the proposal in the state
// it was given. One that goes back to ready is canceled when it was replaced,
// and otherwise cancels any older overlapping ready proposals.
func (r *Reviews) save(ctx context.Context, item Review, from ReviewState) (Review, error) {
	if !item.State.ofSource(item.Reason) {
		return Review{}, ErrUnavailable
	}
	err := r.access(ctx, true, func(tx *sql.Tx) error {
		if item.State == ReviewReady && from == ReviewApplying {
			superseded, err := replaced(ctx, tx, item.Intent.PlanID)
			if err != nil {
				return err
			}
			if superseded {
				item.State = ReviewCanceled
			}
		}
		if err := r.update(ctx, tx, item, from); err != nil {
			return err
		}
		if item.State == ReviewReady && from == ReviewApplying {
			return r.cancelOlderOverlappingReady(ctx, tx, item.Intent.PlanID)
		}
		return nil
	})
	if err != nil {
		return Review{}, err
	}
	return item, nil
}

func (r *Reviews) update(ctx context.Context, tx *sql.Tx, item Review, from ReviewState) error {
	if !item.State.ofSource(item.Reason) {
		return ErrUnavailable
	}
	b, err := json.Marshal(item)
	if err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, "UPDATE reviews SET state=?,payload=?,hunks=? WHERE plan=? AND owner=? AND state=?", item.State, b, len(item.Preview.Hunks), item.Intent.PlanID, r.entry.Key, from)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return ErrStale
	}
	return nil
}
