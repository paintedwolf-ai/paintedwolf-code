package workspace

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/layeredfs/privategit"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/projectroot"
)

// MissingRepositoryError identifies a missing repository in an otherwise
// readable branch. The working files remain available for recovery.
type MissingRepositoryError struct {
	Folder     string
	Repository string
}

func (e *MissingRepositoryError) Error() string {
	return fmt.Sprintf("worker repository missing at %s", e.Repository)
}

func checkMaterializedGitDir(root, gitDir string) error {
	info, err := os.Lstat(gitDir)
	if errors.Is(err, os.ErrNotExist) {
		return &MissingRepositoryError{Folder: root, Repository: filepath.Dir(gitDir)}
	}
	if err != nil {
		return fmt.Errorf("%w: inspect %s: %w", recovery.ErrIncompleteCheckpoint, gitDir, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("%w: invalid repository at %s", recovery.ErrIncompleteCheckpoint, gitDir)
	}
	return nil
}

// A missing repository does not prevent opening the others. It does prevent
// replacing the last checkpoint or dismissing the branch as unchanged.
func checkMaterializedRepositories(root string, view *branchLayeredView) error {
	if view == nil || view.engine != nil {
		return nil
	}
	meta, err := LoadJobMeta(enginepaths.MetaDirForBranchRoot(root))
	if err != nil {
		return err
	}
	record, err := readMaterializedGitRecord(root)
	if err != nil {
		return err
	}
	check := func(id, path, rel, repo string) error {
		gitDir, err := recordedGitDir(root, path, rel, repo)
		if err != nil {
			return err
		}
		if metrics, ok := view.services.privateGit.RepoMetrics(id, repo); !ok || metrics.State != privategit.StateReady {
			return fmt.Errorf("%w: repository not adopted at %s", recovery.ErrIncompleteCheckpoint, gitDir)
		}
		return nil
	}
	for _, v := range record.Views {
		for _, repo := range v.Repos {
			if err := check(v.ViewID, v.WorktreeDir, v.WorktreeRel, repo.RepoRel); err != nil {
				return err
			}
		}
	}
	// Rebuilt branches may have no seed record. The previous publication
	// also covers repositories initialized after preparation.
	if meta.LastPublishedCheckpointID == "" {
		return nil
	}
	m, err := view.services.recovery.CheckpointStore().ReadManifest(meta.LastPublishedCheckpointID)
	if errors.Is(err, checkpoint.ErrCheckpointNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	checkRoot := func(id, repo string) error {
		runtimeID, rel := view.viewID, "."
		if len(meta.Roots) > 1 {
			var err error
			rel, err = projectroot.BranchDirForID(id)
			if err != nil {
				return err
			}
		}
		for _, r := range meta.Roots {
			if r.ID == id {
				if !r.IsPrimary {
					runtimeID = privategit.SecondaryViewID(view.viewID, id)
				}
				return check(runtimeID, root, rel, repo)
			}
		}
		return fmt.Errorf("%w: missing checkpoint root %s", recovery.ErrIncompleteCheckpoint, id)
	}
	for key, saved := range m.PrivateGit.Roots {
		if saved.Made {
			continue
		}
		id, repo, err := checkpoint.SplitRepositoryKey(key)
		if err != nil {
			return err
		}
		if err := checkRoot(id, repo); err != nil {
			return err
		}
	}
	if m.PrivateGit.HeadRef != "" || len(m.PrivateGit.Refs) != 0 {
		for _, r := range m.SelectedRoots {
			if r.IsPrimary || len(m.SelectedRoots) == 1 {
				return checkRoot(r.ID, ".")
			}
		}
		return fmt.Errorf("%w: checkpoint has no primary root", recovery.ErrIncompleteCheckpoint)
	}
	return nil
}
