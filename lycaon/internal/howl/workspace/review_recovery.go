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
	if from == ReviewApplied || from == ReviewPartial || from == ReviewFailed {
		return item, nil
	}
	if !from.Offers(ActionReconcile) {
		return Review{}, ErrStale
	}
	// A publisher must persist all operation references before its first effect.
	item.State, item.Reason = ReviewFailed, relation.ReasonNoPublication
	if len(item.JournalIDs) > 0 {
		if len(item.JournalIDs) != len(item.Bases) {
			return Review{}, corrupt("invalid publication references")
		}
		if len(item.Results) != 0 && len(item.Results) != len(item.Bases) {
			return Review{}, corrupt("invalid publication outcomes")
		}
		results := make([]FileResult, len(item.JournalIDs))
		seen := map[string]bool{}
		for i, journal := range item.JournalIDs {
			if journal == "" || seen[journal] {
				return Review{}, corrupt("invalid publication references")
			}
			seen[journal] = true
			if len(item.Results) == len(item.Bases) && (item.Results[i] == FileSaved || item.Results[i] == FileNotSaved) {
				results[i] = item.Results[i]
				continue
			}
			yes, settled := observe(ctx, journal)
			switch {
			case !settled:
				results[i] = FileUnknown
			case yes:
				results[i] = FileSaved
			default:
				results[i] = FileNotSaved
			}
		}
		if !item.publish(results) {
			item.State, item.Reason = ReviewFailed, relation.ReasonNoPublication
		}
	}
	return r.save(ctx, item, from)
}
