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
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
)

// SettledCheckpoint reports whether a checkpoint is held by a settled result.
type SettledCheckpoint func(checkpointID string) bool

// ErrCheckpointGone reports a recorded checkpoint that no store has, so what a
// branch holds cannot be checked.
var ErrCheckpointGone = errors.New("a recorded checkpoint is gone")

// BranchOrigin is what a branch's own record says about where it started.
type BranchOrigin struct {
	// Present reports a completed tree at the recorded address.
	Present bool
	// Lost reports a tree that is gone with no checkpoint to rebuild it from. A
	// mounted tree leaves with its view.
	Lost bool
}

// ReadBranchOrigin reads a branch's origin from its record.
func ReadBranchOrigin(branchRoot string) (BranchOrigin, error) {
	root, err := cleanBranchRoot(branchRoot)
	if err != nil {
		return BranchOrigin{}, err
	}
	meta, err := LoadJobMeta(enginepaths.MetaDirForBranchRoot(root))
	if err != nil {
		return BranchOrigin{}, fmt.Errorf("read branch origin: %w", err)
	}
	present, err := meta.treePresent(root)
	if err != nil {
		return BranchOrigin{}, err
	}
	return BranchOrigin{
		Present: present,
		Lost:    meta.LastPublishedCheckpointID == "" && !present,
	}, nil
}

func (meta JobMeta) treePresent(root string) (bool, error) {
	info, err := os.Lstat(root)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	if err == nil && !info.IsDir() {
		return false, fmt.Errorf("%w: unexpected worker folder type at %s", ErrBranchRetained, root)
	}
	switch state := meta.folderState(); {
	case state.finished():
		return err == nil, nil
	case state == folderCleared, disconnectedMount(meta):
		return false, nil
	default:
		return false, fmt.Errorf("%w: incomplete worker folder at %s", ErrBranchRetained, root)
	}
}

// BranchStartsFrom returns the checkpoints a branch's next publication will
// build on: the last checkpoint a result holds, else what the branch was
// prepared from.
func BranchStartsFrom(branchRoot string, settled SettledCheckpoint) ([]string, error) {
	root, err := cleanBranchRoot(branchRoot)
	if err != nil {
		return nil, err
	}
	meta, err := LoadJobMeta(enginepaths.MetaDirForBranchRoot(root))
	if err != nil {
		return nil, err
	}
	last, err := meta.lastHeldCheckpoint(settled)
	if err != nil {
		return nil, fmt.Errorf("read what the workspace holds: %w", err)
	}
	if last == "" {
		return meta.ParentCheckpointIDs, nil
	}
	return []string{last}, nil
}

// Check the last publication by ID before opening the manifest.
// A result may stay known after its checkpoint content is gone.
func (meta JobMeta) lastHeldCheckpoint(settled SettledCheckpoint) (string, error) {
	accepts := func(id string) bool { return settled == nil || settled(id) }
	id, laneID := strings.TrimSpace(meta.LastPublishedCheckpointID), ""
	seen := make(map[string]bool)
	for id != "" {
		if seen[id] {
			return "", fmt.Errorf("%w: cycle at checkpoint %s", checkpoint.ErrInvalidManifest, id)
		}
		seen[id] = true
		if laneID == "" && accepts(id) {
			return id, nil
		}
		_, manifest, err := meta.OpenPublication("", id)
		if err != nil {
			if errors.Is(err, checkpoint.ErrCheckpointNotFound) || errors.Is(err, os.ErrNotExist) {
				return "", fmt.Errorf("%w: %s", ErrCheckpointGone, id)
			}
			return "", err
		}
		if laneID == "" {
			laneID = manifest.WorkerID
		}
		if manifest.WorkerID != laneID {
			break
		}
		if accepts(id) {
			return id, nil
		}
		if len(manifest.ParentCheckpoints) != 1 {
			break
		}
		id = manifest.ParentCheckpoints[0]
	}
	return "", nil
}

// RoundStart names the bytes the next job inherits. A publication can
// predate surviving edits, so seal those before binding a new round.
func RoundStart(ctx context.Context, stateRoot, root string) (string, error) {
	meta, err := ReadBranchMeta(stateRoot, root)
	id := meta.LastPublishedCheckpointID
	if err != nil {
		return "", err
	}
	changes, err := InspectBranch(ctx, root, SettleBranch, BranchEvidence{StateRoot: stateRoot, StartCheckpointID: id})
	if err != nil {
		return "", err
	}
	if len(changes.Entries) == 0 {
		return id, nil
	}
	id, err = PublishBranchCheckpoint(ctx, stateRoot, root)
	if err == nil && id == "" {
		err = fmt.Errorf("no publication for inherited changes in %s", root)
	}
	return id, err
}

func changesSincePublication(ctx context.Context, stateRoot, root, id string) (paths []layeredfs.PathChange, err error) {
	meta, err := ReadBranchMeta(stateRoot, root)
	if err != nil {
		return nil, err
	}
	_, start, err := meta.OpenPublication(stateRoot, id)
	if err != nil {
		return nil, err
	}
	view, ok, err := branchView(ctx, stateRoot, root)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("worker view unavailable for %s", root)
	}
	defer view.close(ctx, &err)
	if view.Facts.PreparationKind == adapter.PreparationMaterialized {
		branchClaimsMu.RLock()
		layered := branchClaimStates[filepath.Clean(root)].layered
		branchClaimsMu.RUnlock()
		if err := checkMaterializedRepositories(root, layered); err != nil {
			return nil, err
		}
		var release func() error
		_, release, err = adapter.NewEagerCopyAdapter().CheckpointBarrier(ctx, view.ViewID)
		if err != nil {
			return nil, err
		}
		defer func() { err = errors.Join(err, release()) }()
	}
	current, err := view.Core.EnumerateChanges(true)
	if err != nil {
		return nil, err
	}
	delta, err := start.Differences(current)
	if err != nil {
		return nil, err
	}
	return delta, nil
}
