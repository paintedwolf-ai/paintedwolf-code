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
)

func disconnectedMount(meta JobMeta) bool {
	return meta.folderState() == folderSettled && meta.PreparationKind == adapter.PreparationMounted
}

func (m *Manager) proveBranchStorage(ctx context.Context, jobID, root string) (*recovery.WorkingProof, error) {
	if m.branchRoot == "" {
		return nil, nil
	}
	services, err := m.layered() //nolint:contextcheck // The coordinator is shared across jobs.
	if err != nil {
		return nil, err
	}
	proof, err := services.recovery.ProveWorkerRelease(ctx, jobID)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrBranchRetained, err)
	}
	meta, err := LoadJobMeta(enginepaths.MetaDirForBranchRoot(root))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if disconnectedMount(meta) {
		if err := verifyMountStorage(root, meta, proof); err != nil {
			return nil, err
		}
	}
	return proof, nil
}

func verifyMountStorage(root string, meta JobMeta, proof *recovery.WorkingProof) error {
	backing := filepath.Join(enginepaths.MetaDirForBranchRoot(root), enginepaths.WorkerBacking.Name())
	if !proof.CoversMount(meta.ViewID, meta.LastPublishedCheckpointID, backing) {
		return fmt.Errorf("%w: no matching working storage for %s", ErrBranchRetained, root)
	}
	layout, err := layoutFromJobMeta(meta)
	if err != nil {
		return err
	}
	targets, err := branchTargetDirs(root, grantsForSources(layout.Roots))
	if err != nil {
		return err
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return err
	}
	if len(targets) == 1 && len(entries) == 0 {
		return nil
	}
	if len(targets) < 2 || len(entries) != len(targets) {
		return fmt.Errorf("%w: unexpected entries at mount point %s", ErrBranchRetained, root)
	}
	for _, path := range targets {
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return ErrBranchRetained
		}
		children, err := os.ReadDir(path)
		if err != nil {
			return err
		}
		if len(children) != 0 {
			return fmt.Errorf("%w: unexpected entries at mount point %s", ErrBranchRetained, path)
		}
	}
	return nil
}
