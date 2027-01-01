package workspace

import (
	"context"
	"errors"
	"fmt"
	"maps"

	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
)

// ErrBranchRetained reports a branch that holds the only copy of a result or has unsettled
// runtime. Retention steps aside; it is not a sweep failure.
var ErrBranchRetained = errors.New("worker branch is retained")

// EvictWorkerBranch is the retention path. A worker with a recovery journal evicts only from a
// complete verified checkpoint. Without a journal, check the saved result and project files.
func (m *Manager) EvictWorkerBranch(ctx context.Context, branchRoot string, saved *SavedBranch) error {
	if err := m.CheckFolder(ctx, branchRoot); err != nil {
		return fmt.Errorf("%w: %w", ErrBranchRetained, err)
	}
	jobID := BranchName(branchRoot)
	coord, _, err := m.recoveryCoordinatorForJob(jobID) //nolint:contextcheck // The shared private Git store opens once for the engine, not for this call.
	if errors.Is(err, errNoWorkerJournal) {
		evictErr := EvictJobTree(ctx, m.placement.stateRoot, branchRoot, saved)
		if evictErr != nil {
			return fmt.Errorf("%w: %w", ErrBranchRetained, evictErr)
		}
		m.advanceIncarnation(branchRoot)
		return nil
	}
	if err != nil {
		return fmt.Errorf("%w: %w", ErrBranchRetained, err)
	}
	if err := evictTree(ctx, m.placement.stateRoot, branchRoot, func(clear func(BranchEvidence) error) error {
		if err := storageForBranch(m.placement.branchRoot, branchRoot, coord).evictCheckpointStorage(ctx, clear); err != nil {
			return err
		}
		leave, err := holdFolder(context.WithoutCancel(ctx), branchRoot, soleUse)
		if err != nil {
			return err
		}
		defer leave()
		releaseBranchClaimState(branchRoot)
		return nil
	}); err != nil {
		if errors.Is(err, recovery.ErrEvictUnsealedWorkRefused) {
			return fmt.Errorf("%w: %w", ErrBranchRetained, err)
		}
		return err
	}
	m.advanceIncarnation(branchRoot)
	return nil
}

// The provision lock covers removal and finishing an interrupted eviction
// before reusing the address. Only the journal identifies the working storage.
func (s branchStorage) evictCheckpointStorage(ctx context.Context, clear func(BranchEvidence) error) error {
	proof, err := s.checkStorage(ctx)
	if err != nil {
		return err
	}
	_, err = s.coord.EvictDisposableWorkingMaterial(ctx, proof, func(manifest checkpoint.Manifest) error {
		return clear(BranchEvidence{Checkpoint: &manifest, Storage: proof})
	})
	return err
}

// RebuildWorkerWorkspaceFromCheckpoint recreates a branch tree at branchRoot and brings its state
// back from the worker's working storage or its last validated published checkpoint.
func (m *Manager) RebuildWorkerWorkspaceFromCheckpoint(ctx context.Context, branchRoot string, coord *recovery.Coordinator, choice WorkspaceStrategySelection, req recovery.RecoverRequest) (*recovery.RecoveryResult, SandboxLayout, error) {
	if coord == nil {
		return nil, SandboxLayout{}, fmt.Errorf("rebuild checkpoint branch: coordinator is required")
	}
	if err := RefuseMountedBranch(branchRoot); err != nil {
		return nil, SandboxLayout{}, err
	}
	var recRes *recovery.RecoveryResult
	req.Adapter = choice.Adapter
	if req.Adapter == nil {
		return nil, SandboxLayout{}, fmt.Errorf("rebuild checkpoint branch: adapter is required")
	}
	layout, err := m.rebuildWorkerWorkspace(ctx, branchRoot, req.Adapter.Facts().PreparationKind, coord, func(rCtx context.Context, layout SandboxLayout, root string) (rErr error) {
		if err := fillRecoveryTargets(&req.PrepareReq, layout, root); err != nil {
			return err
		}
		recRes, rErr = coord.RecoverWorkerView(rCtx, req)
		return rErr
	}, func(branchRoot string) error {
		m.recordBranchViews(branchRoot, choice, recRes.PreparedView)
		dir, err := openBranchMeta(m.placement.stateRoot, branchRoot)
		if err != nil {
			return err
		}
		defer func() { _ = dir.Close() }()
		complete := func(meta *JobMeta) {
			meta.markSnapshotCompleteWithClaim(choice, recRes.PreparedView, "", recRes.ParentCheckpointIDs, nil)
		}
		if recRes.CurrentCheckpointID == "" {
			meta, err := loadHeldMeta(dir)
			if err != nil {
				return err
			}
			complete(&meta)
			return writeHeldMeta(dir, meta, replaceRecord)
		}
		manifest, err := coord.CheckpointStore().LoadManifest(recRes.CurrentCheckpointID)
		if err != nil {
			return err
		}
		return recordBranchCheckpoint(dir, m.placement.stateRoot, coord.CheckpointStore(), manifest, complete)
	})
	return recRes, layout, err
}

// fillRecoveryTargets places each root in the branch, as the original claim did.
func fillRecoveryTargets(req *adapter.PrepareRequest, layout SandboxLayout, root string) error {
	grants := grantsForSources(layout.Roots)
	targets, err := branchTargetDirs(root, grants)
	if err != nil {
		return err
	}
	maps.Copy(targets, req.TargetRootDirs)
	req.BranchDir, req.TargetRootDirs = root, targets
	if len(req.Grants) == 0 {
		req.Grants = grants
	}
	return nil
}
