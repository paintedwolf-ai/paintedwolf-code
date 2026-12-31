package workspace

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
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
	// Chain is the checkpoint it was prepared from and that one's ancestors,
	// newest first. It is empty for a branch prepared from source.
	Chain []string
	// Lost reports a tree that is gone with no checkpoint to rebuild it from. A
	// mounted tree leaves with its view.
	Lost bool
}

// ReadBranchOrigin reads a branch's origin from its record.
func ReadBranchOrigin(branchRoot string) (BranchOrigin, error) {
	meta, err := LoadJobMeta(enginepaths.MetaDirForBranchRoot(filepath.Clean(branchRoot)))
	if errors.Is(err, os.ErrNotExist) {
		present, presentErr := BranchTreePresent(branchRoot)
		if presentErr != nil {
			return BranchOrigin{}, presentErr
		}
		return BranchOrigin{Lost: !present}, nil
	}
	if err != nil {
		return BranchOrigin{}, fmt.Errorf("read branch origin: %w", err)
	}
	present, err := BranchTreePresent(branchRoot)
	if err != nil {
		return BranchOrigin{}, err
	}
	return BranchOrigin{
		Chain: slices.Clone(meta.ParentCheckpointIDs),
		Lost:  meta.LastPublishedCheckpointID == "" && !present,
	}, nil
}

// BranchStartsFrom returns the checkpoints a branch's next publication will
// build on: the last checkpoint a result holds, else what the branch was
// prepared from.
func BranchStartsFrom(branchRoot string, settled SettledCheckpoint) ([]string, error) {
	origin, err := ReadBranchOrigin(branchRoot)
	if err != nil {
		return nil, err
	}
	last, err := lastHeldCheckpoint(branchRoot, settled)
	if err != nil {
		return nil, fmt.Errorf("read what the workspace holds: %w", err)
	}
	if last == "" {
		return origin.Chain, nil
	}
	return []string{last}, nil
}

// lastHeldCheckpoint walks back from the last checkpoint published on
// branchRoot to the first one that settled accepts; a nil settled accepts
// every one. A checkpoint is asked for by its ID first, because its result
// stays known when its content is gone.
func lastHeldCheckpoint(branchRoot string, settled SettledCheckpoint) (string, error) {
	clean := strings.TrimSpace(branchRoot)
	if clean == "" {
		return "", nil
	}
	clean = filepath.Clean(clean)
	meta, err := LoadJobMeta(enginepaths.MetaDirForBranchRoot(clean))
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	accepts := func(id string) bool { return settled == nil || settled(id) }
	id, laneID := strings.TrimSpace(meta.LastPublishedCheckpointID), ""
	for id != "" && !slices.Contains(meta.ReplacedCheckpointIDs, id) {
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
	for _, replaced := range slices.Backward(meta.ReplacedCheckpointIDs) {
		if accepts(replaced) {
			return replaced, nil
		}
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
	if len(changes.Entries) == 0 && !changes.RefsChanged {
		return id, nil
	}
	id, err = PublishBranchCheckpoint(ctx, stateRoot, root, func(string) bool { return true })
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
