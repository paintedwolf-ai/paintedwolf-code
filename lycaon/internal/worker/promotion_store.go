package worker

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/lycaon/lycaon/internal/scan/obligation"
	"github.com/lycaon/lycaon/internal/sourcefeed"
	"github.com/lycaon/lycaon/internal/sourceledger"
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

// ReclaimExpiredMergeApply takes over an orphaned applying row whose lease lapsed.
func (p *PromotionStore) ReclaimExpiredMergeApply(ctx context.Context, jobID string) (string, bool, error) {
	if p == nil || p.store == nil {
		return "", false, fmt.Errorf("promotion store not configured")
	}
	return p.store.ReclaimExpiredMergeApply(ctx, jobID)
}

// ListPendingOverlays returns completed jobs whose overlays await promotion.
func (p *PromotionStore) ListPendingOverlays(ctx context.Context) ([]PendingOverlay, error) {
	if p == nil || p.store == nil {
		return nil, fmt.Errorf("promotion store not configured")
	}
	return p.store.ListPendingOverlays(ctx)
}

// ListMergeApplying returns job ids whose merge status is applying.
func (p *PromotionStore) ListMergeApplying(ctx context.Context) ([]string, error) {
	if p == nil || p.store == nil {
		return nil, fmt.Errorf("promotion store not configured")
	}
	return p.store.ListMergeApplying(ctx)
}

// SetMergeStatus records coordinator merge state for a worker branch.
func (p *PromotionStore) SetMergeStatus(ctx context.Context, jobID string, status api.WorkerMergeStatus) error {
	if p == nil || p.store == nil {
		return fmt.Errorf("promotion store not configured")
	}
	if err := p.store.SetMergeStatus(ctx, jobID, status); err != nil {
		return err
	}
	p.changes.byID(ctx, jobID)
	p.runnable.raise()
	return nil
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

// ClearWorkerWorkspace clears branch metadata after merge or abort.
func (p *PromotionStore) ClearWorkerWorkspace(ctx context.Context, jobID string) error {
	if p == nil || p.store == nil {
		return fmt.Errorf("promotion store not configured")
	}
	if err := p.store.ClearWorkerWorkspace(ctx, jobID); err != nil {
		return err
	}
	p.changes.byID(ctx, jobID)
	p.runnable.raise()
	return nil
}

type MergeStatusUpdate struct {
	JobID  string
	Status api.WorkerMergeStatus
}

type PromotionCommit struct {
	Plan     obligation.Plan
	Recorder sourceledger.BatchRecorder
	// Documents writes staged editor imports before Records, whose text states reference them.
	Documents     PromotedDocumentWriter
	Records       []sourceledger.RecordInput
	Changes       []sourcefeed.Change
	ChildStatuses []MergeStatusUpdate
	// Carried names the results whose changes this promotion landed with its own.
	Carried []string
}

// PromotedDocumentWriter joins the promotion transaction with staged editor document imports.
type PromotedDocumentWriter interface {
	CommitTx(ctx context.Context, tx *sql.Tx) error
}
