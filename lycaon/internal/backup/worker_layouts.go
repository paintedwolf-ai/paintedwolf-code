package backup

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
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

func replaceLayout(tmpDir, root string, meta workspace.JobMeta, files map[string]archiveSource) error {
	rel := root + enginepaths.JobMetaDirSuffix
	dir := filepath.Join(tmpDir, "layouts", filepath.FromSlash(rel))
	if err := workspace.WriteJobMeta(dir, meta); err != nil {
		return fmt.Errorf("backup: write worker layout %s: %w", root, err)
	}
	files[rel+branchLayoutFile] = archiveSource{path: dir + branchLayoutFile, kind: fileKindRegular, mode: fileMode}
	return nil
}
