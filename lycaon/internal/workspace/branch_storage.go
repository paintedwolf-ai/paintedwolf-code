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
			roots = append(roots, layeredfs.RootSpec{ID: source.ID, Label: source.Label, TrunkPath: source.Path, IsPrimary: source.IsPrimary})
		}
	}
	proof, err := s.coord.ProveWorkerRelease(ctx, BranchName(root), roots)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrBranchRetained, err)
	}
	initial := filepath.Join(enginepaths.MetaDirForBranchRoot(root), enginepaths.WorkerBacking.Name())
	var rebuilt string
	if validBranchName(meta.ViewID) {
		rebuilt = recoveredBacking(s.runtimeDir, meta.ViewID)
	}
	if path := proof.BackingDir(); path != "" && path != initial && path != rebuilt {
		return nil, fmt.Errorf("%w: unexpected backing storage for %s", ErrBranchRetained, root)
	}
	if meta.Release != nil && meta.PreparationKind == adapter.PreparationMounted && proof.BackingDir() == "" {
		if _, err := os.Lstat(root); !errors.Is(err, os.ErrNotExist) || rebuilt == "" {
			return nil, errors.Join(ErrBranchRetained, err)
		}
		if err := proof.FinishWithdrawal(initial, rebuilt); err != nil {
			return nil, errors.Join(ErrBranchRetained, err)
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
	if _, err := os.Lstat(root); errors.Is(err, os.ErrNotExist) && meta.Release != nil && proof != nil {
		if proof.BackingDir() == "" || proof.CoversMount(meta.ViewID, meta.LastPublishedCheckpointID) {
			return nil
		}
	} else if err != nil {
		return err
	}
	if !proof.CoversMount(meta.ViewID, meta.LastPublishedCheckpointID) {
		return fmt.Errorf("%w: no matching working storage for %s", ErrBranchRetained, root)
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

// A settled view can have lost writes. Keep them separate from failures
// that require custody until the caller finishes releasing the folder.
type releaseLosses []adapter.ReleaseReceipt

func (l *releaseLosses) record(receipt adapter.ReleaseReceipt) {
	if receipt.Settled && len(receipt.LostWrites) != 0 {
		*l = append(*l, receipt)
	}
}

func (l *releaseLosses) finish(err *error) {
	for _, receipt := range *l {
		*err = errors.Join(*err, receipt.WriteLoss())
	}
}

// FolderRelease binds the settled view to the coordinator that keeps its storage.
type FolderRelease struct {
	manager *Manager
	proof   *recovery.WorkingProof
	losses  releaseLosses
}

func (m *Manager) forgetSettledMaterialized(ctx context.Context, root string) error {
	leave, err := holdFolder(ctx, root, soleUse)
	if err != nil {
		return err
	}
	defer leave()
	m.views.forget(root)
	forgetSettledBranchClaim(root)
	return nil
}

// PrepareFolderRelease ends access before reading the disconnected view.
func (m *Manager) PrepareFolderRelease(ctx context.Context, binding *Binding) (FolderRelease, error) {
	root := binding.Root
	release := FolderRelease{manager: m}
	if binding.SkipMaterializedSettle && RefuseMountedBranch(root) == nil {
		if err := m.forgetSettledMaterialized(ctx, root); err != nil {
			return release, &SettlementError{Err: err}
		}
	} else if err := m.settleBranchRuntime(ctx, root, binding, nil, &release.losses); err != nil {
		return release, &SettlementError{Err: err}
	}
	if err := RefuseMountedBranch(root); err != nil {
		return release, &SettlementError{Err: err}
	}
	if m.placement.branchRoot == "" {
		return release, nil
	}
	services, err := m.layered() //nolint:contextcheck // The coordinator is shared across jobs.
	if err != nil {
		return release, err
	}
	if services == nil || services.recovery == nil {
		return release, ErrBranchRetained
	}
	release.proof, err = storageForBranch(m.placement.branchRoot, root, services.recovery).checkStorage(ctx)
	return release, err
}

// The caller holds exclusive use through the last reference check and removal.
func releaseFolder(ctx context.Context, stateRoot string, project *os.Root, settle SandboxSettler, binding *Binding, losses *releaseLosses) (metadataResult, error) {
	root := binding.Root
	if root == "" || root != strings.TrimSpace(root) {
		return metadataKept, ErrBranchRetained
	}
	if err := checkProject(project); err != nil {
		return metadataKept, err
	}
	if err := endBranchWriters(ctx, root); err != nil {
		return metadataKept, err
	}
	var release FolderRelease
	if settle != nil {
		var err error
		release, err = settle(ctx, binding)
		*losses = append(*losses, release.losses...)
		if err != nil {
			return metadataKept, err
		}
	}
	held, leave, err := tryHoldFolder(root, soleUse)
	if err != nil {
		return metadataKept, err
	}
	defer leave()
	if err := refuseMountedProject(project, BranchName(root)); err != nil {
		return metadataKept, &SettlementError{Err: err}
	}
	if binding.ReleaseReference != nil {
		last, err := binding.ReleaseReference(held, release.proof)
		if err != nil || !last {
			return metadataUnchanged, err
		}
	}
	if err := removeReleasedTree(ctx, stateRoot, project, root, release.manager, release.proof, binding.RetainedInRecovery); err != nil {
		return metadataKept, err
	}
	result, err := removeBranchMetadata(ctx, root, disposeMetadata, func() error {
		if release.manager == nil {
			return nil
		}
		return release.manager.releaseBranchRetention(ctx, release.proof)
	})
	if err == nil && result == metadataGone {
		releaseBranchClaimState(root)
	}
	return result, err
}
