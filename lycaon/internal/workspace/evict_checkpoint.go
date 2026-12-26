package workspace

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/projectroot"
)

func branchLifecycleDataDir(branchRoot string) string {
	clean := filepath.Clean(branchRoot)
	for cur := clean; ; {
		parent := filepath.Dir(cur)
		if parent == cur {
			return clean
		}
		if filepath.Base(cur) == enginepaths.WorkerBranchesDirName {
			return parent
		}
		cur = parent
	}
}

// ErrBranchRetained reports a branch that holds the only copy of a result or has unsettled
// runtime. Retention steps aside; it is not a sweep failure.
var ErrBranchRetained = errors.New("worker branch is retained")

// EvictWorkerBranch is the retention path. A worker with a recovery journal evicts only from a
// complete verified checkpoint. Without a journal, check the saved result and project files.
func (m *Manager) EvictWorkerBranch(ctx context.Context, branchRoot string, saved *SavedBranch) error {
	if err := m.checkFolder(ctx, branchRoot); err != nil {
		return fmt.Errorf("%w: %w", ErrBranchRetained, err)
	}
	jobID := jobIDForBranch(branchRoot)
	coord, _, err := m.recoveryCoordinatorForJob(jobID) //nolint:contextcheck // The shared private Git store opens once for the engine, not for this call.
	if errors.Is(err, errNoWorkerJournal) {
		evictErr := EvictJobTree(ctx, branchRoot, saved)
		if evictErr != nil {
			return fmt.Errorf("%w: %w", ErrBranchRetained, evictErr)
		}
		m.advanceIncarnation(branchRoot)
		return nil
	}
	if err != nil {
		return fmt.Errorf("%w: %w", ErrBranchRetained, err)
	}
	if err := evictTree(ctx, branchRoot, func(clear func(BranchEvidence) error) error {
		if err := storageForBranch(m.branchRoot, branchRoot, coord).evictCheckpointStorage(ctx, clear); err != nil {
			return err
		}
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

// RebuildWorkerWorkspaceFromCheckpoint recreates an evicted branch tree at branchRoot and
// reconstructs its state from the worker's last validated published checkpoint.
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
	}, func(_ string) error {
		m.recordBranchViews(branchRoot, choice, recRes.PreparedView)
		// A resumed mount keeps its own record and did not replay a checkpoint.
		if recRes.RestoredCheckpointID != "" {
			if err := recordBranchCheckpoint(branchRoot, coord.CheckpointStore(), recRes.RestoredCheckpointID); err != nil {
				return err
			}
		}
		return markSnapshotCompleteWithClaim(branchRoot, choice, recRes.PreparedView, "", recRes.ParentCheckpointIDs, nil)
	})
	return recRes, layout, err
}

// fillRecoveryTargets maps each root to its place in the branch, as the original claim did.
func fillRecoveryTargets(req *adapter.PrepareRequest, layout SandboxLayout, root string) error {
	if req.TargetRootDirs == nil {
		req.TargetRootDirs = make(map[string]string, len(layout.Roots))
	}
	for _, r := range layout.Roots {
		if req.TargetRootDirs[r.ID] != "" {
			continue
		}
		if len(layout.Roots) == 1 {
			req.TargetRootDirs[r.ID] = root
			continue
		}
		dir, err := projectroot.BranchDirForID(r.ID)
		if err != nil {
			return err
		}
		req.TargetRootDirs[r.ID] = filepath.Join(root, dir)
	}
	if len(req.Grants) == 0 {
		for _, r := range layout.Roots {
			label := r.Label
			if label == "" {
				label = r.ID
			}
			req.Grants = append(req.Grants, adapter.RootGrant{RootID: r.ID, Label: label, SourcePath: r.Path, IsPrimary: r.IsPrimary})
		}
	}
	return nil
}
