package worker

import (
	"context"
	"fmt"

	"github.com/lycaon/lycaon/pkg/api"
)

// PromotionStore persists leased promotion outcomes and announces committed changes.
type PromotionStore struct {
	store    *SQLStore
	changes  *jobChanges
	runnable *wakeSignal
}

// BeginMergeApply atomically leases a pending branch for apply.
func (p *PromotionStore) BeginMergeApply(ctx context.Context, jobID string) (string, bool, error) {
	if p == nil || p.store == nil {
		return "", false, fmt.Errorf("promotion store not configured")
	}
	return p.store.BeginMergeApply(ctx, jobID)
}

// RenewMergeApply extends a live merge-apply lease.
func (p *PromotionStore) RenewMergeApply(ctx context.Context, jobID, claimToken string) (bool, error) {
	if p == nil || p.store == nil {
		return false, fmt.Errorf("promotion store not configured")
	}
	return p.store.RenewMergeApply(ctx, jobID, claimToken)
}

// ReleaseMergeApply returns an applying branch to pending under its claim.
func (p *PromotionStore) ReleaseMergeApply(ctx context.Context, jobID, claimToken string) error {
	if p == nil || p.store == nil {
		return fmt.Errorf("promotion store not configured")
	}
	if err := p.store.ReleaseMergeApply(ctx, jobID, claimToken); err != nil {
		return err
	}
	p.changes.byID(ctx, jobID)
	p.runnable.raise()
	return nil
}

// ExpireMergeApply ends the claim of a landing that stays interrupted.
func (p *PromotionStore) ExpireMergeApply(ctx context.Context, jobID, claimToken string) error {
	if p == nil || p.store == nil {
		return fmt.Errorf("promotion store not configured")
	}
	return p.store.ExpireMergeApply(ctx, jobID, claimToken)
}

// ReclaimExpiredMergeApply takes over an orphaned applying row whose lease lapsed.
func (p *PromotionStore) ReclaimExpiredMergeApply(ctx context.Context, jobID string) (string, bool, error) {
	if p == nil || p.store == nil {
		return "", false, fmt.Errorf("promotion store not configured")
	}
	return p.store.ReclaimExpiredMergeApply(ctx, jobID)
}

// MergeApplyLapsed reports whether the merge lease expired.
func (p *PromotionStore) MergeApplyLapsed(ctx context.Context, jobID string) (bool, error) {
	if p == nil || p.store == nil {
		return false, fmt.Errorf("promotion store not configured")
	}
	return p.store.MergeApplyLapsed(ctx, jobID)
}

// ListLandableOverlays returns finished write jobs whose overlays can still be
// landed (including shelved results), oldest first.
func (p *PromotionStore) ListLandableOverlays(ctx context.Context) ([]LandableOverlay, error) {
	if p == nil || p.store == nil {
		return nil, fmt.Errorf("promotion store not configured")
	}
	return p.store.ListLandableOverlays(ctx)
}

// ListMergeApplying returns job ids whose merge status is applying.
func (p *PromotionStore) ListMergeApplying(ctx context.Context) ([]string, error) {
	if p == nil || p.store == nil {
		return nil, fmt.Errorf("promotion store not configured")
	}
	return p.store.ListMergeApplying(ctx)
}

// SetMergeStatuses records a related set of coordinator merge transitions atomically.
func (p *PromotionStore) SetMergeStatuses(ctx context.Context, updates []MergeStatusUpdate) error {
	if p == nil || p.store == nil {
		return fmt.Errorf("promotion store not configured")
	}
	if err := p.store.SetMergeStatuses(ctx, updates); err != nil {
		return err
	}
	p.runnable.raise()
	for _, update := range updates {
		p.changes.byID(ctx, update.JobID)
	}
	return nil
}

// ReadableJob reads a job, a damaged one as far as it can be read.
func (p *PromotionStore) ReadableJob(ctx context.Context, jobID string) (*api.WorkerTask, error) {
	if p == nil || p.store == nil {
		return nil, fmt.Errorf("promotion store not configured")
	}
	return p.store.ReadableJob(ctx, jobID)
}

// DiscardUnreadable gives up the changes of an ended job that cannot be read.
func (p *PromotionStore) DiscardUnreadable(ctx context.Context, jobID string) error {
	if p == nil || p.store == nil {
		return fmt.Errorf("promotion store not configured")
	}
	if err := p.store.DiscardUnreadable(ctx, jobID); err != nil {
		return err
	}
	p.runnable.raise()
	p.changes.byID(ctx, jobID)
	return nil
}

// WorkerBusy reports whether the job's worker has a later round that has not settled.
func (p *PromotionStore) WorkerBusy(ctx context.Context, jobID string) (bool, error) {
	if p == nil || p.store == nil {
		return false, fmt.Errorf("promotion store not configured")
	}
	return p.store.WorkerBusy(ctx, jobID)
}

// CommitPromotion finalizes one landed promotion under its lease.
func (p *PromotionStore) CommitPromotion(ctx context.Context, jobID, claimToken string, commit PromotionCommit) error {
	if p == nil || p.store == nil {
		return fmt.Errorf("promotion store not configured")
	}
	if err := p.store.CommitPromotion(ctx, jobID, claimToken, commit); err != nil {
		return err
	}
	p.changes.byID(ctx, jobID)
	p.runnable.raise()
	for _, update := range commit.ChildStatuses {
		p.changes.byID(ctx, update.JobID)
	}
	for _, carried := range commit.Carried {
		p.changes.byID(ctx, carried)
	}
	return nil
}

// ReleaseDisposedBranch retires a verified result before removing its last copy.
func (p *PromotionStore) ReleaseDisposedBranch(ctx context.Context, jobID string, manager WorkerWorkspaceManager) error {
	if p == nil || p.store == nil {
		return fmt.Errorf("promotion store not configured")
	}
	gone, err := branchDisposal{store: p.store, workspaces: manager}.releaseBranch(ctx, jobID, false)
	if gone || err == nil {
		p.changes.byID(ctx, jobID)
		p.runnable.raise()
	}
	return err
}
