package jobstate

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/workerplacement"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
	"github.com/lycaon/lycaon/pkg/api"
)

// resolveWorkerWorkspace reports stored references that name nothing as damage, apart from a failed look-up.
func (reader Reader) resolveWorkerWorkspace(row db.WorkerJobs, task *api.WorkerTask) (damage, err error) {
	if !row.WorkspaceBaselineID.Valid && !row.WorkspaceOverlayID.Valid && !row.WorkspaceRelpath.Valid {
		return nil, nil
	}
	dataDir, err := reader.DataDir()
	if err != nil {
		return nil, err
	}
	if rel := db.StringFromNull(row.WorkspaceRelpath); rel != "" {
		if !BranchReferenceValid(rel) {
			damage = fmt.Errorf("invalid worker branch reference")
		} else if task.WorkspaceRoot, err = workerplacement.PhysicalFromLogical(dataDir, rel); err != nil {
			return nil, err
		}
	}
	var invalid error
	task.WorkspaceBaselinePath, invalid = workspacebaseline.Path(dataDir, db.StringFromNull(row.WorkspaceBaselineID))
	damage = errors.Join(damage, invalid)
	task.WorkspaceOverlayPath, invalid = workspacebaseline.Path(dataDir, db.StringFromNull(row.WorkspaceOverlayID))
	return errors.Join(damage, invalid), nil
}

// BranchReferenceValid reports whether a stored branch address can name a worker's tree.
func BranchReferenceValid(rel string) bool {
	return filepath.IsLocal(rel) && strings.HasPrefix(rel, enginepaths.WorkerBranchesDirName+"/") && !strings.Contains(rel, "\\")
}
