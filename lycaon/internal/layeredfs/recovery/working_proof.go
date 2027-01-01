package recovery

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
)

// Only the disconnected view can prove that no later mutation is being discarded.
type WorkingProof struct {
	dir         os.FileInfo
	checkpoint  string
	worker      string
	view        string
	backing     string
	coordinator *Coordinator
	removing    bool
	parents     []string
}

func (p *WorkingProof) HasPublication() bool {
	return p != nil && p.checkpoint != ""
}

type storageInspection struct {
	proof *WorkingProof
	paths []layeredfs.QualifiedPath
	// specials are pipes and sockets. No checkpoint or salvage keeps one, so they never stop a proof,
	// but a record must name them.
	specials      []layeredfs.QualifiedPath
	deletionsOnly bool
	// repositories holds the folders of private repositories whose state no checkpoint holds.
	repositories map[string]string
	// gitCompared says that every private repository was compared with a checkpoint or the project.
	gitCompared bool
}

// onlySpecialsDiagnostic explains a record of a view whose every file is in its checkpoint.
const onlySpecialsDiagnostic = "pipes and sockets are in no checkpoint"

// unsavedGitDiagnostic explains a record of a view whose every file is in its checkpoint but whose
// repositories are not.
const unsavedGitDiagnostic = "private repositories are in no checkpoint"

// leavesNothing reports storage whose view can go without a record of what it held.
func (i storageInspection) leavesNothing() bool {
	return i.proof != nil && len(i.specials) == 0 && len(i.repositories) == 0
}

// errNoWorkingStorage means that the folder with a view's changes could not be found.
var errNoWorkingStorage = errors.New("working storage is unavailable")

// inspectWorkingStorage compares a view with its checkpoint. An error other than errNoWorkingStorage
// leaves a result that names what to keep: all of the storage and every repository that moved.
func (c *Coordinator) inspectWorkingStorage(ctx context.Context, j WorkerLifecycleJournal, viewID, backing string, manifest checkpoint.Manifest) (storageInspection, error) {
	if backing == "" {
		// Materialized views have no separate working storage.
		return storageInspection{proof: &WorkingProof{checkpoint: manifest.CheckpointID}}, nil
	}
	result, err := c.compareWorkingStorage(ctx, j, viewID, backing, manifest)
	if !result.gitCompared && c.cfg.GitManager != nil && viewID != "" {
		// Without a saved state to compare with, a repository that moved since it was made is unsaved.
		var gitErr error
		result.repositories, gitErr = c.cfg.GitManager.RepositoriesMoved(ctx, viewID)
		err = errors.Join(err, gitErr)
	}
	return result, err
}

func (c *Coordinator) compareWorkingStorage(ctx context.Context, j WorkerLifecycleJournal, viewID, backing string, manifest checkpoint.Manifest) (storageInspection, error) {
	info, err := os.Lstat(backing)
	if err != nil {
		return storageInspection{}, fmt.Errorf("%w: %w", errNoWorkingStorage, err)
	}
	if !info.IsDir() {
		return storageInspection{}, fmt.Errorf("%w: %w: invalid backing folder %s", errNoWorkingStorage, ErrCorruptRecoveryMetadata, backing)
	}
	working, err := layeredfs.ReadWorkingChanges(backing)
	if err != nil {
		return storageInspection{paths: working.Touched}, err
	}
	changes := working.Changes
	result := storageInspection{paths: working.Touched, specials: working.Specials}
	if j.LastPublishedCheckpointID == "" && len(j.ParentCheckpointIDs) > 0 {
		parents, err := c.WorkerParents(ctx, j.WorkerID, j.ParentCheckpointIDs)
		if err != nil {
			return result, err
		}
		// Only Git is installed in the child. The files remain in lower layers.
		roots := manifest.SelectedRoots
		if len(roots) == 0 {
			roots = parents.Manifests[0].SelectedRoots
		}
		manifest = checkpoint.Manifest{SelectedRoots: roots, PrivateGit: parents.Manifests[0].PrivateGit}
	}
	changes, err = c.accountMountedGit(ctx, viewID, manifest, changes)
	if err != nil {
		result.gitCompared = true
		result.repositories = make(map[string]string, len(manifest.SelectedRoots))
		for _, spec := range manifest.SelectedRoots {
			id := rootViewID(viewID, spec)
			result.repositories[id] = c.cfg.GitManager.RepositoriesDir(id)
		}
		c.cfg.GitManager.DropAbsent(result.repositories)
		if errors.Is(err, ErrEvictUnsealedWorkRefused) {
			return result, nil
		}
		return result, err
	}
	result.gitCompared = len(manifest.SelectedRoots) != 0
	delta, err := manifest.Differences(changes)
	if err != nil {
		return result, err
	}
	if len(delta) == 0 {
		result.proof = &WorkingProof{dir: info, checkpoint: manifest.CheckpointID}
	} else {
		// A deletion needs a recovery record, but no new bytes. Missing
		// entries (reversions) are not proof of deletion.
		deleted := make(map[layeredfs.QualifiedPath]bool)
		for _, change := range changes {
			if change.Deleted {
				deleted[change.Path] = true
			}
		}
		for _, entry := range delta {
			if !deleted[entry.Path] {
				return result, nil
			}
		}
		result.deletionsOnly = true
	}
	return result, nil
}

// ProveWorkerRelease is called under exclusive use, after disconnect and
// before dropping custody. Only a materialized child can lack a journal.
func (c *Coordinator) ProveWorkerRelease(ctx context.Context, workerID string, roots []layeredfs.RootSpec) (*WorkingProof, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	idents, err := c.ListMountIdentities(workerID)
	if err != nil {
		return nil, err
	}
	if len(idents) != 0 {
		return nil, ErrUnresolvedSettlement
	}
	j, err := c.LoadWorkerJournal(workerID)
	if errors.Is(err, os.ErrNotExist) {
		return &WorkingProof{worker: workerID, coordinator: c}, nil
	}
	if err != nil {
		return nil, err
	}
	if j.ActivePhase != "" || j.ActiveUnknownScope {
		return nil, ErrUnresolvedSettlement
	}
	if staged, err := removingBacking(j.BackingDir); err != nil {
		return nil, err
	} else if staged != nil {
		return &WorkingProof{
			coordinator: c, worker: workerID, view: j.ViewID, checkpoint: j.LastPublishedCheckpointID,
			backing: j.BackingDir, dir: staged, removing: true, parents: j.ParentCheckpointIDs,
		}, nil
	}
	m, err := c.validatedLastCheckpoint(ctx, j)
	if err != nil {
		return nil, err
	}
	if len(roots) != 0 {
		m.SelectedRoots = roots
	}
	inspection, err := c.inspectWorkingStorage(ctx, j, j.ViewID, j.BackingDir, m)
	if err != nil {
		return nil, err
	}
	proof := inspection.proof
	if proof == nil || len(inspection.repositories) != 0 {
		return nil, ErrEvictUnsealedWorkRefused
	}
	proof.parents = j.ParentCheckpointIDs
	proof.coordinator, proof.worker, proof.view, proof.backing = c, workerID, j.ViewID, j.BackingDir
	return proof, nil
}

// WorkerParents returns only the layers the worker still owns.
func (p *WorkingProof) WorkerParents(ctx context.Context, worker string, ids []string) (StackedParents, error) {
	if p == nil || p.coordinator == nil {
		if len(ids) == 0 {
			return StackedParents{}, nil
		}
		return StackedParents{}, ErrUnresolvedSettlement
	}
	if worker != p.worker || p.view != "" && !slices.Equal(p.parents, ids) {
		return StackedParents{}, ErrUnresolvedSettlement
	}
	return p.coordinator.WorkerParents(ctx, p.worker, ids)
}

// CoversMount ties the observation to the branch being surrendered.
func (p *WorkingProof) CoversMount(view, checkpointID string) bool {
	return p != nil && p.dir != nil && p.view == view && p.checkpoint == checkpointID
}

// BackingDir names the exact storage inspected, including after a rebuild.
func (p *WorkingProof) BackingDir() string { return p.backing }

func (p *WorkingProof) validate(j WorkerLifecycleJournal) error {
	if j.WorkerID != p.worker || j.ViewID != p.view || j.LastPublishedCheckpointID != p.checkpoint ||
		!slices.Equal(j.ParentCheckpointIDs, p.parents) || j.BackingDir != p.backing || j.ActivePhase != "" || j.ActiveUnknownScope {
		return ErrUnresolvedSettlement
	}
	if p.backing != "" {
		path := p.backing
		if p.removing {
			path = removalPath(path)
		}
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		if p.dir == nil || !os.SameFile(info, p.dir) {
			return ErrEvictUnsealedWorkRefused
		}
	}
	return nil
}
