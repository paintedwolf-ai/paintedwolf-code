package workspace

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
)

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
	if len(changes.Paths) == 0 {
		return id, nil
	}
	id, err = PublishBranchCheckpoint(ctx, stateRoot, root)
	if err == nil && id == "" {
		err = fmt.Errorf("no publication for inherited changes in %s", root)
	}
	return id, err
}

func changesSincePublication(ctx context.Context, stateRoot, root, id string) (paths []layeredfs.QualifiedPath, err error) {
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
