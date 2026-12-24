package workspace

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"github.com/lycaon/lycaon/internal/howl/shell"
)

// Aggregate limits include all retired recipients. Each request reserves its
// payload and journal references before it can become an actionable proposal.
const (
	maxReviews       = 128
	maxReviewBytes   = 2 << 20
	maxReviewRows    = 4096
	maxProposalBytes = 768 << 10
)

func reviewUsage(ctx context.Context, tx *sql.Tx, exclude string) (count, size, hunks int, err error) {
	err = tx.QueryRowContext(ctx, "SELECT count(*),coalesce(sum(length(payload)),0),coalesce(sum(hunks),0) FROM reviews WHERE plan<>?", exclude).Scan(&count, &size, &hunks)
	if err != nil {
		return 0, 0, 0, cmp.Or(ctx.Err(), Unreadable(err))
	}
	if count < 0 || size < 0 || hunks < 0 || count > maxReviews || size > maxReviewBytes || hunks > maxReviewRows {
		err = shell.ErrQuota
	}
	return
}

func (r *Reviews) reserve(ctx context.Context, n int) error {
	// JSON decoding, original wire bytes, integrity checks, quoted snippets and
	// the transient SQL values overlap for a bounded portion of a shell call.
	release, err := r.budget.Reserve(ctx, r.entry.Key, int64(16*n+16384))
	if err != nil {
		return err
	}
	r.release = append(r.release, release)
	return nil
}

// Close releases the current statement's result projection once consumed.
func (r *Reviews) Close() {
	for _, release := range r.release {
		release()
	}
	r.release = nil
}

// proposalWire binds the original ready proposal, regardless of later
// disposition or journal updates. Normalize only this value copy.
func (item Review) proposalWire() ([]byte, error) {
	item.Digest, item.State, item.Reason, item.JournalIDs = "", ReviewReady, "", nil
	return json.Marshal(item)
}

func (r *Reviews) decode(b []byte, id string, state ReviewState) (Review, error) {
	var item Review
<<<<<<< HEAD
	if len(b) > maxReviewBytes || json.Unmarshal(b, &item) != nil || item.Intent.RootID != r.entry.Key || item.Intent.PlanID != id || !item.Intent.ValidID() || item.State != state && !(state == ReviewCanceled && item.State == ReviewReady) {
		return Review{}, corrupt("invalid saved proposal")
=======
	if len(b) > maxReviewBytes || json.Unmarshal(b, &item) != nil || item.Intent.RootID != r.entry.Key || item.Intent.PlanID != id || !item.Intent.ValidID() || item.State != state && !(state == "canceled" && item.State == "ready") {
		return Review{}, corrupt("invalid saved proposal")
>>>>>>> 79c3b5a1bdf280f010787cbed1b1358e0fa33ca2
	}
	if item.Digest != "" {
		wire, err := item.proposalWire()
		if err != nil || opaque(r.entry.Key, r.entry.root.Authority, string(wire)) != item.Digest {
			return Review{}, corrupt("invalid saved proposal")
		}
<<<<<<< HEAD
	} else if len(item.Preview.Hunks) != 0 || len(item.Bases) != 0 || state != ReviewPending && state != ReviewRefused && state != ReviewFailed {
		return Review{}, corrupt("invalid saved proposal")
=======
	} else if len(item.Preview.Hunks) != 0 || len(item.Bases) != 0 || state != "pending" && state != "refused" && state != "failed" {
		return Review{}, corrupt("invalid saved proposal")
>>>>>>> 79c3b5a1bdf280f010787cbed1b1358e0fa33ca2
	}
	item.State = state
	return item, nil
}
