package backup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/workerplacement"
	"github.com/lycaon/lycaon/internal/workspace"
)

const branchLayoutFile = "/state.json"

// placedLayout reads the layout record of a branch on another volume. The record beside the tree
// names its last checkpoint; the one in the state folder never does. While the volume cannot be
// read, the worker's journal names it instead.
func placedLayout(configDir, branchRel string, branch workerplacement.PlacedBranch) (workspace.JobMeta, error) {
	if branch.Available {
		return workspace.LoadJobMeta(enginepaths.MetaDirForBranchRoot(branch.Root))
	}
	meta, err := workspace.LoadJobMeta(enginepaths.MetaDirForBranchRoot(filepath.Join(configDir, filepath.FromSlash(branchRel))))
	if err != nil {
		return workspace.JobMeta{}, err
	}
	journal, err := recovery.ReadWorkerJournal(enginepaths.WorkerRecoveryStateUnder(configDir), branch.JobID)
	if errors.Is(err, os.ErrNotExist) {
		return meta, nil
	}
	if err != nil {
		return workspace.JobMeta{}, err
	}
	meta.LastPublishedCheckpointID = journal.LastPublishedCheckpointID
	return meta, nil
}

// capturePlacedLayouts gives the archive the layout record of each unsealed branch on another
// volume under its logical address, the only place a restored branch is looked up.
func capturePlacedLayouts(ctx context.Context, configDir, tmpDir string, database db.DBTX, files map[string]archiveSource) error {
	branches, err := unsealedBranches(ctx, database)
	if err != nil {
		return err
	}
	for _, branch := range branches {
		placed, ok, err := workerplacement.LookupBranch(configDir, branch.root)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		meta, err := placedLayout(configDir, branch.root, placed)
		if err != nil {
			return fmt.Errorf("%w: placed worker layout %s: %w", ErrCaptureIncomplete, branch.root, err)
		}
		if err := replaceLayout(tmpDir, branch.root, meta, files); err != nil {
			return err
		}
	}
	return nil
}

// describeMountedTrees marks each retained tree read through a mounted view as the plain copy the
// archive holds. A restored record that still names a view makes startup treat the tree as a lost
// mount and rebuild it from an older checkpoint.
func describeMountedTrees(configDir, tmpDir string, files map[string]archiveSource, branches branchCapture) error {
	for root := range branches.roots {
		source, ok := files[root+enginepaths.JobMetaDirSuffix+branchLayoutFile]
		if !ok {
			continue
		}
		raw, err := os.ReadFile(source.path)
		if err != nil {
			return fmt.Errorf("%w: worker layout %s: %w", ErrCaptureIncomplete, root, err)
		}
		var view struct {
			PreparationKind  adapter.PreparationKind `json:"preparation_kind"`
			SnapshotComplete bool                    `json:"snapshot_complete"`
		}
		if json.Unmarshal(raw, &view) != nil || view.PreparationKind != adapter.PreparationMounted || !view.SnapshotComplete {
			continue
		}
		physical, err := workerplacement.PhysicalFromLogical(configDir, root)
		if err != nil {
			return err
		}
		if err := workspace.RefuseMountedBranch(physical); err == nil {
			return fmt.Errorf("%w: the view of worker tree %s is not mounted", ErrCaptureIncomplete, root)
		} else if !errors.Is(err, workspace.ErrBranchMounted) {
			return fmt.Errorf("%w: worker tree %s: %w", ErrCaptureIncomplete, root, err)
		}
		meta, err := workspace.LoadJobMeta(filepath.Dir(source.path))
		if err != nil {
			return fmt.Errorf("%w: worker layout %s: %w", ErrCaptureIncomplete, root, err)
		}
		if err := replaceLayout(tmpDir, root, meta.AsPlainTree(), files); err != nil {
			return err
		}
	}
	return nil
}

func replaceLayout(tmpDir, root string, meta workspace.JobMeta, files map[string]archiveSource) error {
	rel := root + enginepaths.JobMetaDirSuffix
	dir := filepath.Join(tmpDir, "layouts", filepath.FromSlash(rel))
	if err := workspace.WriteJobMeta(dir, meta); err != nil {
		return fmt.Errorf("backup: write worker layout %s: %w", root, err)
	}
	files[rel+branchLayoutFile] = archiveSource{path: dir + branchLayoutFile, kind: fileKindRegular, mode: fileMode}
	return nil
}
