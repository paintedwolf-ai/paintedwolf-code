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
		return err
	}
	overlay, err := workspacebaseline.Path(dataDir, db.StringFromNull(row.WorkspaceOverlayID))
	if err != nil {
		return err
	}
	var root string
	if rel := db.StringFromNull(row.WorkspaceRelpath); rel != "" {
		if filepath.ToSlash(filepath.Clean(rel)) != rel || !filepath.IsLocal(rel) || !strings.HasPrefix(rel, enginepaths.WorkerBranchesDirName+"/") || strings.Contains(rel, "\\") {
			return fmt.Errorf("%w: invalid worker branch reference", db.ErrDamaged)
		}
		root, err = workerplacement.PhysicalFromLogical(dataDir, rel)
		if err != nil {
			return err
		}
		task.WorkspaceStateRoot = dataDir
	}
	task.WorkspaceBaselinePath, task.WorkspaceOverlayPath, task.WorkspaceRoot = baseline, overlay, root
	return nil
}

// BranchRoot resolves a stored worker branch relpath to its physical directory.
func (reader Reader) BranchRoot(relpath string) (string, error) {
	rel := strings.TrimSpace(relpath)
	if rel == "" {
		return "", nil
	}
	if !filepath.IsLocal(rel) || !strings.HasPrefix(rel, enginepaths.WorkerBranchesDirName+"/") || strings.Contains(rel, "\\") {
		return "", fmt.Errorf("%w: invalid worker branch reference", db.ErrDamaged)
	}
	dataDir, err := reader.DataDir()
	if err != nil {
		return "", err
	}
	return workerplacement.PhysicalFromLogical(dataDir, rel)
}
