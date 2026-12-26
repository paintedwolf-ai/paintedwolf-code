package workspace

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/bloblifecycle"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/workerplacement"
)

// EvictJobTree removes a branch tree while keeping its .meta sibling, so the
// tree can be rebuilt from the job's baseline and overlay records. It refuses
// while any reader holds the branch. The meta is marked incomplete before the
// first byte is removed, so an interrupted eviction reads as an evicted tree.
func EvictJobTree(ctx context.Context, stateRoot, branchRoot string) error {
	branchRoot, err := cleanBranchRoot(branchRoot)
	if err != nil {
		return err
	}
	lifecycle := bloblifecycle.ForDevice(branchLifecycleDataDir(branchRoot))
	lifecycle.Lock()
	defer lifecycle.Unlock()
	project, err := openBranchProject(stateRoot, branchRoot, false)
	if err != nil {
		return err
	}
	defer func() { _ = project.Close() }()
	releaseUse, err := tryExclusiveBranchUse(project, branchRoot)
	if err != nil {
		return err
	}
	defer releaseUse()
	return removeEvictedTree(ctx, project, branchRoot)
}

// removeEvictedTree requires the caller's exclusive use lease.
func removeEvictedTree(ctx context.Context, project *os.Root, branchRoot string) error {
	jobID := filepath.Base(branchRoot)
	file, err := openBranchLock(project, jobID+provisionLockSuffix)
	if err != nil {
		return err
	}
	releaseProvision, err := waitForProvisionLock(ctx, project, file)
	if err != nil {
		return err
	}
	defer releaseProvision()
	if err := refuseMountedProject(project, jobID); err != nil {
		return fmt.Errorf("%w: %w", ErrBranchRetained, err)
	}
	meta, err := workerplacement.OpenDirectory(project, jobID+enginepaths.JobMetaDirSuffix)
	if err != nil {
		return err
	}
	defer func() { _ = meta.Close() }()
	if err := setSnapshotComplete(meta, false); err != nil {
		return fmt.Errorf("evict worker branch: %w", err)
	}
	if err := project.RemoveAll(jobID); err != nil {
		return fmt.Errorf("evict worker branch: %w", err)
	}
	// A rebuild materializes a fresh base, so the old one only holds space. Its bytes that mattered
	// are in the checkpoint: a capture stores the base of every file that changed.
	if err := meta.RemoveAll(filepath.Base(enginepaths.PristineTreeForBranchRoot(branchRoot))); err != nil {
		return fmt.Errorf("evict worker branch: %w", err)
	}
	if err := meta.Remove(filepath.Base(enginepaths.StatManifestForBranchRoot(branchRoot))); err != nil && !os.IsNotExist(err) {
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
	if err := BranchVolumeAvailable(m.stateRoot, branchRoot); err != nil {
		return SandboxLayout{}, err
	}
	releasePrep, err := AcquireBranchPreparation(ctx, jobIDForBranch(branchRoot))
	if err != nil {
		return SandboxLayout{}, err
	}
	defer releasePrep()
	lock, err := acquireWorkspaceProvisionLock(ctx, m.stateRoot, branchRoot)
	if err != nil {
		return SandboxLayout{}, err
	}
	defer lock.close()
	project := lock.project
	meta, err := readProjectMeta(project, filepath.Base(branchRoot))
	if err != nil {
		return SandboxLayout{}, fmt.Errorf("rebuild worker branch: %w", err)
	}
	layout, err := layoutFromJobMeta(meta)
	if err != nil {
		return SandboxLayout{}, err
	}
	jobID := jobIDForBranch(branchRoot)
	if meta.SnapshotComplete {
		if found, err := sandboxDirectory(project, jobID); err != nil {
			return SandboxLayout{}, err
		} else if found {
			return layout, validateBranchDirectories(branchRoot, layout)
		}
	}
	if err := m.refuseLiveBranchView(branchRoot, jobID); err != nil { //nolint:contextcheck // The shared private Git store opens once for the engine.
		return SandboxLayout{}, err
	}
	if err := removeJobSandboxTreeAndMeta(project, jobID); err != nil {
		return SandboxLayout{}, err
	}
	binding, err := m.createBranchSkeleton(ctx, project, branchRoot, layout, jobID)
	if err != nil {
		return SandboxLayout{}, err
	}
	if err := restore(ctx, layout, binding.Root); err != nil {
		_ = project.RemoveAll(binding.ID)
		return SandboxLayout{}, err
	}
	dir, err := workerplacement.OpenDirectory(project, binding.ID+enginepaths.JobMetaDirSuffix)
	if err != nil {
		return SandboxLayout{}, err
	}
	defer func() { _ = dir.Close() }()
	if err := setSnapshotComplete(dir, true); err != nil {
		return SandboxLayout{}, err
	}
	m.advanceIncarnation(binding.Root)
	TouchBranchUse(m.stateRoot, binding.Root)
	return layout, nil
}
