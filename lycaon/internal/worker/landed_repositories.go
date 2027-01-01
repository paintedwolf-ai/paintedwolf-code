package worker

import (
	"context"
	"fmt"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

// keepRepositories saves the repositories that the landing cannot import, and notes what it has to say.
func (tx *promoteTransaction) keepRepositories(ctx context.Context, bound *boundCheckpointPlan, task *api.WorkerTask, roots map[string]string, record *checkpoint.PromotionJournalRecord) error {
	manifest := bound.effectiveManifest()
	name := repositoryNames(manifest)
	said := guidance.WorkerRepositories{Landed: true, Folder: workspace.LastingFolder(task.WorkspaceRoot), Unsaved: unsavedRepositories(manifest, name)}
	for _, missing := range record.MissingCommits {
		said.Missing = append(said.Missing, guidance.MissingCommit{Repository: name(missing.Repository), Commit: missing.Commit})
	}
	without, err := manifest.PrivateGit.WithoutProject(roots)
	if err != nil {
		return err
	}
	if len(without) != 0 {
		if bound.coordinator == nil {
			return fmt.Errorf("worker %s: no recovery folder for the repositories it made", task.ID)
		}
		kept, remove, err := bound.coordinator.KeepRepositories(ctx, manifest, task.ID, roots)
		if err != nil {
			return err
		}
		tx.removeKept = remove
		for _, repository := range kept {
			said.Kept = append(said.Kept, guidance.KeptRepository{Path: name(repository.Path), Folder: repository.Folder})
		}
	}
	tx.repositories = said
	return nil
}

// sayRepositories adds to a committed landing where the commits are that did not come with the files.
func sayRepositories(ctx context.Context, out *api.WorkerMergeResult, tx *promoteTransaction) {
	text, err := guidance.RenderWorkerRepositories(ctx, tx.repositories)
	if err != nil {
		workerWorkspaceLog.Warn("a landing could not say where commits are", "job_id", out.JobID, "error", err)
	}
	out.Repositories = text
}

// resultRepositories is what a round's checkpoint says of repositories that the project does not have. No
// failure here keeps the round from completing.
func resultRepositories(ctx context.Context, task *api.WorkerTask, checkpointID string) string {
	if checkpointID == "" {
		return ""
	}
	said, err := readResultRepositories(task, checkpointID)
	if err != nil {
		workerWorkspaceLog.Warn("the repositories of a result could not be read", "job_id", task.ID, "error", err)
		said = guidance.WorkerRepositories{Unread: true}
	}
	text, err := guidance.RenderWorkerRepositories(ctx, said)
	if err != nil {
		workerWorkspaceLog.Warn("a result could not say where commits are", "job_id", task.ID, "error", err)
	}
	return text
}

func readResultRepositories(task *api.WorkerTask, checkpointID string) (guidance.WorkerRepositories, error) {
	// The task names this checkpoint only after the round is recorded as complete.
	meta, err := workspace.ReadBranchMeta(task.WorkspaceStateRoot, task.WorkspaceRoot)
	if err != nil {
		return guidance.WorkerRepositories{}, err
	}
	_, manifest, err := meta.OpenPublication(task.WorkspaceStateRoot, checkpointID)
	if err != nil {
		return guidance.WorkerRepositories{}, err
	}
	name := repositoryNames(manifest)
	said := guidance.WorkerRepositories{Folder: workspace.LastingFolder(task.WorkspaceRoot), Unsaved: unsavedRepositories(manifest, name)}
	for _, key := range manifest.PrivateGit.MadeRepositories() {
		rootID, rel, err := checkpoint.SplitRepositoryKey(key)
		if err != nil {
			return guidance.WorkerRepositories{}, err
		}
		said.Kept = append(said.Kept, guidance.KeptRepository{Path: name(layeredfs.QualifiedPath{RootID: rootID, Rel: rel})})
	}
	return said, nil
}

func unsavedRepositories(manifest checkpoint.Manifest, name func(layeredfs.QualifiedPath) string) []guidance.UnsavedRepository {
	var out []guidance.UnsavedRepository
	for _, unsaved := range manifest.PrivateGit.Unsaved {
		out = append(out, guidance.UnsavedRepository{Path: name(unsaved.Path), Reason: unsaved.Reason})
	}
	return out
}

// repositoryNames names a repository as the worker saw it: below its root, and with several roots below
// the root's folder.
func repositoryNames(manifest checkpoint.Manifest) func(layeredfs.QualifiedPath) string {
	return func(at layeredfs.QualifiedPath) string {
		if len(manifest.SelectedRoots) > 1 {
			for _, root := range manifest.SelectedRoots {
				if root.ID == at.RootID {
					return filepath.ToSlash(filepath.Join(root.Label, filepath.FromSlash(at.Rel)))
				}
			}
		}
		return at.Rel
	}
}
