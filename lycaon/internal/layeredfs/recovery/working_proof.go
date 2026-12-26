package recovery

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
)

// Only the disconnected view can prove that no later mutation is being discarded.
type WorkingProof struct {
	dir        os.FileInfo
	checkpoint string
	worker     string
	view       string
	backing    string
	owner      *Coordinator
	removing   bool
}

func (c *Coordinator) inspectWorkingStorage(ctx context.Context, viewID, backing string, manifest checkpoint.Manifest) (*WorkingProof, error) {
	if backing == "" {
		// Materialized views have no separate working storage.
		return &WorkingProof{checkpoint: manifest.CheckpointID}, nil
	}
	info, err := os.Lstat(backing)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("%w: invalid backing folder %s", ErrCorruptRecoveryMetadata, backing)
	}
	changes, err := layeredfs.ReadWorkingChanges(backing)
	if err != nil {
		return nil, err
	}
	changes, err = c.accountMountedGit(ctx, viewID, manifest, changes)
	if errors.Is(err, ErrEvictUnsealedWorkRefused) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	delta, err := manifest.Differences(changes)
	if err != nil || len(delta) != 0 {
		return nil, err
	}
	return &WorkingProof{dir: info, checkpoint: manifest.CheckpointID}, nil
}

// ProveWorkerRelease is called under exclusive use, after disconnect and
// before dropping ownership. Only a materialized child can lack a journal.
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
		return &WorkingProof{worker: workerID, owner: c}, nil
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
			owner: c, worker: workerID, view: j.ViewID, checkpoint: j.LastPublishedCheckpointID,
			backing: j.BackingDir, dir: staged, removing: true,
		}, nil
	}
	m, err := c.validatedLastCheckpoint(ctx, j)
	if err != nil {
		return nil, err
	}
	if len(roots) != 0 {
		m.SelectedRoots = roots
	}
	proof, err := c.inspectWorkingStorage(ctx, j.ViewID, j.BackingDir, m)
	if err != nil {
		return nil, err
	}
	if proof == nil {
		return nil, ErrEvictUnsealedWorkRefused
	}
	proof.owner, proof.worker, proof.view, proof.backing = c, workerID, j.ViewID, j.BackingDir
	return proof, nil
}

// CoversMount ties the observation to the branch being surrendered.
func (p *WorkingProof) CoversMount(view, checkpointID string) bool {
	return p != nil && p.dir != nil && p.view == view && p.checkpoint == checkpointID
}

// BackingDir names the exact storage inspected, including after a rebuild.
func (p *WorkingProof) BackingDir() string { return p.backing }

func (p *WorkingProof) validate(j WorkerLifecycleJournal) error {
	if j.WorkerID != p.worker || j.ViewID != p.view || j.LastPublishedCheckpointID != p.checkpoint ||
		j.BackingDir != p.backing || j.ActivePhase != "" || j.ActiveUnknownScope {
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
