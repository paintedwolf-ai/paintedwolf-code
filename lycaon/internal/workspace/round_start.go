package workspace

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/layeredfs/consumer"
)

// RoundStart names the bytes the next job inherits. A publication can
// predate surviving edits, so seal those before binding a new round.
func RoundStart(ctx context.Context, root string) (string, error) {
	_, id, err := ReadBranchCheckpoint(root)
	if err != nil {
		return "", err
	}
	changes, err := InspectBranch(ctx, root, SettleBranch, BranchEvidence{StartCheckpointID: id})
	if err != nil {
		return "", err
	}
	if len(changes.Paths) == 0 {
		return id, nil
	}
	id, err = PublishBranchCheckpoint(ctx, root)
	if err == nil && id == "" {
		err = fmt.Errorf("no publication for inherited changes in %s", root)
	}
	return id, err
}

func changesSincePublication(ctx context.Context, root, id string) (paths []string, err error) {
	meta, err := LoadJobMeta(enginepaths.MetaDirForBranchRoot(root))
	if err != nil {
		return nil, err
	}
	dir, err := branchCheckpointStoreDir(root, meta, id)
	if err != nil {
		return nil, err
	}
	if dir == "" {
		return nil, checkpoint.ErrCheckpointNotFound
	}
	store, err := checkpoint.NewStore(dir)
	if err != nil {
		return nil, err
	}
	start, err := store.LoadManifest(id)
	if err != nil {
		return nil, err
	}
	view, ok, err := branchView(ctx, root)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("worker view unavailable for %s", root)
	}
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
	for _, path := range delta {
		if consumer.IsInternalStoragePath(path.Rel) {
			continue
		}
		p := path.Rel
		if len(view.Roots) > 1 {
			p = path.RootID + "/" + p
		}
		paths = append(paths, p)
	}
	slices.Sort(paths)
	return paths, nil
}
