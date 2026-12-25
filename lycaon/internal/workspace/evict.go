package workspace

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/bloblifecycle"
	"github.com/lycaon/lycaon/internal/enginepaths"
)

// EvictJobTree removes a branch tree while keeping its .meta sibling, so the
// tree can be rebuilt from the job's baseline and overlay records. It refuses
// while any reader holds the branch or the tree holds work its checkpoint does
// not. The meta is marked incomplete before the first byte is removed, so an
// interrupted eviction reads as an evicted tree. held, if set, hears before that that nothing in the tree
// is held by it alone, and its error keeps the tree.
func EvictJobTree(ctx context.Context, branchRoot string, held func() error) error {
	hold, err := tryHoldBranch(ctx, branchRoot)
	if err != nil {
		return err
	}
	defer hold.Release()
	lifecycle := bloblifecycle.ForDevice(branchLifecycleDataDir(hold.Root()))
	lifecycle.Lock()
	defer lifecycle.Unlock()
	consent, err := refuseUnheldWork(ctx, hold)
	if err != nil {
		return err
	}
	if held != nil {
		if err := held(); err != nil {
			return err
		}
	}
	return removeEvictedTree(consent)
}

func removeEvictedTree(consent RemovalConsent) error {
	branchRoot, err := consent.place()
	if err != nil {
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
	if err := consent.removeTree(); err != nil {
		return fmt.Errorf("evict worker branch: %w", err)
	}
	// A rebuild materializes a fresh base, so the old one only holds space. Its bytes that mattered
	// are in the checkpoint: a capture stores the base of every file that changed.
	if err := removeRecordPart(branchRoot, filepath.Base(enginepaths.PristineTreeForBranchRoot(branchRoot))); err != nil {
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
	hold, err := holdForPreparation(ctx, branchRoot)
	if err != nil {
		return SandboxLayout{}, err
	}
	defer hold.Release()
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
	binding, consent, err := m.createBranchSkeleton(ctx, hold, layout)
	if err != nil {
		return SandboxLayout{}, err
	}
	if err := restore(ctx, layout, binding.Root); err != nil {
		return SandboxLayout{}, errors.Join(err, consent.removeTree())
	}
	if err := markSnapshotComplete(enginepaths.MetaDirForBranchRoot(binding.Root)); err != nil {
		return SandboxLayout{}, err
	}
	m.advanceIncarnation(binding.Root)
	TouchBranchUse(binding.Root)
	return layout, nil
}
