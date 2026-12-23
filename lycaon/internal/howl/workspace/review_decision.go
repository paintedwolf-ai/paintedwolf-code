package workspace

import (
	"context"
	"database/sql"

	"errors"
	"fmt"
	"time"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

// List is a read-only operation. Proposals from a different recipient or
// authority are not observable, even if the same root still exists.
func (r *Reviews) List(ctx context.Context) ([]Review, error) {
	r.Close()
	var items []Review
	err := r.access(ctx, false, func(tx *sql.Tx) error {
		var use reviewUse
		if err := use.scan(tx.QueryRowContext(ctx, countUse+" AND authority=?", r.entry.Key, r.entry.root.Authority)); err != nil {
			return err
		}
		if err := r.reserve(ctx, use.bytes); err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, "SELECT plan,state,payload FROM reviews WHERE owner=? AND authority=? ORDER BY rowid DESC", r.entry.Key, r.entry.root.Authority)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var id, state string
			var b []byte
			if err := rows.Scan(&id, &state, &b); err != nil {
				return err
			}
			item, err := r.decode(b, id, state)
			if err != nil {
				return err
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
		if p.Intent.Rename == nil {
			op = "retarget"
		}
		result["edit_plans"] = append(result["edit_plans"], []any{p.Intent.PlanID, p.Intent.SnapshotID, op, p.State, int64(len(p.Bases)), p.Digest, p.Reason})
		for i, h := range p.Preview.Hunks {
			result["edit_hunks"] = append(result["edit_hunks"], []any{p.Intent.PlanID, int64(i + 1), h.Path, int64(h.Start), int64(h.End), h.EvidenceID, fmt.Sprintf("%q -> %q", h.Original, h.Replacement)})
		}
	}
	return result, nil
}

// Publish is called only by an authenticated reviewer after revalidation.
// prepared must persist the source journal references before the first effect.
// The result reports the number of observed commits and any uncertain effects.
type Publish func(ctx context.Context, in relation.Intent, preview relation.Preview, bases []string, prepared func([]string) error) (committed int, uncertain bool, err error)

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

// failedRead reports a read that gave no answer about the source.
func failedRead(err error) bool {
	if err != nil && !shell.Decided(err) {
		return true
	}
	switch shell.Kind(err) {
	case shell.Unreadable, shell.Busy, shell.Interrupted, shell.BudgetExceeded:
		return true
	}
	return false
}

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
	fresh, err := r.current(ctx, item.Intent, digest)
	if err != nil && !errors.Is(err, ErrSourceChanged) {
		// Nothing shows that the source changed.
		return Review{}, err
	}
	if err != nil {
		item.State, item.Reason = "failed", "source_changed"
		return item, errors.Join(ErrStale, r.save(ctx, item, "ready"))
	}
	item.State = "applying"
	if err := r.save(ctx, item, "ready"); err != nil {
		return Review{}, err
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
	case errors.Is(pubErr, ErrSourceChanged):
		item.State, item.Reason = "failed", "source_changed"
	case pubErr != nil:
		// Nothing was published, and nothing shows that the source changed.
		item.State, item.JournalIDs = "ready", nil
	default:
		item.State, item.Reason = "failed", "no_publication"
	}
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	saveErr := r.save(cleanup, item, "applying")
	if committed > 0 || uncertain {
		saveErr = Unconfirmed(saveErr)
	}
	return item, errors.Join(pubErr, saveErr)
}

// current derives the proposal again. ErrSourceChanged means that the source
// was read and now gives a different one.
func (r *Reviews) current(ctx context.Context, in relation.Intent, digest string) (Review, error) {
	fresh, err := r.proposal(ctx, in)
	switch {
	case err != nil:
		return Review{}, err
	case relation.Incomplete(fresh.Reason):
		return Review{}, &SourceError{SourceIncomplete}
	case SourceReason(fresh.Reason).refuses():
		return Review{}, &SourceError{SourceReason(fresh.Reason)}
	case fresh.State != "ready" || fresh.Digest != digest:
		return Review{}, ErrSourceChanged
	}
	return fresh, nil
}

// Inspect requires both the stored immutable digest and a newly derived,
// matching resolution. It produces no acceptance or reusable edit authority.
func (r *Reviews) Inspect(ctx context.Context, id, digest string) (Review, error) {
	if digest == "" {
		return Review{}, ErrUnavailable
	}
	item, err := r.reviewed(ctx, id, digest)
	if err != nil {
		return Review{}, err
	}
	if item.State != "ready" {
		return Review{}, ErrStale
	}
	return r.current(ctx, item.Intent, digest)
}
