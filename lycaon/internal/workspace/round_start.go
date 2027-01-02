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

// BranchOrigin describes which stored state the next round can use.
type BranchOrigin uint8

const (
	BranchUnknown BranchOrigin = iota
	BranchPresent
	BranchRecoverable
	BranchLost
)

// ReadBranchOrigin reads a branch's origin from its record.
func ReadBranchOrigin(branchRoot string) (BranchOrigin, error) {
	root, err := cleanBranchRoot(branchRoot)
	if err != nil {
		return BranchUnknown, err
	}
	meta, err := LoadJobMeta(enginepaths.MetaDirForBranchRoot(root))
	if err != nil {
		return BranchUnknown, fmt.Errorf("read branch origin: %w", err)
	}
	info, err := os.Lstat(root)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return BranchUnknown, err
	}
	if err == nil && !info.IsDir() {
		return BranchUnknown, fmt.Errorf("%w: unexpected worker folder type at %s", ErrBranchRetained, root)
	}
	state := meta.folderState()
	switch {
	case state.finished() && err == nil:
		return BranchPresent, nil
	case state.finished(), state == folderCleared, disconnectedMount(meta):
		if meta.LastPublishedCheckpointID != "" {
			return BranchRecoverable, nil
		}
		return BranchLost, nil
	default:
		return BranchUnknown, fmt.Errorf("%w: incomplete worker folder at %s", ErrBranchRetained, root)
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
		return slices.Clone(meta.ParentCheckpointIDs), nil
	}
	return []string{last}, nil
}

func lastHeldCheckpoint(branchRoot string, settled SettledCheckpoint) (string, error) {
	clean := strings.TrimSpace(branchRoot)
	if clean == "" {
		return "", nil
	}
	meta, err := LoadJobMeta(enginepaths.MetaDirForBranchRoot(filepath.Clean(clean)))
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return meta.lastHeldCheckpoint(settled)
}

// Check the last publication by ID before opening the manifest.
// A result may stay known after its checkpoint content is gone.
func (meta JobMeta) lastHeldCheckpoint(settled SettledCheckpoint) (string, error) {
	accepts := func(id string) bool { return settled == nil || settled(id) }
	id, laneID := strings.TrimSpace(meta.LastPublishedCheckpointID), ""
	seen := make(map[string]bool)
	for id != "" && !slices.Contains(meta.ReplacedCheckpointIDs, id) {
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
	// The comparison holds the view itself, so it waits for a capture that does.
	view, ok, err := branchView(ctx, stateRoot, root, soleUse)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("worker view unavailable for %s", root)
	}
	defer view.close(ctx, &err)
	return diffSincePublication(ctx, root, start, view)
}

func changesSincePublicationIn(ctx context.Context, stateRoot string, held HeldFolder, id string) (paths []layeredfs.PathChange, err error) {
	if held.root == "" {
		return nil, ErrBranchRetained
	}
	meta, err := ReadBranchMeta(stateRoot, held.root)
	if err != nil {
		return nil, err
	}
	_, start, err := meta.OpenPublication(stateRoot, id)
	if err != nil {
		return nil, err
	}
	view, ok, err := branchViewIn(ctx, stateRoot, held)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("worker view unavailable for %s", held.root)
	}
	defer view.close(ctx, &err)
	return diffSincePublication(ctx, held.root, start, view)
}

func diffSincePublication(ctx context.Context, root string, start checkpoint.Manifest, view *branchRead) (paths []layeredfs.PathChange, err error) {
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
