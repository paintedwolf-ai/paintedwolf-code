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

// A branch can live on a different disk from its recovered storage.
type branchStorage struct {
	root       string
	runtimeDir string
	coord      *recovery.Coordinator
}

func storageForBranch(stateRoot, root string, coord *recovery.Coordinator) branchStorage {
	return branchStorage{root: root, runtimeDir: workerRuntimeDir(stateRoot, root), coord: coord}
}

func (s branchStorage) checkStorage(ctx context.Context) (*recovery.WorkingProof, error) {
	root := s.root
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
	proof, err := s.coord.ProveWorkerRelease(ctx, jobIDForBranch(root), roots)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrBranchRetained, err)
	}
	if path := proof.BackingDir(); path != "" {
		initial := filepath.Join(enginepaths.MetaDirForBranchRoot(root), enginepaths.WorkerBacking.Name())
		if path != initial && (meta.ViewID == "" || filepath.Base(meta.ViewID) != meta.ViewID ||
			path != recoveredBacking(s.runtimeDir, meta.ViewID)) {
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
	if m.branchRoot == "" {
		return FolderRelease{manager: m}, nil
	}
	services, err := m.layered() //nolint:contextcheck // The coordinator is shared across jobs.
	if err != nil {
		return FolderRelease{}, err
	}
	if services == nil || services.recovery == nil {
		return FolderRelease{}, ErrBranchRetained
	}
	proof, err := storageForBranch(m.branchRoot, root, services.recovery).checkStorage(ctx)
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
