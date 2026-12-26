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
}

func inspectWorkingStorage(backing string, manifest checkpoint.Manifest) (*WorkingProof, error) {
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
	delta, err := manifest.Differences(changes)
	if err != nil || len(delta) != 0 {
		return nil, err
	}
	return &WorkingProof{dir: info, checkpoint: manifest.CheckpointID}, nil
}

// ProveWorkerRelease is called under exclusive use, after disconnect and
// before dropping ownership. Only a materialized child can lack a journal.
func (c *Coordinator) ProveWorkerRelease(ctx context.Context, workerID string) (*WorkingProof, error) {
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
	m, err := c.validatedLastCheckpoint(ctx, j)
	if err != nil {
		return nil, err
	}
	proof, err := inspectWorkingStorage(j.BackingDir, m)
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
func (p *WorkingProof) CoversMount(view, checkpointID, backing string) bool {
	return p != nil && p.dir != nil && p.view == view && p.checkpoint == checkpointID && p.backing == backing
}

func (p *WorkingProof) validate(j WorkerLifecycleJournal) error {
	if j.WorkerID != p.worker || j.ViewID != p.view || j.LastPublishedCheckpointID != p.checkpoint ||
		j.BackingDir != p.backing || j.ActivePhase != "" || j.ActiveUnknownScope {
		return ErrUnresolvedSettlement
	}
	if p.backing != "" {
		info, err := os.Lstat(p.backing)
		if err != nil {
			return err
		}
		if p.dir == nil || !os.SameFile(info, p.dir) {
			return ErrEvictUnsealedWorkRefused
		}
	}
	return nil
}

// Remove ancillary data first. A refusal there must leave the journal
// and working files together for the next inspection.
func (p *WorkingProof) removeBacking() error {
	dir, err := os.OpenRoot(p.backing)
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	info, err := dir.Stat(".")
	if err != nil {
		return err
	}
	if !os.SameFile(info, p.dir) {
		return ErrUnresolvedSettlement
	}
	list, err := dir.Open(".")
	if err != nil {
		return err
	}
	names, err := list.Readdirnames(-1)
	_ = list.Close()
	if err != nil {
		return err
	}
	for _, name := range names {
		switch name {
		case "journal", "working", "bases":
			continue
		}
		if err := dir.RemoveAll(name); err != nil {
			return err
		}
	}
	for _, name := range []string{"working", "bases", "journal"} {
		if err := dir.RemoveAll(name); err != nil {
			return err
		}
	}
	return os.Remove(p.backing)
}
