package workspace

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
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
// complete verified checkpoint; any other tree evicts on its sealed overlay record.
func (m *Manager) EvictWorkerBranch(ctx context.Context, branchRoot string) error {
	workerID := string(enginepaths.BranchNameOf(branchRoot))
	coord, journal, err := m.recoveryCoordinatorForBranch(branchRoot) //nolint:contextcheck // The shared private Git store opens once for the engine, not for this call.
	if errors.Is(err, os.ErrNotExist) || coord == nil {
		if evictErr := EvictJobTree(ctx, branchRoot); evictErr != nil {
			return evictErr
		}
		m.advanceIncarnation(branchRoot)
		return nil
	}
	if err != nil {
		return fmt.Errorf("%w: %w", ErrBranchRetained, err)
	}
	idents, err := coord.ListMountIdentities(workerID)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrBranchRetained, err)
	}
	if len(idents) > 0 {
		return fmt.Errorf("%w: %d recorded views of %s have not settled", ErrBranchRetained, len(idents), workerID)
	}
	if _, err := EvictVerifiedCheckpointBranch(ctx, branchRoot, coord, journal.ViewID, journal.BackingDir); err != nil {
		if errors.Is(err, recovery.ErrEvictUnsealedWorkRefused) {
			return fmt.Errorf("%w: %w", ErrBranchRetained, err)
		}
		return err
	}
	if err := m.settleEvictedMaterializedView(ctx, branchRoot); err != nil {
		return err
	}
	m.advanceIncarnation(branchRoot)
	return nil
}

// EvictVerifiedCheckpointBranch evicts a worker branch tree and disposable working material only
// when no reader holds the branch and a complete, verified checkpoint in coord can rebuild it.
// The lease is taken first, so a refusal leaves a reader's working material untouched.
func EvictVerifiedCheckpointBranch(ctx context.Context, branchRoot string, coord *recovery.Coordinator, viewID, backingDir string) (*recovery.EvictionReport, error) {
	if coord == nil {
		return nil, fmt.Errorf("evict checkpoint branch: coordinator is required")
	}
	branchRoot, err := cleanBranchRoot(branchRoot)
	if err != nil {
		return nil, err
	}
	var report *recovery.EvictionReport
	err = evictUnusedBranch(ctx, branchRoot, func() (err error) {
		if report, err = coord.EvictDisposableWorkingMaterial(ctx, string(enginepaths.BranchNameOf(branchRoot)), viewID, backingDir); err != nil {
			return err
		}
		return removeEvictedTree(ctx, branchRoot)
	})
	return report, err
}

// RebuildWorkerWorkspaceFromCheckpoint recreates an evicted branch tree at branchRoot and
// reconstructs its state from the worker's last validated published checkpoint.
func (m *Manager) RebuildWorkerWorkspaceFromCheckpoint(ctx context.Context, branchRoot string, coord *recovery.Coordinator, req recovery.RecoverRequest) (*recovery.RecoveryResult, SandboxLayout, error) {
	if coord == nil {
		return nil, SandboxLayout{}, fmt.Errorf("rebuild checkpoint branch: coordinator is required")
	}
	if err := RefuseMountedBranch(branchRoot); err != nil {
		return nil, SandboxLayout{}, err
	}
	var recRes *recovery.RecoveryResult
	layout, err := m.RebuildWorkerWorkspace(ctx, branchRoot, func(rCtx context.Context, layout SandboxLayout, root string) (rErr error) {
		if err := fillRecoveryTargets(&req.PrepareReq, layout, root); err != nil {
			return err
		}
		recRes, rErr = coord.RecoverWorkerView(rCtx, req)
		return rErr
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
