package workspace

import (
	"context"
	"database/sql"

	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

// List is a read-only operation. Proposals from a different recipient or
// authority are not observable, even if the same root still exists.
func (r *Reviews) List(ctx context.Context) ([]Review, error) {
	r.Close()
	var items []Review
	err := r.access(ctx, false, func(tx *sql.Tx) error {
		_, size, _, err := reviewUsage(ctx, tx, "")
		if err != nil {
			return err
		}
		if err := r.reserve(ctx, size); err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, "SELECT plan,state,payload FROM reviews WHERE owner=? AND authority=? ORDER BY rowid DESC", r.entry.Key, r.entry.root.Authority)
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
		op := "rename"
		if len(p.Intent.Rename) == 0 {
			op = "retarget"
		}
		// The receipt that made the request and one target identify each row.
		for _, target := range p.Intent.Targets() {
			result["edit_plans"] = append(result["edit_plans"], []any{p.Intent.PlanID, p.Intent.OperationID, target, p.Intent.SnapshotID, op, p.State, int64(len(p.Bases)), p.Digest, p.targetReason(target)})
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
		return p.Reason
	}
	return "other_target_refused"
}

// Publish is called only by an authenticated reviewer after revalidation.
// prepared must persist the source journal references before the first effect.
// The result reports the number of observed commits and any uncertain effects.
type Publish func(ctx context.Context, in relation.Intent, preview relation.Preview, bases []string, prepared func([]string) error) (committed int, uncertain bool, err error)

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
	item, err := r.get(ctx, id)
	if err != nil || item.Digest != digest {
		return Review{}, ErrUnavailable
	}
	if !apply {
		if item.State == "canceled" {
			return item, nil
		}
		if item.State != "ready" {
			return Review{}, ErrStale
		}
		item.State = "canceled"
		return item, r.save(ctx, item, "ready")
	}
	switch item.State {
	case "applied", "partial", "failed":
		return item, nil
	case "ready":
		if publish == nil {
			return Review{}, ErrUnavailable
		}
	default:
		return Review{}, ErrStale
	}
	return r.decideLocked(ctx, item, digest, "ready", publish)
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
	case "applied", "partial", "failed":
		return current, nil
	case "applying":
		if len(current.JournalIDs) > 0 {
			r.f.area.directory.deciding.Delete(item.Intent.PlanID)
			return r.reconcileApplying(ctx, current.Intent.PlanID, current.Digest)
		}
		return r.decideLocked(ctx, current, digest, "applying", publish)
	default:
		return Review{}, ErrStale
	}
}

func (r *Reviews) decideLocked(ctx context.Context, item Review, digest, from string, publish Publish) (Review, error) {
	fresh, err := r.proposal(ctx, item.Intent)
	if err != nil || fresh.Digest != digest || fresh.State != "ready" {
		item.State = "failed"
		item.MovedSources = slices.Clone(fresh.MovedSources)
		item.RefusedTargets = slices.Clone(fresh.RefusedTargets)
		if len(item.MovedSources) > 0 {
			item.Reason = "stale_source:" + strings.Join(item.MovedSources, ",")
		} else {
			item.Reason = "source_changed"
		}
		if saveErr := r.save(ctx, item, from); saveErr != nil {
			return Review{}, saveErr
		}
		return item, ErrStale
	}
	if from == "ready" {
		item.State = "applying"
		if err := r.save(ctx, item, "ready"); err != nil {
			return Review{}, err
		}
	}
	committed, uncertain, pubErr := publish(ctx, fresh.Intent, fresh.Preview, fresh.Bases, func(ids []string) error {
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
		return r.save(ctx, item, "applying")
	})
	switch {
	case !uncertain && pubErr == nil && committed == len(item.Bases) && len(item.JournalIDs) == committed:
		item.State = "applied"
	case committed > 0 || uncertain:
		item.State, item.Reason = "partial", "inspect_source_ledger"
	default:
		item.State, item.Reason = "failed", "no_publication"
	}
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if saveErr := r.save(cleanup, item, "applying"); saveErr != nil {
		return Review{}, errors.Join(pubErr, saveErr)
	}
	return item, pubErr
}

// Inspect requires both the stored immutable digest and a newly derived,
// matching resolution. It produces no acceptance or reusable edit authority.
func (r *Reviews) Inspect(ctx context.Context, id, digest string) (Review, error) {
	item, err := r.get(ctx, id)
	if err != nil || item.State != "ready" || item.Digest != digest || digest == "" {
		return Review{}, ErrUnavailable
	}
	current, err := r.proposal(ctx, item.Intent)
	if err != nil || current.State != "ready" || current.Digest != digest {
		return Review{}, ErrStale
	}
	return current, nil
}
