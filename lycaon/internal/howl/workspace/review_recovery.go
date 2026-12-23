package workspace

import (
	"context"

	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

// ObservePublication asks the original source owner about a durable operation.
// Unresolved evidence is distinct from an observed non-publication.
type ObservePublication func(ctx context.Context, journalID string) (committed, settled bool)

// Reconcile consumes existing evidence only. Neither a missing journal nor a
// failed status lookup confers authority to repeat an operation.
func (r *Reviews) Reconcile(ctx context.Context, id, digest string, observe ObservePublication) (Review, error) {
	if r.propose == nil || observe == nil || id == "" || digest == "" {
		return Review{}, ErrUnavailable
	}
	d := r.f.area.directory
	done, err := d.pin(ctx, false)
	if err != nil {
		return Review{}, err
	}
	defer done()
	if _, active := d.deciding.LoadOrStore(id, true); active {
		return Review{}, ErrBusy
	}
	defer d.deciding.Delete(id)
	defer r.Close()
	item, err := r.reviewed(ctx, id, digest)
	if err != nil {
		return Review{}, err
	}
	from := item.State
	switch from {
	case ReviewApplied, ReviewFailed:
		return item, nil
	}
	if !from.Offers(ActionReconcile) {
		return Review{}, ErrStale
	}
	// A publisher must persist all operation references before its first effect.
	item.State, item.Reason = ReviewFailed, relation.ReasonNoPublication
	if len(item.JournalIDs) > 0 {
		if len(item.JournalIDs) != len(item.Bases) {
			return Review{}, unreadable("invalid publication references")
		}
		commits, unresolved := 0, false
		seen := map[string]bool{}
		for _, journal := range item.JournalIDs {
			if journal == "" || seen[journal] {
				return Review{}, unreadable("invalid publication references")
			}
			seen[journal] = true
			yes, settled := observe(ctx, journal)
			if !settled {
				unresolved = true
			} else if yes {
				commits++
			}
		}
		switch {
		case commits == len(item.Bases):
			item.State, item.Reason = ReviewApplied, ""
		case unresolved || commits > 0:
			item.State, item.Reason = ReviewPartial, relation.ReasonInspectSourceLedger
		}
	}
	if err := r.save(ctx, item, from); err != nil {
		return Review{}, err
	}
	return item, nil
}
