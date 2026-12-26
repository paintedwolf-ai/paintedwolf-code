package workspace

import (
	"context"
	"errors"
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/claim"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/workerplacement"
)

func validBranchName(id string) bool {
	return id != "." && filepath.IsLocal(id) && filepath.Base(id) == id && !enginepaths.IsJobMetaDirName(id)
}

func requireAbsentTree(root string) error {
	for _, path := range []string{root, enginepaths.MetaDirForBranchRoot(root)} {
		if _, err := os.Lstat(path); err == nil {
			return ErrBranchInUse
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

func (m *Manager) occupiedBranch(logicalRoot string) (string, error) {
	key, id := branchIdentity(logicalRoot)
	physical, placed, err := workerplacement.PhysicalBranchRoot(m.stateRoot, key, id)
	if err != nil {
		return "", err
	}
	if placed {
		return physical, branchVolumeAvailable(physical)
	}
	if err := requireAbsentTree(logicalRoot); !errors.Is(err, ErrBranchInUse) {
		return "", err
	}
	return logicalRoot, nil
}

func (m *Manager) requireVacantBranch(logicalRoot string) error {
	root, err := m.occupiedBranch(logicalRoot)
	if err != nil || root == "" {
		return err
	}
	services, err := m.layered()
	if err != nil {
		return err
	}
	if services.coordinator.SettlementUnresolved(jobIDForBranch(root)) {
		return claim.ErrSettlementUnresolved
	}
	return ErrBranchInUse
}

// DiscardUnboundBranch runs under the job's claim lock. A job without a lane
// needs its own ID for the view, private Git and runtime recovery.
func (m *Manager) DiscardUnboundBranch(ctx context.Context, roots []projectroot.RootRef, activeID, jobID string, confirm func(context.Context) error) error {
	if !validBranchName(jobID) {
		return ErrBranchInUse
	}
	layout, sources, keyPath, err := branchInputs(ctx, roots, activeID)
	if err != nil {
		return err
	}
	release, err := acquireBranchReconcile(ctx, jobID)
	if err != nil {
		return err
	}
	defer release()
	root, err := m.occupiedBranch(m.jobRoot(keyPath, jobID))
	if err != nil || root == "" {
		return err
	}
	if err := workerplacement.AssertOutsideRoots(root, placementRoots(layout.Roots, sources.Roots)); err != nil {
		return err
	}
	unlock, err := tryExclusiveBranchUse(root)
	if err != nil {
		return err
	}
	defer unlock()
	provision, err := tryWorkspaceProvisionLock(root)
	if err != nil {
		return err
	}
	defer provision()
	meta, err := LoadJobMeta(enginepaths.MetaDirForBranchRoot(root))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if meta.LastPublishedCheckpointID != "" {
		return ErrBranchRetained
	}
	if err := confirm(ctx); err != nil {
		return err
	}
	if err := m.SettleBranchRuntime(ctx, jobID, root); err != nil {
		return err
	}
	return m.DestroyWorkerWorkspace(ctx, &Binding{ID: jobID, Root: root})
}
