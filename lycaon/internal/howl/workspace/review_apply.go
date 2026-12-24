package workspace

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"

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

// reviewStates says of every state of a request whether work is left on it.
// A ready plan waits for a decision, which is no work.
var reviewStates = map[string]struct{ open, ended bool }{
	"ready":    {},
	"pending":  {open: true},
	"applying": {open: true},
	"applied":  {ended: true},
	"refused":  {ended: true},
	"failed":   {ended: true},
	"partial":  {ended: true},
	"canceled": {ended: true},
}

// openReviewStates lists, as JSON, the states of a request with work left.
var openReviewStates = func() string {
	var open []string
	for state, kind := range reviewStates {
		if kind.open {
			open = append(open, strconv.Quote(state))
		}
	}
	return "[" + strings.Join(open, ",") + "]"
}()

func isTerminalReviewState(state string) bool { return reviewStates[state].ended }

func durableOutcomeError(planID string, rec Review, err error) error {
	state := rec.State
	if state == "" {
		state = "failed"
	}
	reason := rec.Reason
	if reason == "" {
		reason = structuredFailureReason(err)
	}
	return &shell.IntentOutcomeError{
		PlanID:       planID,
		State:        state,
		Reason:       reason,
		MovedSources: slices.Clone(rec.MovedSources),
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
	var state string
	var b []byte
	err := tx.QueryRowContext(ctx, "SELECT state,payload FROM reviews WHERE owner=? AND authority=? AND plan=?", r.entry.Key, r.entry.root.Authority, id).Scan(&state, &b)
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
	b, err := json.Marshal(rec)
	if err != nil {
		return ErrUnavailable
	}
	count, size, _, err := reviewUsage(ctx, tx, rec.Intent.PlanID)
	if err != nil || count >= maxReviews || size+len(b) > maxReviewBytes {
		return shell.ErrQuota
	}
	targets, err := target(rec.Intent)
	if err != nil {
		return ErrUnavailable
	}
	res, err := tx.ExecContext(ctx,
		"INSERT INTO reviews VALUES(?,?,?,?,?,?,0) ON CONFLICT(plan) DO UPDATE SET state=excluded.state, payload=excluded.payload WHERE reviews.state IN (SELECT value FROM json_each(?))",
		rec.Intent.RootID, r.entry.root.Authority, rec.Intent.PlanID, targets, rec.State, b, openReviewStates)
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
		if hasPrior && prior.State != "pending" && prior.State != "applying" {
			out = applyClaim{kind: applyAlreadyTerminal, receipt: prior}
			return nil
		}
		if in.Apply.PlanID == "" || in.Apply.Digest == "" {
			rec := Review{Intent: in, State: "refused", Reason: "apply_unavailable"}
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
			rec := Review{Intent: in, State: "refused", Reason: "invalid_plan"}
			if err := r.upsertReceiptInTx(ctx, tx, rec); err != nil {
				return err
			}
			out = applyClaim{kind: applyRefusedNow, receipt: rec, err: ErrUnavailable}
			return nil
		}
		switch targetPlan.State {
		case "ready":
			if r.publish == nil {
				rec := Review{Intent: in, State: "refused", Reason: "apply_unavailable"}
				if err := r.upsertReceiptInTx(ctx, tx, rec); err != nil {
					return err
				}
				out = applyClaim{kind: applyRefusedNow, receipt: rec, err: ErrUnavailable}
				return nil
			}
			targetPlan.State = "applying"
			targetPlan.ClaimedBy = in.PlanID
			tb, err := json.Marshal(targetPlan)
			if err != nil {
				return ErrUnavailable
			}
			res, err := tx.ExecContext(ctx,
				"UPDATE reviews SET state='applying',payload=? WHERE plan=? AND owner=? AND authority=? AND state='ready'",
				tb, targetPlan.Intent.PlanID, r.entry.Key, r.entry.root.Authority)
			if err != nil {
				return ErrUnavailable
			}
			if n, err := res.RowsAffected(); err != nil || n != 1 {
				return ErrStale
			}
			rec := Review{Intent: in, State: "applying"}
			if err := r.upsertReceiptInTx(ctx, tx, rec); err != nil {
				return err
			}
			out = applyClaim{kind: applyRunClaimed, receipt: rec, target: targetPlan}
			return nil

		case "applying":
			if targetPlan.ClaimedBy != in.PlanID {
				rec := Review{Intent: in, State: "refused", Reason: "plan_already_applying"}
				if err := r.upsertReceiptInTx(ctx, tx, rec); err != nil {
					return err
				}
				out = applyClaim{kind: applyRefusedNow, receipt: rec, err: ErrStale}
				return nil
			}
			rec := Review{Intent: in, State: "applying"}
			if err := r.upsertReceiptInTx(ctx, tx, rec); err != nil {
				return err
			}
			if len(targetPlan.JournalIDs) == 0 {
				out = applyClaim{kind: applyRunClaimed, receipt: rec, target: targetPlan}
			} else {
				out = applyClaim{kind: applyReconcile, receipt: rec, target: targetPlan}
			}
			return nil

		default:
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
			rec := Review{Intent: in, State: "refused", Reason: "plan_already_" + targetPlan.State}
			if err := r.upsertReceiptInTx(ctx, tx, rec); err != nil {
				return err
			}
			out = applyClaim{kind: applyRefusedNow, receipt: rec, err: ErrStale}
			return nil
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
	state, reason := targetOutcome.State, targetOutcome.Reason
	if applyErr == nil && state == "applied" {
		reason = ""
	} else if reason == "" {
		reason = structuredFailureReason(applyErr)
	}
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
	if applyErr == nil && state == "applied" {
		return nil
	}
	return durableOutcomeError(in.Apply.PlanID, rec, applyErr)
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
		if claim.receipt.State == "applied" {
			return nil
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
	if err := r.recoverRetired(ctx); err != nil {
		return err
	}
	var applies, plans []Review
	err := r.access(ctx, false, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx,
			"SELECT plan,state,payload FROM reviews WHERE owner=? AND authority=? AND state IN (SELECT value FROM json_each(?)) ORDER BY rowid ASC",
			r.entry.Key, r.entry.root.Authority, openReviewStates)
		if err != nil {
			return ErrUnavailable
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var id, state string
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
		if err := r.Enqueue(ctx, item.Intent); unfinished(err) {
			errs = append(errs, err)
		}
	}
	for _, item := range plans {
		current, err := r.get(ctx, item.Intent.PlanID)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if current.State != "pending" && current.State != "applying" {
			continue
		}
		if current.State == "pending" {
			if err := r.Enqueue(ctx, current.Intent); unfinished(err) {
				errs = append(errs, err)
			}
			continue
		}
		// current.State == "applying"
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
