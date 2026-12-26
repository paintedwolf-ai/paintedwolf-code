package workspace

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

// List is a read-only operation. Proposals from a different recipient are not
// observable, even if the same root still exists.
func (r *Reviews) List(ctx context.Context) ([]Review, error) {
	r.Close()
	var items []Review
	err := r.access(ctx, false, func(tx *sql.Tx) error {
		var use reviewUse
		if err := use.scan(tx.QueryRowContext(ctx, countUse, r.entry.Key)); err != nil {
			return err
		}
		if err := r.reserve(ctx, use.bytes); err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `SELECT plan,state,payload FROM reviews WHERE owner=? AND target NOT LIKE '["apply:%' ORDER BY rowid DESC`, r.entry.Key)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var id string
			var state ReviewState
			var b []byte
			if err := rows.Scan(&id, &state, &b); err != nil {
				return err
			}
			item, err := r.decode(b, id, state)
			if err != nil {
				return err
			}
			if item.Intent.Apply != nil {
				continue
			}
			items = append(items, item)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return items, nil
}

func (r *Reviews) Catalog(ctx context.Context, key string) (map[string][][]any, error) {
	if key != r.entry.Key {
		return nil, ErrUnavailable
	}
	items, err := r.List(ctx)
	if err != nil {
		return nil, err
	}
	result := map[string][][]any{"edit_plans": nil, "edit_hunks": nil}
	for _, p := range items {
		// The receipt that made the request and one target identify each row.
		for _, target := range p.Intent.Targets() {
			result["edit_plans"] = append(result["edit_plans"], []any{p.Intent.PlanID, p.Intent.OperationID, target, p.Intent.SnapshotID, string(p.Operation()), string(p.State), int64(len(p.Bases)), p.Digest, p.targetReason(target)})
		}
		for i, h := range p.Preview.Hunks {
			result["edit_hunks"] = append(result["edit_hunks"], []any{p.Intent.PlanID, int64(i + 1), h.Path, int64(h.Start), int64(h.End), h.EvidenceID, fmt.Sprintf("%q -> %q", h.Original, h.Replacement)})
		}
	}
	return result, nil
}

// targetReason says why target was not changed. One plan holds every target of
// a statement, so a target without a fault of its own is refused with another.
func (p Review) targetReason(target string) string {
	if len(p.RefusedTargets) == 0 || slices.Contains(p.RefusedTargets, target) {
		return string(p.Reason)
	}
	return "other_target_refused"
}

// Publish is called only by an authenticated reviewer after revalidation.
// prepared must persist the source journal references before the first effect.
// The results name every file in the order of bases, or none before the first
// effect. An error says why a file was not saved.
type Publish func(ctx context.Context, in relation.Intent, preview relation.Preview, bases []string, prepared func([]string) error) (results []FileResult, err error)

// reviewed reads the exact proposal a person was shown.
func (r *Reviews) reviewed(ctx context.Context, id, digest string) (Review, error) {
	item, err := r.get(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return Review{}, ErrUnavailable
	}
	if err != nil {
		return Review{}, err
	}
	if item.Digest != digest {
		return Review{}, ErrStale
	}
	return item, nil
}

// Decide returns a proposal only in a state that is saved, with what publishing
// said as its reason. An error means that no decision is saved, or that one may
// be saved after files changed.
func (r *Reviews) Decide(ctx context.Context, id, digest string, apply bool, publish Publish) (Review, error) {
	if r.propose == nil || id == "" || digest == "" {
		return Review{}, ErrUnavailable
	}
	done, err := r.f.area.directory.pin(ctx, false)
	if err != nil {
		return Review{}, err
	}
	defer done()
	if _, active := r.f.area.directory.deciding.LoadOrStore(id, true); active {
		return Review{}, ErrBusy
	}
	defer r.f.area.directory.deciding.Delete(id)
	defer r.Close()
	item, err := r.reviewed(ctx, id, digest)
	if err != nil {
		return Review{}, err
	}
	if !apply {
		if item.State == ReviewCanceled {
			return item, nil
		}
		if !item.State.Offers(ActionCancel) {
			return Review{}, ErrStale
		}
		from := item.State
		item.State = ReviewCanceled
		return r.save(ctx, item, from)
	}
	if slices.Contains(ReviewStateAnsweredValues(), item.State) {
		return item, nil
	}
	if !item.State.Offers(ActionApply) {
		return Review{}, ErrStale
	}
	if publish == nil {
		return Review{}, ErrUnavailable
	}
	return r.decideLocked(ctx, item, ReviewReady, publish)
}

func (r *Reviews) decideClaimed(ctx context.Context, item Review, digest string, publish Publish) (Review, error) {
	if r.propose == nil || item.Intent.PlanID == "" || digest == "" || publish == nil {
		return Review{}, ErrUnavailable
	}
	done, err := r.f.area.directory.pin(ctx, false)
	if err != nil {
		return Review{}, err
	}
	defer done()
	if _, active := r.f.area.directory.deciding.LoadOrStore(item.Intent.PlanID, true); active {
		return Review{}, ErrBusy
	}
	defer r.f.area.directory.deciding.Delete(item.Intent.PlanID)
	defer r.Close()
	current, err := r.get(ctx, item.Intent.PlanID)
	if err != nil || current.Digest != digest {
		return Review{}, ErrUnavailable
	}
	switch current.State {
	case ReviewApplied, ReviewPartial, ReviewFailed:
		return current, nil
	case ReviewApplying:
		if len(current.JournalIDs) > 0 {
			r.f.area.directory.deciding.Delete(item.Intent.PlanID)
			return r.reconcileApplying(ctx, current.Intent.PlanID, current.Digest)
		}
		return r.decideLocked(ctx, current, ReviewApplying, publish)
	case ReviewPending, ReviewReady, ReviewRefused, ReviewUnconfirmed, ReviewCanceled, ReviewAwaitingApproval, ReviewAuthorized, ReviewDeclined:
		return Review{}, ErrStale
	default:
		return Review{}, ErrStale
	}
}

func (r *Reviews) decideLocked(ctx context.Context, item Review, from ReviewState, publish Publish) (Review, error) {
	fresh, err := r.currentFrom(ctx, item, from)
	if err != nil || fresh.State != ReviewReady {
		return fresh, err
	}
	if from == ReviewReady {
		item.State = ReviewApplying
		if _, err := r.save(ctx, item, ReviewReady); err != nil {
			return Review{}, err
		}
	}
	results, pubErr := publish(ctx, fresh.Intent, fresh.Preview, fresh.Bases, func(ids []string) error {
		if len(ids) != len(item.Bases) || len(item.JournalIDs) != 0 {
			return ErrUnavailable
		}
		seen := map[string]bool{}
		for _, id := range ids {
			if id == "" || seen[id] {
				return ErrUnavailable
			}
			seen[id] = true
		}
		item.JournalIDs = append([]string(nil), ids...)
		_, err := r.save(ctx, item, ReviewApplying)
		return err
	})
	if len(results) > 0 && (len(results) != len(item.Bases) || len(item.JournalIDs) != len(item.Bases)) {
		// Files may have changed, and this answer does not say which.
		results = slices.Repeat([]FileResult{FileUnknown}, len(item.Bases))
	}
	published := item.publish(results)
	switch {
	case published:
	case errors.Is(pubErr, ErrSourceChanged):
		item.State, item.Reason = ReviewFailed, relation.ReasonSourceChanged
	case pubErr != nil:
		// Nothing was published, and nothing shows that the source changed.
		item.State, item.JournalIDs = ReviewReady, nil
	default:
		item.State, item.Reason = ReviewFailed, relation.ReasonNoPublication
	}
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	settled, err := r.save(cleanup, item, ReviewApplying)
	switch {
	case err != nil && published:
		return Review{}, Unconfirmed(errors.Join(pubErr, err))
	case err != nil || settled.State == ReviewReady:
		return Review{}, errors.Join(pubErr, err)
	}
	return settled, nil
}

// current derives a ready proposal again. One whose source was read and now
// gives another result has ended, and is returned as it was saved. An error
// does not show that the source changed.
func (r *Reviews) current(ctx context.Context, item Review) (Review, error) {
	return r.currentFrom(ctx, item, ReviewReady)
}

func (r *Reviews) currentFrom(ctx context.Context, item Review, from ReviewState) (Review, error) {
	fresh, err := r.proposal(ctx, item.Intent)
	switch {
	case err != nil && !errors.Is(err, ErrSourceChanged):
		return Review{}, err
	case err == nil && fresh.Reason.IsUndecided():
		return Review{}, &SourceError{fresh.Reason}
	case err != nil || fresh.State != ReviewReady || fresh.Digest != item.Digest:
		item.State, item.Reason = ReviewFailed, relation.ReasonSourceChanged
		item.MovedSources = slices.Clone(fresh.MovedSources)
		item.RefusedTargets = slices.Clone(fresh.RefusedTargets)
		return r.save(ctx, item, from)
	}
	return fresh, nil
}

// Inspect requires both the stored immutable digest and a newly derived,
// matching resolution. It produces no acceptance or reusable edit authority.
// A proposal whose source changed is returned as failed.
func (r *Reviews) Inspect(ctx context.Context, id, digest string) (Review, error) {
	if digest == "" {
		return Review{}, ErrUnavailable
	}
	item, err := r.reviewed(ctx, id, digest)
	if err != nil {
		return Review{}, err
	}
	if !item.State.Offers(ActionInspect) {
		return Review{}, ErrStale
	}
	return r.current(ctx, item)
}
