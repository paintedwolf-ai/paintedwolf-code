package workspace

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/lycaon/lycaon/internal/bloblifecycle"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
)

// SavedBranch identifies the durable records available for rebuilding an earlier branch.
type SavedBranch struct {
	Baseline, Overlay string
}

// EvictJobTree removes a branch tree while keeping its .meta sibling, so the
// tree can be rebuilt from the job's baseline and overlay records. It refuses
// while any reader holds the branch. The meta is marked incomplete before the
// first byte is removed, so an interrupted eviction reads as an evicted tree.
func EvictJobTree(ctx context.Context, branchRoot string, saved *SavedBranch) error {
	return evictTree(ctx, branchRoot, func(check func(BranchEvidence) error) error {
		var evidence BranchEvidence
		if saved != nil {
			evidence.Baseline, evidence.Overlay = saved.Baseline, saved.Overlay
		}
		return check(evidence)
	})
}

func evictTree(ctx context.Context, branchRoot string, prepare func(func(BranchEvidence) error) error) error {
	branchRoot, err := cleanBranchRoot(branchRoot)
	if err != nil {
		return err
	}
	lifecycle := bloblifecycle.ForDevice(branchLifecycleDataDir(branchRoot))
	lifecycle.Lock()
	defer lifecycle.Unlock()
	return WithExclusiveBranch(branchRoot, func() error {
		release, err := acquireWorkspaceProvisionLock(ctx, branchRoot)
		if err != nil {
			return err
		}
		defer release()
		return prepare(func(evidence BranchEvidence) error {
			if _, err := os.Lstat(branchRoot); errors.Is(err, os.ErrNotExist) {
				meta, err := LoadJobMeta(enginepaths.MetaDirForBranchRoot(branchRoot))
				if err != nil {
					return err
				}
				if meta.Release == nil {
					return ErrBranchRetained
				}
				return removeEvictedTree(verifiedTree{root: branchRoot, identity: meta.Release.Identity}, evidence.Storage)
			} else if err != nil {
				return err
			}
			changes, err := InspectBranch(ctx, branchRoot, ReleaseSavedBranch, evidence)
			if err != nil {
				return err
			}
			if changes.verified.root == "" {
				return ErrBranchRetained
			}
			return removeEvictedTree(changes.verified, evidence.Storage)
		})
	})
}

// WithExclusiveBranch keeps new readers out from the proof through removal.
func WithExclusiveBranch(branchRoot string, fn func() error) error {
	releaseUse, err := tryExclusiveBranchUse(branchRoot)
	if err != nil {
		return err
	}
	defer releaseUse()
	return fn()
}

// removeEvictedTree requires the caller's exclusive use lease.
func removeEvictedTree(proof verifiedTree, storage *recovery.WorkingProof) error {
	branchRoot := proof.root
	if branchRoot == "" {
		return ErrBranchRetained
	}
	if err := RefuseMountedBranch(branchRoot); err != nil {
		return fmt.Errorf("%w: %w", ErrBranchRetained, err)
	}
	metaDir := enginepaths.MetaDirForBranchRoot(branchRoot)
	meta, err := LoadJobMeta(metaDir)
	if err != nil {
		return fmt.Errorf("evict worker branch: %w", err)
	}
	if meta.Release == nil || meta.Release.Identity != proof.identity {
		return ErrBranchRetained
	}
	if meta.folderState().finished() {
		meta.markSettled()
		if err := WriteJobMeta(metaDir, meta); err != nil {
			return err
		}
	}
	if _, err := os.Lstat(branchRoot); errors.Is(err, os.ErrNotExist) {
		if err := finishTreeRemoval(branchRoot, storage); err != nil {
			return err
		}
	} else if err != nil {
		return err
	} else if err := removeVerifiedTree(proof, storage); err != nil {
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
	meta.Release.Evicted = true
	return WriteJobMeta(metaDir, meta)
}

// RebuildWorkerWorkspace materializes a saved overlay without a serving adapter.
func (m *Manager) RebuildWorkerWorkspace(ctx context.Context, branchRoot string, restore func(ctx context.Context, layout SandboxLayout, branchRoot string) error) (SandboxLayout, error) {
	return m.rebuildWorkerWorkspace(ctx, branchRoot, adapter.PreparationMaterialized, nil, restore, func(branchRoot string) error {
		return updateJobMeta(enginepaths.MetaDirForBranchRoot(branchRoot), (*JobMeta).finishSnapshot)
	})
}

func (m *Manager) rebuildWorkerWorkspace(ctx context.Context, branchRoot string, kind adapter.PreparationKind, coord *recovery.Coordinator, restore func(context.Context, SandboxLayout, string) error, finish func(string) error) (SandboxLayout, error) {
	branchRoot, err := cleanBranchRoot(branchRoot)
	if err != nil {
		return SandboxLayout{}, err
	}
	releasePrep, err := AcquireBranchPreparation(ctx, jobIDForBranch(branchRoot))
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
	var parents recovery.StackedParents
	if coord != nil {
		parents, err = meta.checkedParents(ctx, branchRoot, coord)
		if err != nil {
			return SandboxLayout{}, err
		}
	}
	if meta.Release != nil && coord != nil {
		if _, err := os.Lstat(branchRoot); errors.Is(err, os.ErrNotExist) {
			if err := storageForBranch(m.branchRoot, branchRoot, coord).evictCheckpointStorage(ctx, func(evidence BranchEvidence) error {
				return removeEvictedTree(verifiedTree{root: branchRoot, identity: meta.Release.Identity}, evidence.Storage)
			}); err != nil {
				return SandboxLayout{}, err
			}
			meta, err = LoadJobMeta(enginepaths.MetaDirForBranchRoot(branchRoot))
			if err != nil {
				return SandboxLayout{}, err
			}
		} else if err != nil {
			return SandboxLayout{}, err
		}
	}
	var binding *Binding
	if disconnectedMount(meta) {
		// The previous view can resume only while its working log and files
		// are intact. Reuse its empty mount targets without replacing metadata.
		if err := m.checkFolder(ctx, branchRoot); err != nil {
			return SandboxLayout{}, err
		}
		if err := verifyMountTargets(branchRoot, meta); err != nil {
			return SandboxLayout{}, err
		}
		binding = &Binding{ID: jobIDForBranch(branchRoot), Root: branchRoot}
	} else {
		// A failed reconstruction must leave the same parent chain for
		// the next preparation, even if it selects another adapter.
		next := jobMetaFromLayout(layout)
		next.ParentCheckpointIDs = parents.CheckpointIDs
		binding, err = m.createBranchSkeleton(ctx, branchRoot, next, jobIDForBranch(branchRoot))
		if err != nil {
			return SandboxLayout{}, err
		}
	}
	if err := restore(ctx, layout, binding.Root); err != nil {
		if kind != adapter.PreparationMaterialized || binding.preparing == "" {
			return SandboxLayout{}, err
		}
		return SandboxLayout{}, errors.Join(err, binding.discardFailedCopy(context.WithoutCancel(ctx)))
	}
	if err := finish(binding.Root); err != nil {
		if kind != adapter.PreparationMaterialized || binding.preparing == "" {
			return SandboxLayout{}, err
		}
		cleanup := context.WithoutCancel(ctx)
		if _, releaseErr := m.releaseBranchViews(cleanup, binding.Root); releaseErr != nil {
			return SandboxLayout{}, errors.Join(err, releaseErr)
		}
		return SandboxLayout{}, errors.Join(err, binding.discardFailedCopy(cleanup))
	}
	m.advanceIncarnation(binding.Root)
	TouchBranchUse(binding.Root)
	return layout, nil
}

// The provision lock is still held. A failed copy never served a view.
// The adapter may already have removed the target, but never its record.
func (b *Binding) discardFailedCopy(ctx context.Context) error {
	dir := enginepaths.MetaDirForBranchRoot(b.Root)
	meta, err := LoadJobMeta(dir)
	if err != nil {
		return err
	}
	if b.preparing == "" || meta.Preparing != b.preparing || meta.folderState() != folderUnfinished {
		return ErrBranchRetained
	}
	current, err := fspath.EntryIdentity(b.Root)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err == nil && current != b.preparing {
		return ErrBranchRetained
	}
	meta.markSettled()
	if err := WriteJobMeta(dir, meta); err != nil {
		return err
	}
	return removeReleasedTree(ctx, b.Root, nil, nil)
}
