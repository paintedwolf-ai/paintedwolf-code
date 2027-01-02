package jobstate

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/workerplacement"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
	"github.com/lycaon/lycaon/pkg/api"
)

func (reader Reader) resolveWorkerWorkspace(row db.WorkerJobs, task *api.WorkerTask) error {
	if !row.WorkspaceBaselineID.Valid && !row.WorkspaceOverlayID.Valid && !row.WorkspaceRelpath.Valid {
		return nil
	}
	dataDir, err := reader.DataDir()
	if err != nil {
		return err
	}
	baseline, err := workspacebaseline.Path(dataDir, db.StringFromNull(row.WorkspaceBaselineID))
	if err != nil {
		return fmt.Errorf("%w: %w", db.ErrDamaged, err)
	}
	overlay, err := workspacebaseline.Path(dataDir, db.StringFromNull(row.WorkspaceOverlayID))
	if err != nil {
		return fmt.Errorf("%w: %w", db.ErrDamaged, err)
	}
	if rel := db.StringFromNull(row.WorkspaceRelpath); rel != "" {
		if !filepath.IsLocal(rel) || !strings.HasPrefix(rel, enginepaths.WorkerBranchesDirName+"/") || strings.Contains(rel, "\\") {
			return fmt.Errorf("%w: invalid worker branch reference", db.ErrDamaged)
		}
		root, err := workerplacement.PhysicalFromLogical(dataDir, rel)
		if err != nil {
			return err
		}
		task.WorkspaceStateRoot = dataDir
		task.WorkspaceRoot = root
	}
	task.WorkspaceBaselinePath, task.WorkspaceOverlayPath = baseline, overlay
	return nil
}
