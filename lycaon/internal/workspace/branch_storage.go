package workspace

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
)

func recoveredBacking(runtimeDir, viewID string) string {
	return filepath.Join(runtimeDir, viewID+".backing")
}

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
	return m.checkStorage(ctx, services.recovery, jobID, root)
}

func (m *Manager) checkStorage(ctx context.Context, coord *recovery.Coordinator, jobID, root string) (*recovery.WorkingProof, error) {
	meta, err := LoadJobMeta(enginepaths.MetaDirForBranchRoot(root))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	var roots []layeredfs.RootSpec
	if disconnectedMount(meta) {
		for _, source := range meta.Roots {
			roots = append(roots, layeredfs.RootSpec{ID: source.ID, TrunkPath: source.Path, IsPrimary: source.IsPrimary})
		}
	}
	proof, err := coord.ProveWorkerRelease(ctx, jobID, roots)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrBranchRetained, err)
	}
	if path := proof.BackingDir(); path != "" {
		initial := filepath.Join(enginepaths.MetaDirForBranchRoot(root), enginepaths.WorkerBacking.Name())
		if path != initial && (meta.ViewID == "" || filepath.Base(meta.ViewID) != meta.ViewID ||
			path != recoveredBacking(workerRuntimeDir(m.branchRoot, root), meta.ViewID)) {
			return nil, fmt.Errorf("%w: unexpected backing storage for %s", ErrBranchRetained, root)
		}
	}
	if disconnectedMount(meta) {
		if err := verifyMountStorage(root, meta, proof); err != nil {
			return nil, err
		}
	}
	return proof, nil
}

func verifyMountStorage(root string, meta JobMeta, proof *recovery.WorkingProof) error {
	if !proof.CoversMount(meta.ViewID, meta.LastPublishedCheckpointID) {
		return fmt.Errorf("%w: no matching working storage for %s", ErrBranchRetained, root)
	}
	if _, err := os.Lstat(root); errors.Is(err, os.ErrNotExist) && meta.Release != nil {
		return nil
	} else if err != nil {
		return err
	}
	return verifyMountTargets(root, meta)
}

func verifyMountTargets(root string, meta JobMeta) error {
	if err := RefuseMountedBranch(root); err != nil {
		return err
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

// FolderRelease binds the settled view to the coordinator that keeps its storage.
type FolderRelease struct {
	manager *Manager
	proof   *recovery.WorkingProof
}

// PrepareFolderRelease ends access before reading the disconnected view.
func (m *Manager) PrepareFolderRelease(ctx context.Context, binding *Binding) (FolderRelease, error) {
	root := binding.Root
	id := jobIDForBranch(root)
	if err := m.settleBranchRuntime(ctx, id, root, binding); err != nil {
		return FolderRelease{}, &SettlementError{Err: err}
	}
	if err := RefuseMountedBranch(root); err != nil {
		return FolderRelease{}, &SettlementError{Err: err}
	}
	proof, err := m.proveBranchStorage(ctx, id, root)
	return FolderRelease{manager: m, proof: proof}, err
}

// The caller holds exclusive use through the last reference check and removal.
func releaseFolder(ctx context.Context, settle SandboxSettler, binding *Binding) (metadataResult, error) {
	root := binding.Root
	if root == "" || root != strings.TrimSpace(root) {
		return metadataKept, ErrBranchRetained
	}
	if err := branchVolumeAvailable(root); err != nil {
		return metadataKept, err
	}
	var release FolderRelease
	if settle != nil {
		var err error
		release, err = settle(ctx, binding)
		if err != nil {
			return metadataKept, err
		}
	}
	if err := RefuseMountedBranch(root); err != nil {
		return metadataKept, &SettlementError{Err: err}
	}
	if binding.ReleaseReference != nil {
		last, err := binding.ReleaseReference(release.proof)
		if err != nil || !last {
			return metadataAlreadyReported, err
		}
	}
	if err := removeReleasedTree(ctx, root, release.manager, release.proof); err != nil {
		return metadataKept, err
	}
	return removeBranchMetadata(ctx, root, disposeMetadata, func() error {
		if release.manager == nil {
			return nil
		}
		return release.manager.releaseBranchRetention(ctx, release.proof)
	})
}
