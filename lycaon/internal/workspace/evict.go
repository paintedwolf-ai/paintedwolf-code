package workspace

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/lycaon/lycaon/internal/bloblifecycle"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
)

// EvictJobTree removes a branch tree while keeping its .meta sibling, so the
// tree can be rebuilt from the job's baseline and overlay records. It refuses
// while any reader holds the branch. The meta is marked incomplete before the
// first byte is removed, so an interrupted eviction reads as an evicted tree.
func EvictJobTree(ctx context.Context, branchRoot string) error {
	branchRoot, err := cleanBranchRoot(branchRoot)
	if err != nil {
		return err
	}
	lifecycle := bloblifecycle.ForDevice(branchLifecycleDataDir(branchRoot))
	lifecycle.Lock()
	defer lifecycle.Unlock()
	releaseUse, err := tryExclusiveBranchUse(branchRoot)
	if err != nil {
		return err
	}
	defer releaseUse()
	return removeEvictedTree(ctx, branchRoot)
}

// removeEvictedTree requires the caller's exclusive use lease.
func removeEvictedTree(ctx context.Context, branchRoot string) error {
	releaseProvision, err := acquireWorkspaceProvisionLock(ctx, branchRoot)
	if err != nil {
		return err
	}
	defer releaseProvision()
	if err := RefuseMountedBranch(branchRoot); err != nil {
		return fmt.Errorf("%w: %w", ErrBranchRetained, err)
	}
	metaDir := enginepaths.MetaDirForBranchRoot(branchRoot)
	meta, err := LoadJobMeta(metaDir)
	if err != nil {
		return fmt.Errorf("evict worker branch: %w", err)
	}
	if meta.SnapshotComplete {
		meta.SnapshotComplete = false
		if err := WriteJobMeta(metaDir, meta); err != nil {
			return err
		}
	}
	if err := os.RemoveAll(branchRoot); err != nil {
		return fmt.Errorf("evict worker branch: %w", err)
	}
	// A rebuild materializes a fresh base, so the old one only holds space. Its bytes that mattered
	// are in the checkpoint: a capture stores the base of every file that changed.
	if err := os.RemoveAll(enginepaths.PristineTreeForBranchRoot(branchRoot)); err != nil {
		return fmt.Errorf("evict worker branch: %w", err)
	}
	if err := os.Remove(enginepaths.StatManifestForBranchRoot(branchRoot)); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("evict worker branch: %w", err)
	}
	return nil
}

// RebuildWorkerWorkspace recreates an evicted branch tree at its recorded path.
// restore fills the fresh skeleton from the job's records; the layout is the
// one captured at claim time. A tree that is already complete is left alone.
func (m *Manager) RebuildWorkerWorkspace(ctx context.Context, branchRoot string, restore func(ctx context.Context, layout SandboxLayout, branchRoot string) error) (SandboxLayout, error) {
	branchRoot, err := cleanBranchRoot(branchRoot)
	if err != nil {
		return SandboxLayout{}, err
	}
	releasePrep, err := AcquireBranchPreparation(ctx, BranchName(branchRoot))
	if err != nil {
		return SandboxLayout{}, err
	}
	defer releasePrep()
	release, err := acquireWorkspaceProvisionLock(ctx, branchRoot)
	if err != nil {
		return SandboxLayout{}, err
	}
	defer release()
	if layout, err := LoadBranchLayout(branchRoot); err == nil {
		return layout, nil
	}
	meta, err := LoadJobMeta(enginepaths.MetaDirForBranchRoot(branchRoot))
	if err != nil {
		return SandboxLayout{}, fmt.Errorf("rebuild worker branch: %w", err)
	}
	layout, err := layoutFromJobMeta(meta)
	if err != nil {
		return SandboxLayout{}, err
	}
	var unread []string
	if meta.PreparationKind == adapter.PreparationMounted {
		unread = []string{backingDirName}
	}
	binding, err := m.createBranchSkeleton(ctx, branchRoot, layout, BranchName(branchRoot), unread...)
	if err != nil {
		return SandboxLayout{}, err
	}
	if err := restore(ctx, layout, binding.Root); err != nil {
		_ = os.RemoveAll(binding.Root)
		// The next attempt needs to know what this one was rebuilding.
		meta.SnapshotComplete = false
		return SandboxLayout{}, errors.Join(err, WriteJobMeta(enginepaths.MetaDirForBranchRoot(branchRoot), meta))
	}
	if err := markSnapshotComplete(enginepaths.MetaDirForBranchRoot(binding.Root)); err != nil {
		return SandboxLayout{}, err
	}
	m.advanceIncarnation(binding.Root)
	TouchBranchUse(binding.Root)
	return layout, nil
}
