package workspace

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/workerplacement"
)

// A disk entry must already be an exact job ID. Trimming it here or
// accepting another reserved suffix could settle a different worker.
func validBranchName(id string) bool {
	return id != "." && filepath.IsLocal(id) && filepath.Base(id) == id && id == strings.TrimSpace(id) &&
		!enginepaths.IsJobMetaDirName(id) && !strings.HasSuffix(id, branchUseLockSuffix) && !strings.HasSuffix(id, provisionLockSuffix)
}

func requireAbsentTree(project *os.Root, name string) error {
	for _, entry := range []string{name, name + enginepaths.JobMetaDirSuffix} {
		if _, err := adapter.BoundedLstatIn(project, entry); err == nil {
			return ErrBranchInUse
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

// Only a published binding permits reuse. An empty reservation may resume.
func (m *Manager) checkVacancy(logical *os.Root, jobID string) error {
	key := filepath.Base(filepath.Clean(logical.Name()))
	path, placed, err := workerplacement.PhysicalBranchRoot(m.placement.stateRoot, key, jobID)
	if err != nil {
		return err
	}
	if placed {
		// The logical record alone cannot say whether the disk is available.
		project, err := openBranchProject(m.placement.stateRoot, path, false)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err == nil {
			defer func() { _ = project.Close() }()
			if err := requireAbsentTree(project, jobID); err != nil {
				return err
			}
		}
	}
	return requireAbsentTree(logical, jobID)
}

// rollbackPreparation runs under the logical provision lock. A failed
// settlement or leftover files keep the registration for recovery.
func (m *Manager) rollbackPreparation(ctx context.Context, decision workerplacement.Decision, logical, physical *provisionLock, mirror *os.Root, binding *Binding, jobID string) (resultErr error) {
	var losses releaseLosses
	defer losses.finish(&resultErr)
	if err := checkHeldLock(logical.project, logical.file); err != nil {
		return err
	}
	if physical != nil {
		if err := checkProject(physical.project); err != nil {
			return err
		}
		if binding != nil {
			if result, err := m.releaseWorkerFiles(ctx, physical.project, binding, &losses); err != nil {
				return err
			} else if result != metadataGone {
				return ErrBranchRetained
			}
		}
		if err := requireAbsentTree(physical.project, jobID); err != nil {
			return err
		}
	}
	if mirror != nil {
		if err := checkProject(mirror); err != nil {
			return err
		}
		root := filepath.Join(logical.project.Name(), jobID)
		if result, err := removeBranchMetadata(ctx, root, mirrorMetadata, nil); err != nil {
			return err
		} else if result != metadataGone {
			return ErrBranchRetained
		}
	}
	if physical != nil && physical != logical {
		if err := physical.removeCreated(); err != nil {
			return err
		}
	}
	// A new lock at this name would let a retry borrow our registration.
	err := decision.Rollback(ctx, m.placement.stateRoot)
	return errors.Join(err, logical.removeCreated())
}

// DiscardUnboundBranch runs under the job or lane claim lock. Only the
// publisher can prove that no binding was recorded before the interruption.
func (m *Manager) DiscardUnboundBranch(ctx context.Context, roots []projectroot.RootRef, activeID, jobID string, confirm func(context.Context) error) (resultErr error) {
	var losses releaseLosses
	defer losses.finish(&resultErr)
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
	logical := m.jobRoot(keyPath, jobID)
	key, _ := branchIdentity(logical)
	root, placed, err := workerplacement.PhysicalBranchRoot(m.placement.stateRoot, key, jobID)
	if err != nil {
		return err
	}
	if !placed {
		root = logical
	}
	if err := workerplacement.AssertOutsideRoots(root, placementRoots(layout.Roots, sources.Roots)); err != nil {
		return err
	}
	project, err := openBranchProject(m.placement.stateRoot, root, false)
	if errors.Is(err, os.ErrNotExist) {
		if !placed {
			return nil
		}
		if err := m.confirmDiscard(ctx, logical, root, jobID, confirm); err != nil {
			return err
		}
		return forgetPlacedBranch(ctx, m.placement.stateRoot, root)
	}
	if err != nil {
		return err
	}
	defer func() { _ = project.Close() }()
	if !placed {
		if err := requireAbsentTree(project, jobID); !errors.Is(err, ErrBranchInUse) {
			return err
		}
	}
	locks, err := tryBranchRemoval(project, root)
	if err != nil {
		return err
	}
	defer locks.close()
	meta, err := readProjectMeta(project, jobID)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if meta.LastPublishedCheckpointID != "" {
		return ErrBranchRetained
	}
	if err := m.confirmDiscard(ctx, logical, root, jobID, confirm); err != nil {
		return err
	}
	binding := &Binding{ID: jobID, Root: root}
	if meta.folderState() == folderUnfinished && meta.Preparing != "" {
		if err := checkProject(project); err != nil {
			return err
		}
		tree := verifiedTree{root: root, identity: meta.Preparing}
		if err := tree.validate(); err != nil {
			return err
		}
		binding.preparing = meta.Preparing
	}
	if result, err := m.releaseWorkerFiles(ctx, project, binding, &losses); err != nil {
		return err
	} else if result != metadataGone {
		return ErrBranchRetained
	}
	if err := locks.removeHeldLocks(); err != nil {
		return err
	}
	return forgetPlacedBranch(ctx, m.placement.stateRoot, root)
}

func (m *Manager) confirmDiscard(ctx context.Context, logical, root, jobID string, confirm func(context.Context) error) error {
	if logical != root {
		mirror, err := ReadBranchMeta(m.placement.stateRoot, logical)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if mirror.LastPublishedCheckpointID != "" {
			return ErrBranchRetained
		}
	}
	_, journal, err := m.recoveryCoordinatorForJob(jobID) //nolint:contextcheck // The private Git store belongs to the engine lifetime.
	if err != nil && !errors.Is(err, errNoWorkerJournal) {
		return err
	}
	if journal.LastPublishedCheckpointID != "" {
		return ErrBranchRetained
	}
	return confirm(ctx)
}
