package jobstate

import (
	"errors"
	"path"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/workeridentity"
	"github.com/lycaon/lycaon/internal/workerplacement"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
	"github.com/lycaon/lycaon/pkg/api"
)

// resolveWorkerWorkspace reports stored references that name nothing as damage, apart from a failed
// look-up. Without its scope nobody knows whether a folder holds a worker's changes, so the task
// does not name it.
func (reader Reader) resolveWorkerWorkspace(row db.WorkerJobs, task *api.WorkerTask, scopeKnown bool) (damage, err error) {
	if !row.WorkspaceBaselineID.Valid && !row.WorkspaceOverlayID.Valid && !row.WorkspaceRelpath.Valid {
		return nil, nil
	}
	dataDir, err := reader.DataDir()
	if err != nil {
		return nil, err
	}
	if rel := db.StringFromNull(row.WorkspaceRelpath); rel != "" {
		if !namesOwnBranch(rel, task) {
			damage = errors.New("invalid worker branch reference")
		} else if scopeKnown {
			if task.WorkspaceRoot, err = workerplacement.PhysicalFromLogical(dataDir, rel); err != nil {
				return nil, err
			}
		}
	}
	var invalid error
	task.WorkspaceBaselinePath, invalid = workspacebaseline.Path(dataDir, db.StringFromNull(row.WorkspaceBaselineID))
	damage = errors.Join(damage, invalid)
	task.WorkspaceOverlayPath, invalid = workspacebaseline.Path(dataDir, db.StringFromNull(row.WorkspaceOverlayID))
	return errors.Join(damage, invalid), nil
}

// namesOwnBranch reports whether a stored address is that of the job's own branch or of a lane of
// its worker.
func namesOwnBranch(rel string, task *api.WorkerTask) bool {
	parts := strings.Split(rel, "/")
	if len(parts) != 3 || parts[0] != enginepaths.WorkerBranchesDirName || !filepath.IsLocal(rel) || path.Clean(rel) != rel || strings.Contains(rel, "\\") {
		return false
	}
	return parts[2] == task.ID || workeridentity.IsLane(task.WorkerRecordID, parts[2])
}
