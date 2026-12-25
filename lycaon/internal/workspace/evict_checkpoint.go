package workspace

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/bloblifecycle"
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
	jobID := jobIDForBranch(branchRoot)
	held := func() error { return m.workMoved(ctx, jobID, nil) }
	coord, _, err := m.recoveryCoordinatorForJob(jobID) //nolint:contextcheck // The shared private Git store opens once for the engine, not for this call.
	if errors.Is(err, os.ErrNotExist) || coord == nil {
		if evictErr := EvictJobTree(ctx, branchRoot, held); evictErr != nil {
			return evictErr
		}
		m.advanceIncarnation(branchRoot)
		return nil
	}
	if err != nil {
		return fmt.Errorf("%w: %w", ErrBranchRetained, err)
	}
	hold, err := tryHoldBranch(ctx, branchRoot)
	if err != nil {
		return err
	}
	defer hold.Release()
	journal, err := coord.LoadWorkerJournal(jobID)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrBranchRetained, err)
	}
	idents, err := coord.ListMountIdentities(jobID)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrBranchRetained, err)
	}
	if len(idents) > 0 {
		return fmt.Errorf("%w: %d recorded views of %s have not settled", ErrBranchRetained, len(idents), jobID)
	}
	// A copied workspace's view still flushes to its storage when it is released,
	// so that storage goes last.
	storageAfterRelease, storageNow := "", journal.BackingDir
	if isMaterializedBranch(branchRoot) {
		storageAfterRelease, storageNow = journal.BackingDir, ""
	}
	if _, err := EvictVerifiedCheckpointBranch(ctx, hold, coord, jobID, journal.ViewID, storageNow, held); err != nil {
		if errors.Is(err, recovery.ErrEvictUnsealedWorkRefused) {
			return fmt.Errorf("%w: %w", ErrBranchRetained, err)
		}
		return err
	}
	if err := m.settleEvictedMaterializedView(ctx, branchRoot); err != nil {
		return err
	}
	if storageAfterRelease != "" {
		if err := removeEvictedStorage(storageAfterRelease); err != nil {
			return err
		}
	}
	m.advanceIncarnation(branchRoot)
	return nil
}

// EvictVerifiedCheckpointBranch evicts a held worker branch tree and disposable working material only
// when a complete, verified checkpoint in coord can rebuild it. held, if set, hears so before anything is
// removed, and its error keeps everything.
func EvictVerifiedCheckpointBranch(ctx context.Context, hold *BranchHold, coord *recovery.Coordinator, workerID, viewID, backingDir string, held func() error) (*recovery.EvictionReport, error) {
	if coord == nil {
		return nil, fmt.Errorf("evict checkpoint branch: coordinator is required")
	}
	branchRoot := hold.Root()
	lifecycle := bloblifecycle.ForDevice(branchLifecycleDataDir(branchRoot))
	lifecycle.Lock()
	defer lifecycle.Unlock()
	if err := RefuseMountedBranch(branchRoot); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrBranchRetained, err)
	}
	consent, err := refuseUnheldWork(ctx, hold)
	if err != nil {
		return nil, err
	}
	rep, err := coord.EvictDisposableWorkingMaterial(ctx, workerID, viewID, backingDir, held)
	if err != nil {
		return nil, err
	}
	return rep, removeEvictedTree(consent)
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
