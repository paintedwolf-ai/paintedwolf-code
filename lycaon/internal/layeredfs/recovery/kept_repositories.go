package recovery

import (
	"context"
	"path"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
)

// KeptRepository is a bare repository in the recovery folder with the commits of one that the worker had
// at Path and the project does not.
type KeptRepository struct {
	Path   layeredfs.QualifiedPath
	Folder string
}

// KeepRepositories puts the repositories of m that no landing can import into the recovery folder, which
// keeps them as long as any other recovered work. remove takes them back if the landing fails.
func (c *Coordinator) KeepRepositories(ctx context.Context, m checkpoint.Manifest, jobID string, roots map[string]string) (kept []KeptRepository, remove func() error, err error) {
	remove = func() error { return nil }
	keys, err := m.PrivateGit.WithoutProject(roots)
	if err != nil || len(keys) == 0 {
		return nil, remove, err
	}
	// The round's own record is about work that did not land.
	viewID := "landing-" + m.CheckpointID
	var total int64
	rec, err := preserveInQuarantine(c, InterruptedWorkingRecord{
		WorkerID: m.WorkerID, RoundID: RoundID("landing-" + jobID), ViewID: viewID, BaseCheckpointID: m.CheckpointID,
		InterruptedPhase: PhaseRefImport, Diagnostic: "repositories that the project does not have",
	}, func(staging string) (salvagedWork, error) {
		work := salvagedWork{op: "land"}
		for _, key := range keys {
			at, name, err := keptRepositoryName(key, roots)
			if err != nil {
				return salvagedWork{}, err
			}
			saved := m.PrivateGit.Roots[key]
			built, done, err := c.cfg.GitManager.BuildRepository(ctx, saved.HeadRef, saved.Refs, false)
			if err != nil {
				return salvagedWork{}, err
			}
			written, err := copyWorkingTree(built, filepath.Join(staging, name))
			done()
			total += written
			if err != nil {
				return salvagedWork{}, err
			}
			work.paths = append(work.paths, at)
		}
		work.bytes = total
		return work, nil
	})
	if err != nil {
		return nil, remove, err
	}
	for _, key := range keys {
		at, name, err := keptRepositoryName(key, roots)
		if err != nil {
			return nil, remove, err
		}
		kept = append(kept, KeptRepository{Path: at, Folder: filepath.Join(rec.QuarantineDir, name)})
	}
	return kept, func() error { return c.discardInterruptedCopies(m.WorkerID, viewID) }, nil
}

// keptRepositoryName is where a repository lies in a quarantine. Git names a clone by the last part.
func keptRepositoryName(key string, roots map[string]string) (layeredfs.QualifiedPath, string, error) {
	rootID, rel, err := checkpoint.SplitRepositoryKey(key)
	if err != nil {
		return layeredfs.QualifiedPath{}, "", err
	}
	name := path.Base(rel)
	if rel == "." {
		name = filepath.Base(roots[rootID])
	}
	return layeredfs.QualifiedPath{RootID: rootID, Rel: rel}, filepath.Join(repositoriesDirName, checkpoint.RepositoryDirName(key), name+".git"), nil
}
