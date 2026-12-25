package recovery

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
)

// StackedPromotionRequest specifies parameters for resolving and promoting a stacked child checkpoint.
// Transaction is the promotion it joins; the caller commits it at its own commit fact.
type StackedPromotionRequest struct {
	ChildCheckpointID string
	TargetRoots       map[string]string
	Promoter          *checkpoint.Promoter
	Transaction       *checkpoint.Transaction
	Resolutions       map[layeredfs.QualifiedPath]checkpoint.ConflictResolution
	ImportGitRefs     bool
	TransactionID     string
	// Unlanded names the ancestors whose changes land with the child. The target
	// already holds every other checkpoint in the chain.
	Unlanded []string
}

// StackedPromotionPlan contains the composed effective manifest and three-way preview for a stacked checkpoint.
type StackedPromotionPlan struct {
	ChildCheckpointID     string
	EffectiveCheckpointID string
	ResolvedChain         []string
	EffectiveManifest     checkpoint.Manifest
	Preview               *checkpoint.PromotionPreview
}

// ResolveStackedPromotionPlan resolves the complete parent checkpoint chain (with deletions, whiteouts,
// and replacements), leaves out the ancestors the target already holds, and computes a deterministic
// PromotionPreview relative to trunk bases.
func (c *Coordinator) ResolveStackedPromotionPlan(ctx context.Context, req StackedPromotionRequest) (*StackedPromotionPlan, error) {
	return resolveStackedPromotionPlan(ctx, c, req)
}

func resolveStackedPromotionPlan(ctx context.Context, c *Coordinator, req StackedPromotionRequest) (*StackedPromotionPlan, error) {
	if strings.TrimSpace(req.ChildCheckpointID) == "" || req.Promoter == nil {
		return nil, fmt.Errorf("recovery: ChildCheckpointID and Promoter are required")
	}
	effective, resolvedIDs, err := c.EffectiveManifest(ctx, req.ChildCheckpointID, req.Unlanded)
	if err != nil {
		return nil, err
	}
	preview, err := req.Promoter.PreviewManifest(ctx, effective, req.Resolutions)
	if err != nil {
		return nil, err
	}
	return &StackedPromotionPlan{
		ChildCheckpointID:     req.ChildCheckpointID,
		EffectiveCheckpointID: effective.CheckpointID,
		ResolvedChain:         resolvedIDs,
		EffectiveManifest:     effective,
		Preview:               preview,
	}, nil
}

// EffectiveManifest is what landing a stacked checkpoint changes: its own
// changes, over those of its unlanded ancestors. It also names the whole chain,
// oldest first, and stores nothing.
func (c *Coordinator) EffectiveManifest(ctx context.Context, checkpointID string, unlanded []string) (checkpoint.Manifest, []string, error) {
	_, newestToOldest, err := c.OpenCheckpointChainLayers(ctx, []string{checkpointID})
	if err != nil {
		return checkpoint.Manifest{}, nil, err
	}
	chain := slices.Clone(newestToOldest)
	slices.Reverse(chain)

	landedSet := make(map[string]bool)
	var resolvedIDs []string
	for i, m := range chain {
		resolvedIDs = append(resolvedIDs, m.CheckpointID)
		if i == len(chain)-1 {
			continue
		}
		landedSet[m.CheckpointID] = !slices.Contains(unlanded, m.CheckpointID)
	}

	return composeEffectiveStackedManifest(chain[len(chain)-1], chain, landedSet), resolvedIDs, nil
}

// PromoteStackedCheckpoint resolves the stacked promotion plan and applies its file and ref changes
// through the one promotion transaction. A failure restores the original target.
func (c *Coordinator) PromoteStackedCheckpoint(ctx context.Context, req StackedPromotionRequest) (*checkpoint.PromotionJournalRecord, error) {
	if req.Transaction == nil {
		return nil, fmt.Errorf("recovery: a stacked promotion joins a transaction")
	}
	if err := injectFault(c, PhaseFilePromotion, "promote_start"); err != nil {
		return nil, errors.Join(err, req.Transaction.Rollback(context.WithoutCancel(ctx)))
	}
	plan, err := c.ResolveStackedPromotionPlan(ctx, req)
	if err != nil {
		return nil, errors.Join(err, req.Transaction.Rollback(context.WithoutCancel(ctx)))
	}
	// Applying reads the manifest from the store. A plan alone stores nothing.
	if err := saveManifestToCheckpointStore(c, plan.EffectiveManifest); err != nil {
		return nil, errors.Join(err, req.Transaction.Rollback(context.WithoutCancel(ctx)))
	}
	workerID := plan.EffectiveManifest.WorkerID
	if err := recordPromotionTransition(c, workerID, StateBegin, req.ChildCheckpointID, "promote_stacked"); err != nil {
		return nil, errors.Join(err, req.Transaction.Rollback(context.WithoutCancel(ctx)))
	}
	// The claim is durable before any target changes, and only settlement releases it, so a failed
	// promotion's whole chain stays available for repair.
	if err := c.AcquireClaim(RetentionClaim{
		ClaimID:       stackedPromotionClaim(req.ChildCheckpointID),
		Kind:          ClaimPromotion,
		HolderID:      req.ChildCheckpointID,
		WorkerID:      workerID,
		CheckpointIDs: plan.ResolvedChain,
	}); err != nil {
		return nil, errors.Join(err, req.Transaction.Rollback(context.WithoutCancel(ctx)))
	}
	txID := req.TransactionID
	if txID == "" {
		txID = "tx-" + req.ChildCheckpointID
	}
	rec, err := req.Transaction.ApplyCheckpoint(ctx, req.Promoter, checkpoint.ApplyRequest{
		TransactionID: txID,
		Preview:       plan.Preview,
		ImportGitRefs: req.ImportGitRefs,
		FaultInjector: func(stage checkpoint.ApplyFaultStage) error {
			if stage == checkpoint.ApplyFaultMidFileApply {
				return injectFault(c, PhaseFilePromotion, "mid_file_apply")
			}
			if stage == checkpoint.ApplyFaultAfterFilesBeforeRefs {
				return injectFault(c, PhaseRefImport, "before_ref_import")
			}
			return nil
		},
	})
	if err != nil {
		return nil, errors.Join(err, recordPromotionTransition(c, workerID, StateFailed, req.ChildCheckpointID, "promote_stacked"))
	}
	return rec, nil
}

// SettleStackedPromotion closes a stacked promotion once its commit fact is durable.
func (c *Coordinator) SettleStackedPromotion(childCheckpointID string) error {
	m, err := c.cfg.CheckpointStore.LoadManifest(childCheckpointID)
	if err != nil {
		return err
	}
	if err := c.ReleaseClaim(stackedPromotionClaim(childCheckpointID)); err != nil {
		return err
	}
	return recordPromotionTransition(c, m.WorkerID, StateCommitted, childCheckpointID, "promote_stacked")
}

func stackedPromotionClaim(childCheckpointID string) string {
	return "claim-promote-" + childCheckpointID
}

// recordPromotionTransition journals a promotion of a worker that has a journal; a checkpoint can
// outlive its worker's journal once that worker's own result was released.
func recordPromotionTransition(c *Coordinator, workerID string, state TransitionState, checkpointID, op string) error {
	err := c.RecordTransition(workerID, "", PhaseFilePromotion, state, checkpointID, op, nil, false)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func saveManifestToCheckpointStore(c *Coordinator, m checkpoint.Manifest) error {
	cpDir := filepath.Join(c.cfg.CheckpointStore.RootDir(), "checkpoints", m.CheckpointID)
	if err := os.MkdirAll(cpDir, 0o700); err != nil {
		return err
	}
	return writeAtomicJSON(c, cpDir, "manifest.json", m)
}
