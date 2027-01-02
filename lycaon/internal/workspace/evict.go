package workspace

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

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
func EvictJobTree(ctx context.Context, stateRoot, branchRoot string, saved *SavedBranch) error {
	return evictTree(ctx, stateRoot, branchRoot, func(check func(BranchEvidence) error) error {
		var evidence BranchEvidence
		if saved != nil {
			evidence.Baseline, evidence.Overlay = saved.Baseline, saved.Overlay
		}
		return check(evidence)
	})
}

func evictTree(ctx context.Context, stateRoot, branchRoot string, prepare func(func(BranchEvidence) error) error) error {
	branchRoot, err := cleanBranchRoot(branchRoot)
	if err != nil {
		return err
	}
	return withExclusiveProject(stateRoot, branchRoot, func(project *os.Root) error {
		held, leave, err := tryHoldFolder(branchRoot, soleUse)
		if err != nil {
			return err
		}
		defer leave()
		// Its programs are ended before anyone else has to wait for the folder.
		if err := endBranchWriters(ctx, branchRoot); err != nil {
			return fmt.Errorf("%w: %w", ErrBranchRetained, err)
		}
		file, err := openBranchLock(project, BranchName(branchRoot)+provisionLockSuffix)
		if err != nil {
			return err
		}
		release, err := waitForProvisionLock(ctx, project, file)
		if err != nil {
			return err
		}
		defer release()
		return prepare(func(evidence BranchEvidence) error {
			if _, err := os.Lstat(branchRoot); errors.Is(err, os.ErrNotExist) {
				meta, err := readProjectMeta(project, BranchName(branchRoot))
				if err != nil {
					return err
				}
				if meta.Release == nil {
					return ErrBranchRetained
				}
				return removeVerifiedTree(stateRoot, project, verifiedTree{root: branchRoot, identity: meta.Release.Identity}, evidence.Storage, true)
			} else if err != nil {
				return err
			}
			evidence.StateRoot = stateRoot
			changes, err := InspectHeldBranch(ctx, held, ReleaseSavedBranch, evidence)
			if err != nil {
				return err
			}
			if changes.verified.root == "" {
				return ErrBranchRetained
			}
			return removeVerifiedTree(stateRoot, project, changes.verified, evidence.Storage, true)
		})
	})
}

// WithExclusiveBranch keeps new readers out from the proof through removal.
func WithExclusiveBranch(stateRoot, branchRoot string, fn func() error) error {
	return withExclusiveProject(stateRoot, branchRoot, func(*os.Root) error { return fn() })
}

func withExclusiveProject(stateRoot, branchRoot string, fn func(*os.Root) error) error {
	project, err := openBranchProject(stateRoot, branchRoot, false)
	if err != nil {
		return err
	}
	defer func() { _ = project.Close() }()
	locks, err := tryExclusiveBranchUse(project, branchRoot)
	if err != nil {
		return err
	}
	defer locks.close()
	return fn(project)
}

// RebuildWorkerWorkspace materializes a saved overlay without a serving adapter.
func (m *Manager) RebuildWorkerWorkspace(ctx context.Context, branchRoot string, restore func(ctx context.Context, layout SandboxLayout, branchRoot string) error) (SandboxLayout, error) {
	release, present, err := m.holdRebuild(ctx, branchRoot)
	if err != nil {
		return SandboxLayout{}, err
	}
	defer release()
	if present {
		return LoadBranchLayout(branchRoot)
	}
	return m.rebuildWorkerWorkspace(ctx, branchRoot, adapter.PreparationMaterialized, nil, restore, func(branchRoot string) error {
		project, err := openBranchProject(m.placement.stateRoot, branchRoot, false)
		if err != nil {
			return err
		}
		defer func() { _ = project.Close() }()
		return updateProjectMeta(project, BranchName(branchRoot), (*JobMeta).finishSnapshot)
	})
}

func (m *Manager) rebuildWorkerWorkspace(ctx context.Context, branchRoot string, kind adapter.PreparationKind, coord *recovery.Coordinator, restore func(context.Context, SandboxLayout, string) error, finish func(string) error) (SandboxLayout, error) {
	branchRoot, err := cleanBranchRoot(branchRoot)
	if err != nil {
		return SandboxLayout{}, err
	}
	if err := BranchVolumeAvailable(m.placement.stateRoot, branchRoot); err != nil {
		return SandboxLayout{}, err
	}
	releasePrep, err := AcquireBranchPreparation(ctx, BranchName(branchRoot))
	if err != nil {
		return SandboxLayout{}, err
	}
	defer releasePrep()
	lock, err := acquireWorkspaceProvisionLock(ctx, m.placement.stateRoot, branchRoot)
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
	var parents recovery.StackedParents
	if coord != nil {
		parents, err = meta.checkedParents(ctx, branchRoot, coord)
		if err != nil {
			return SandboxLayout{}, err
		}
	}
	if meta.Release != nil && coord != nil {
		if _, err := os.Lstat(branchRoot); errors.Is(err, os.ErrNotExist) {
			if err := storageForBranch(m.placement.branchRoot, branchRoot, coord).evictCheckpointStorage(ctx, func(evidence BranchEvidence) error {
				return removeVerifiedTree(m.placement.stateRoot, project, verifiedTree{root: branchRoot, identity: meta.Release.Identity}, evidence.Storage, true)
			}); err != nil {
				return SandboxLayout{}, err
			}
			meta, err = readProjectMeta(project, BranchName(branchRoot))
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
		if err := m.CheckFolder(ctx, branchRoot); err != nil {
			return SandboxLayout{}, err
		}
		if err := verifyMountTargets(branchRoot, meta); err != nil {
			return SandboxLayout{}, err
		}
		binding = &Binding{ID: BranchName(branchRoot), Root: branchRoot}
	} else {
		// A failed reconstruction must leave the same parent chain for
		// the next preparation, even if it selects another adapter.
		next := jobMetaFromLayout(layout)
		next.ParentCheckpointIDs = parents.CheckpointIDs
		binding, err = m.createBranchSkeleton(ctx, project, branchRoot, next, rebuildWorker)
		if err != nil {
			return SandboxLayout{}, err
		}
	}
	if err := restore(ctx, layout, binding.Root); err != nil {
		if kind != adapter.PreparationMaterialized || binding.preparing == "" {
			return SandboxLayout{}, err
		}
		return SandboxLayout{}, errors.Join(err, binding.discardFailedCopy(context.WithoutCancel(ctx), m.placement.stateRoot, project))
	}
	if err := finish(binding.Root); err != nil {
		if kind != adapter.PreparationMaterialized || binding.preparing == "" {
			return SandboxLayout{}, err
		}
		cleanup := context.WithoutCancel(ctx)
		var losses releaseLosses
		_, releaseErr := m.views.release(cleanup, binding.Root, m.services, &losses)
		if releaseErr == nil {
			releaseErr = binding.discardFailedCopy(cleanup, m.placement.stateRoot, project)
		}
		losses.finish(&releaseErr)
		return SandboxLayout{}, errors.Join(err, releaseErr)
	}
	m.advanceIncarnation(binding.Root)
	TouchBranchUse(m.placement.stateRoot, binding.Root)
	return layout, nil
}

// A failed sync can leave the replacement visible. Settle it just as
// for a failed copy so a live retry can use the saved parent chain.
func (b *Binding) withdrawReplacement(ctx context.Context, project, dir *os.Root) error {
	if err := checkProject(dir); err != nil {
		return err
	}
	meta, err := loadHeldMeta(dir)
	if err != nil {
		return err
	}
	if meta.Preparing == b.preparing && meta.folderState() == folderUnfinished {
		return b.discardFailedCopy(ctx, b.StateRoot, project)
	}
	return removeEmptySkeleton(b.StateRoot, project, verifiedTree{root: b.Root, identity: b.preparing}, nil, nil)
}

// The provision lock is still held. A failed copy never served a view.
// The adapter may already have removed the target, but never its record.
func (b *Binding) discardFailedCopy(ctx context.Context, stateRoot string, project *os.Root) error {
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
	return removeReleasedTree(ctx, stateRoot, project, b.Root, nil, nil, false)
}
