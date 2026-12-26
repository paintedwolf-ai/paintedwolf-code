package workspace

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strconv"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

func structuredFailureReason(err error) string {
	switch {
	case errors.Is(err, ErrStale):
		return "source_changed"
	case errors.Is(err, ErrBusy):
		return "apply_busy"
	case errors.Is(err, ErrUnavailable):
		return "apply_unavailable"
	case errors.Is(err, shell.ErrQuota):
		return "quota_exceeded"
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return "interrupted"
	default:
		return "apply_failed"
	}
}

func applyReceiptReason(code string) relation.ReviewReason { return relation.ReviewReason(code) }

// openReviewStates lists, as JSON, the states of a request with work left.
var openReviewStates = "[" + strconv.Quote(string(ReviewPending)) + "," + strconv.Quote(string(ReviewApplying)) + "]"

func isTerminalReviewState(state ReviewState) bool {
	switch state {
	case ReviewApplied, ReviewRefused, ReviewFailed, ReviewPartial, ReviewUnconfirmed, ReviewCanceled:
		return true
	case ReviewPending, ReviewReady, ReviewApplying, ReviewAwaitingApproval, ReviewAuthorized, ReviewDeclined:
		return false
	default:
		return false
	}
}

func fileOutcomeSplit(rec Review) (saved, unsaved []string) {
	outcomes := rec.Outcomes()
	if len(outcomes) == 0 {
		return nil, nil
	}
	for _, out := range outcomes {
		switch out.Result {
		case FileSaved:
			saved = append(saved, out.Path)
		case FileNotSaved:
			unsaved = append(unsaved, out.Path)
		case FileUnknown:
			return nil, nil
		}
	}
	return saved, unsaved
}

func deriveReasonForState(state ReviewState, reason relation.ReviewReason, err error) relation.ReviewReason {
	if reason != "" || err == nil {
		return reason
	}
	if state.ofSource("") {
		return ""
	}
	if candidate := applyReceiptReason(structuredFailureReason(err)); state.ofSource(candidate) {
		return candidate
	}
	return ""
}

func durableOutcomeError(planID string, rec Review, err error) error {
	state := rec.State
	if state == "" {
		state = ReviewFailed
	}
	reason := deriveReasonForState(state, rec.Reason, err)
	saved, unsaved := fileOutcomeSplit(rec)
	return &shell.IntentOutcomeError{
		PlanID:       planID,
		State:        string(state),
		Reason:       string(reason),
		MovedSources: slices.Clone(rec.MovedSources),
		SavedFiles:   saved,
		UnsavedFiles: unsaved,
		Durable:      true,
		Err:          err,
	}
}

type applyClaimKind uint8

const (
	applyAlreadyTerminal applyClaimKind = iota + 1
	applyRefusedNow
	applyRunClaimed
	applyReconcile
)

type applyClaim struct {
	kind    applyClaimKind
	receipt Review
	target  Review
	err     error
}

func (r *Reviews) getInTx(ctx context.Context, tx *sql.Tx, id string) (Review, bool, error) {
	var state ReviewState
	var b []byte
	err := tx.QueryRowContext(ctx, "SELECT state,payload FROM reviews WHERE owner=? AND plan=?", r.entry.Key, id).Scan(&state, &b)
	if errors.Is(err, sql.ErrNoRows) {
		return Review{}, false, nil
	}
	if err != nil {
		return Review{}, false, ErrUnavailable
	}
	item, err := r.decode(b, id, state)
	if err != nil {
		return Review{}, false, err
	}
	return item, true, nil
}

func (r *Reviews) upsertReceiptInTx(ctx context.Context, tx *sql.Tx, rec Review) error {
	if !rec.State.ofSource(rec.Reason) {
		return ErrUnavailable
	}
	b, err := json.Marshal(rec)
	if err != nil {
		return ErrUnavailable
	}
	use, err := r.undecided(ctx, tx, []relation.Intent{rec.Intent})
	if err != nil {
		return err
	}
	use.rows, use.bytes = use.rows+1, use.bytes+len(b)
	if !use.fits() {
		return shell.ErrQuota
	}
	targets, err := target(rec.Intent)
	if err != nil {
		return ErrUnavailable
	}
	res, err := tx.ExecContext(ctx,
		"INSERT INTO reviews VALUES(?,?,?,?,?,0) ON CONFLICT(plan) DO UPDATE SET state=excluded.state, payload=excluded.payload WHERE reviews.state IN (SELECT value FROM json_each(?))",
		rec.Intent.RootID, rec.Intent.PlanID, targets, rec.State, b, openReviewStates)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return ErrStale
	}
	return nil
}

// claimApply atomically binds the winning apply_requests intent to its target
// plan's transition from ready -> applying in one SQLite transaction, or
// derives the exact disposition for replays, crashes, and contenders.
func (r *Reviews) claimApply(ctx context.Context, in relation.Intent) (applyClaim, error) {
	var out applyClaim
	err := r.access(ctx, true, func(tx *sql.Tx) error {
		prior, hasPrior, err := r.getInTx(ctx, tx, in.PlanID)
		if err != nil {
			return err
		}
		if hasPrior && prior.State != ReviewPending && prior.State != ReviewApplying {
			var target Review
			if in.Apply.PlanID != "" {
				tp, hasTarget, getErr := r.getInTx(ctx, tx, in.Apply.PlanID)
				if getErr != nil {
					return getErr
				}
				if hasTarget && tp.ClaimedBy == in.PlanID {
					target = tp
				}
			}
			out = applyClaim{kind: applyAlreadyTerminal, receipt: prior, target: target}
			return nil
		}
		if in.Apply.PlanID == "" || in.Apply.Digest == "" {
			rec := Review{Intent: in, State: ReviewRefused, Reason: applyReceiptReason("apply_unavailable")}
			if err := r.upsertReceiptInTx(ctx, tx, rec); err != nil {
				return err
			}
			out = applyClaim{kind: applyRefusedNow, receipt: rec, err: ErrUnavailable}
			return nil
		}
		targetPlan, hasTarget, err := r.getInTx(ctx, tx, in.Apply.PlanID)
		if err != nil {
			return err
		}
		if !hasTarget || targetPlan.Digest != in.Apply.Digest {
			rec := Review{Intent: in, State: ReviewRefused, Reason: applyReceiptReason("invalid_plan")}
			if err := r.upsertReceiptInTx(ctx, tx, rec); err != nil {
				return err
			}
			out = applyClaim{kind: applyRefusedNow, receipt: rec, err: ErrUnavailable}
			return nil
		}
		switch targetPlan.State {
		case ReviewReady:
			if r.publish == nil {
				rec := Review{Intent: in, State: ReviewRefused, Reason: applyReceiptReason("apply_unavailable")}
				if err := r.upsertReceiptInTx(ctx, tx, rec); err != nil {
					return err
				}
				out = applyClaim{kind: applyRefusedNow, receipt: rec, err: ErrUnavailable}
				return nil
			}
			targetPlan.State = ReviewApplying
			targetPlan.ClaimedBy = in.PlanID
			tb, err := json.Marshal(targetPlan)
			if err != nil {
				return ErrUnavailable
			}
			res, err := tx.ExecContext(ctx,
				"UPDATE reviews SET state=?,payload=? WHERE plan=? AND owner=? AND state=?",
				ReviewApplying, tb, targetPlan.Intent.PlanID, r.entry.Key, ReviewReady)
			if err != nil {
				return ErrUnavailable
			}
			if n, err := res.RowsAffected(); err != nil || n != 1 {
				return ErrStale
			}
			rec := Review{Intent: in, State: ReviewApplying}
			if err := r.upsertReceiptInTx(ctx, tx, rec); err != nil {
				return err
			}
			out = applyClaim{kind: applyRunClaimed, receipt: rec, target: targetPlan}
			return nil

		case ReviewApplying:
			if targetPlan.ClaimedBy != in.PlanID {
				rec := Review{Intent: in, State: ReviewRefused, Reason: applyReceiptReason("plan_already_applying")}
				if err := r.upsertReceiptInTx(ctx, tx, rec); err != nil {
					return err
				}
				out = applyClaim{kind: applyRefusedNow, receipt: rec, err: ErrStale}
				return nil
			}
			rec := Review{Intent: in, State: ReviewApplying}
			if err := r.upsertReceiptInTx(ctx, tx, rec); err != nil {
				return err
			}
			if len(targetPlan.JournalIDs) == 0 {
				out = applyClaim{kind: applyRunClaimed, receipt: rec, target: targetPlan}
			} else {
				out = applyClaim{kind: applyReconcile, receipt: rec, target: targetPlan}
			}
			return nil

		case ReviewPending, ReviewApplied, ReviewRefused, ReviewFailed, ReviewPartial, ReviewUnconfirmed, ReviewCanceled, ReviewAwaitingApproval, ReviewAuthorized, ReviewDeclined:
			if targetPlan.ClaimedBy == in.PlanID {
				// Target already reached terminal state (e.g. crash before apply receipt save).
				// Sync receipt from target's terminal outcome without replaying.
				rec := Review{
					Intent:       in,
					State:        targetPlan.State,
					Reason:       targetPlan.Reason,
					MovedSources: slices.Clone(targetPlan.MovedSources),
				}
				if err := r.upsertReceiptInTx(ctx, tx, rec); err != nil {
					return err
				}
				out = applyClaim{kind: applyAlreadyTerminal, receipt: rec, target: targetPlan}
				return nil
			}
			rec := Review{Intent: in, State: ReviewRefused, Reason: applyReceiptReason("plan_already_" + string(targetPlan.State))}
			if err := r.upsertReceiptInTx(ctx, tx, rec); err != nil {
				return err
			}
			out = applyClaim{kind: applyRefusedNow, receipt: rec, err: ErrStale}
			return nil
		default:
			return ErrUnavailable
		}
	})
	return out, err
}

// syncApplyReceipt persists a terminal apply_requests receipt only when the
// target plan has reached a matching durable terminal state. Transient or
// storage failures are propagated without overwriting an in-progress winner.
func (r *Reviews) syncApplyReceipt(ctx context.Context, in relation.Intent, targetOutcome Review, applyErr error) error {
	if !isTerminalReviewState(targetOutcome.State) {
		if applyErr != nil {
			return applyErr
		}
		return ErrUnavailable
	}
	state := targetOutcome.State
	reason := deriveReasonForState(state, targetOutcome.Reason, applyErr)
	rec := Review{
		Intent:       in,
		State:        state,
		Reason:       reason,
		MovedSources: slices.Clone(targetOutcome.MovedSources),
	}
	if err := r.access(ctx, true, func(tx *sql.Tx) error {
		return r.upsertReceiptInTx(ctx, tx, rec)
	}); err != nil {
		return err
	}
	if applyErr == nil && state == ReviewApplied {
		return nil
	}
	return durableOutcomeError(in.Apply.PlanID, targetOutcome, applyErr)
}

func (r *Reviews) enqueueApply(ctx context.Context, in relation.Intent) error {
	if r.propose == nil {
		return ErrUnavailable
	}
	claim, err := r.claimApply(ctx, in)
	if err != nil {
		return err
	}
	switch claim.kind {
	case applyAlreadyTerminal:
		if claim.receipt.State == ReviewApplied {
			return nil
		}
		if claim.target.Intent.PlanID != "" && claim.target.ClaimedBy == in.PlanID {
			return durableOutcomeError(in.Apply.PlanID, claim.target, nil)
		}
		return durableOutcomeError(in.Apply.PlanID, claim.receipt, nil)
	case applyRefusedNow:
		return durableOutcomeError(in.Apply.PlanID, claim.receipt, claim.err)
	case applyRunClaimed:
		if r.publish == nil {
			return ErrUnavailable
		}
		applied, applyErr := r.decideClaimed(ctx, claim.target, in.Apply.Digest, r.publish)
		return r.syncApplyReceipt(ctx, in, applied, applyErr)
	case applyReconcile:
		rec, recErr := r.reconcileApplying(ctx, claim.target.Intent.PlanID, claim.target.Digest)
		return r.syncApplyReceipt(ctx, in, rec, recErr)
	default:
		return ErrUnavailable
	}
}

// RecoverPending discovers and finishes unfinished pending or applying requests
// from the durable review ledger with no caller resubmission or live stage.
// ErrBusy means a running caller still drives that request and will finish it.
func (r *Reviews) RecoverPending(ctx context.Context) error {
	if r == nil || r.propose == nil {
		return nil
	}
	var applies, plans []Review
	err := r.access(ctx, false, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx,
			"SELECT plan,state,payload FROM reviews WHERE owner=? AND state IN (SELECT value FROM json_each(?)) ORDER BY rowid ASC",
			r.entry.Key, openReviewStates)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var id string
			var state ReviewState
			var b []byte
			if rows.Scan(&id, &state, &b) != nil {
				return ErrUnavailable
			}
			item, err := r.decode(b, id, state)
			if err != nil {
				return err
			}
			if item.Intent.Apply != nil {
				applies = append(applies, item)
			} else {
				plans = append(plans, item)
			}
		}
		return rows.Err()
	})
	if err != nil {
		return err
	}
	var errs []error
	for _, item := range applies {
		if err := r.Enqueue(ctx, []relation.Intent{item.Intent})[item.Intent.PlanID]; unfinished(err) {
			errs = append(errs, err)
		}
	}
	for _, item := range plans {
		current, err := r.get(ctx, item.Intent.PlanID)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if current.State != ReviewPending && current.State != ReviewApplying {
			continue
		}
		if current.State == ReviewPending {
			if err := r.Enqueue(ctx, []relation.Intent{current.Intent})[current.Intent.PlanID]; unfinished(err) {
				errs = append(errs, err)
			}
			continue
		}
		// current.State == ReviewApplying
		if len(current.JournalIDs) == 0 {
			if r.publish == nil {
				continue
			}
			if res, err := r.decideClaimed(ctx, current, current.Digest, r.publish); unfinished(err) && (!isTerminalReviewState(res.State) || !errors.Is(err, ErrStale)) {
				errs = append(errs, err)
			}
		} else {
			if _, err := r.reconcileApplying(ctx, current.Intent.PlanID, current.Digest); unfinished(err) {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

func unfinished(err error) bool {
	return err != nil && !errors.Is(err, ErrBusy) && !shell.IsDurableOutcome(err)
}
