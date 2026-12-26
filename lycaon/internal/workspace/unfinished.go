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

// An interrupted reservation can resume only before its first file.
// A complete matching branch can be shared, but is never prepared over.
func (m *Manager) occupiedBranch(logical *os.Root, jobID string, want SandboxLayout) (*Binding, error) {
	key := filepath.Base(filepath.Clean(logical.Name()))
	path, placed, err := workerplacement.PhysicalBranchRoot(m.stateRoot, key, jobID)
	if err != nil {
		return nil, err
	}
	project := logical
	if placed {
		project, err = openBranchProject(m.stateRoot, path, false)
		if errors.Is(err, os.ErrNotExist) {
			return nil, requireAbsentTree(logical, jobID)
		}
		if err != nil {
			return nil, err
		}
		defer func() { _ = project.Close() }()
	} else {
		path = filepath.Join(logical.Name(), jobID)
	}
	if err := requireAbsentTree(project, jobID); !errors.Is(err, ErrBranchInUse) {
		if err == nil && placed {
			err = requireAbsentTree(logical, jobID)
		}
		return nil, err
	}
	meta, err := readProjectMeta(project, jobID)
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrBranchInUse
	}
	if err != nil {
		return nil, err
	}
	got, err := layoutFromJobMeta(meta)
	if err != nil {
		return nil, err
	}
	if !meta.SnapshotComplete || !completeBranchMatchesLayout(got, want) {
		return nil, ErrBranchInUse
	}
	binding := &Binding{ID: jobID, Root: path}
	selection, view, live := m.lookupBranchViews(path)
	if meta.PreparationKind == adapter.PreparationMounted {
		if !live || view == nil || view.ViewID != meta.ViewID {
			return nil, ErrBranchInUse
		}
		supervisor, ok := selection.Adapter.(adapter.MountSupervisor)
		if !ok || !supervisor.IsViewActive(view.ViewID) {
			return nil, ErrBranchInUse
		}
	}
	if found, err := sandboxDirectory(project, jobID); err != nil {
		return nil, err
	} else if !found {
		return nil, ErrBranchInUse
	}
	if err := checkProject(project); err != nil {
		return nil, err
	}
	if err := validateBranchDirectories(path, got); err != nil {
		return nil, err
	}
	if live {
		binding.Selection, binding.View, binding.Adapter = selection, view, selection.Adapter
	}
	return binding, nil
}

// rollbackPreparation runs under the logical provision lock. A failed
// settlement or leftover files keep the registration for recovery.
func (m *Manager) rollbackPreparation(ctx context.Context, decision workerplacement.Decision, logical, physical *provisionLock, mirror *os.Root, binding *Binding, jobID string) error {
	if err := checkHeldLock(logical.project, logical.file); err != nil {
		return err
	}
	if physical != nil {
		if err := checkProject(physical.project); err != nil {
			return err
		}
		if binding != nil {
			if err := m.removeWorkerFiles(physical.project, binding); err != nil { //nolint:contextcheck // Runtime release owns its cleanup.
				return err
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
		if err := mirror.Remove(jobMetaFileName); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := logical.project.Remove(jobID + enginepaths.JobMetaDirSuffix); err != nil {
			return err
		}
	}
	if physical != nil && physical != logical {
		if err := physical.removeCreated(); err != nil {
			return err
		}
	}
	// A new lock at this name would let a retry borrow our registration.
	err := decision.Rollback(ctx, m.stateRoot)
	return errors.Join(err, logical.removeCreated())
}

// DiscardUnboundBranch runs under the job or lane claim lock. Only the
// publisher can prove that no binding was recorded before the interruption.
func (m *Manager) DiscardUnboundBranch(ctx context.Context, roots []projectroot.RootRef, activeID, jobID string, confirm func(context.Context) error) error {
	if !validBranchName(jobID) {
		return ErrBranchInUse
	}
	layout, sources, keyPath, err := branchInputs(ctx, roots, roots, activeID)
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
	root, placed, err := workerplacement.PhysicalBranchRoot(m.stateRoot, key, jobID)
	if err != nil {
		return err
	}
	if !placed {
		root = logical
	}
	if err := workerplacement.AssertOutsideRoots(root, placementRoots(layout.Roots, sources.Roots)); err != nil {
		return err
	}
	project, err := openBranchProject(m.stateRoot, root, false)
	if errors.Is(err, os.ErrNotExist) {
		if !placed {
			return nil
		}
		if err := m.confirmDiscard(ctx, logical, root, jobID, confirm); err != nil {
			return err
		}
		return forgetPlacedBranch(ctx, m.stateRoot, root)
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
	unlock, err := tryExclusiveBranchUse(project, root)
	if err != nil {
		return err
	}
	defer unlock()
	provision, err := tryWorkspaceProvisionLock(project, jobID)
	if err != nil {
		return err
	}
	defer provision()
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
	if err := m.removeWorkerFiles(project, &Binding{ID: jobID, Root: root}); err != nil { //nolint:contextcheck // Runtime release owns its cleanup.
		return err
	}
	removeHeldLocks(project, jobID)
	return forgetPlacedBranch(ctx, m.stateRoot, root)
}

func (m *Manager) confirmDiscard(ctx context.Context, logical, root, jobID string, confirm func(context.Context) error) error {
	if logical != root {
		mirror, err := readBranchMeta(m.stateRoot, logical)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if mirror.LastPublishedCheckpointID != "" {
			return ErrBranchRetained
		}
	}
	_, journal, err := m.recoveryCoordinatorForJob(jobID) //nolint:contextcheck // The private Git store belongs to the engine lifetime.
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if journal.LastPublishedCheckpointID != "" {
		return ErrBranchRetained
	}
	return confirm(ctx)
}
