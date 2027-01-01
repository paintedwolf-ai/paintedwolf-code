package workspace

import (
	"context"
	"maps"

	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/layeredfs/privategit"
)

// gitHold is what one checkpoint read of a view's repositories. finish keeps the objects their refs add
// and exports those of the project's repositories beside the checkpoint's manifest, so that promotion
// needs neither the private repositories nor the view.
type gitHold struct {
	mgr                            *privategit.Manager
	viewID, checkpointID, storeDir string

	projects []projectRepository
	made     []*privategit.MadeRepository
}

// projectRepository is a private copy of a repository the project has. key is empty for the primary root's own.
type projectRepository struct {
	key, viewID string
	git         *privategit.HeldGitState
}

func (h *gitHold) close() {
	for _, repository := range h.projects {
		repository.git.Close()
	}
	for _, repository := range h.made {
		repository.Close()
	}
	h.projects, h.made = nil, nil
}

func (h *gitHold) views() []string {
	return append([]string{h.viewID}, h.mgr.SecondaryViews(h.viewID)...)
}

// readProjects reads the repositories that the project has too.
func (h *gitHold) readProjects(ctx context.Context) error {
	for _, id := range h.views() {
		found, err := h.mgr.CheckpointRepositories(ctx, id)
		if err != nil {
			return err
		}
		for _, at := range found {
			git, err := h.mgr.ReadCheckpointGitState(ctx, id, at.Rel, h.checkpointID)
			if err != nil {
				return err
			}
			repository := projectRepository{viewID: id, git: git}
			if id != h.viewID || at.Rel != "." {
				repository.key = checkpoint.RepositoryKey(at.RootID, at.Rel)
			}
			h.projects = append(h.projects, repository)
		}
	}
	return nil
}

// readMade reads the repositories that only the worker has.
func (h *gitHold) readMade(ctx context.Context, source privategit.MadeSource) error {
	leftOut, err := leavesRepositoriesOut()
	if err != nil {
		return err
	}
	source.LeftOut = leftOut
	for _, id := range h.views() {
		found, err := h.mgr.MadeRepositories(ctx, id, source, false)
		if err != nil {
			return err
		}
		h.made = append(h.made, found...)
	}
	return nil
}

func (h *gitHold) finish(ctx context.Context, keep bool) (checkpoint.PrivateGitSnapshot, error) {
	defer h.close()
	snapshot := checkpoint.PrivateGitSnapshot{}
	if !keep {
		return snapshot, nil
	}
	roots := map[string]checkpoint.RootGitRefs{}
	for _, repository := range h.projects {
		state, err := repository.git.Retain(ctx)
		if err != nil {
			return checkpoint.PrivateGitSnapshot{}, err
		}
		if err := h.mgr.ExportCheckpointObjects(ctx, repository.viewID, state, checkpoint.CheckpointGitObjectsDir(h.storeDir, h.checkpointID, repository.key)); err != nil {
			return checkpoint.PrivateGitSnapshot{}, err
		}
		maps.Copy(state.Refs, state.Tags)
		if repository.key == "" {
			snapshot.HeadRef, snapshot.Refs = state.HeadSymbolic, state.Refs
		} else {
			roots[repository.key] = checkpoint.RootGitRefs{HeadRef: state.HeadSymbolic, Refs: state.Refs}
		}
		if state.DetachedHead && state.HeadOID != "" {
			state.Refs[checkpoint.DetachedHeadRef] = state.HeadOID
		}
		snapshot.RetainedObjects = append(snapshot.RetainedObjects, state.Artifact.ReachableOIDs...)
	}
	for _, repository := range h.made {
		reachable, err := repository.Retain(ctx, h.mgr, h.checkpointID)
		if err != nil {
			return checkpoint.PrivateGitSnapshot{}, err
		}
		if repository.Unsaved != "" {
			snapshot.Unsaved = append(snapshot.Unsaved, checkpoint.UnsavedRepository{Path: repository.Path, Reason: string(repository.Unsaved)})
			continue
		}
		roots[checkpoint.RepositoryKey(repository.Path.RootID, repository.Path.Rel)] = checkpoint.RootGitRefs{Made: true, HeadRef: repository.Head, Refs: repository.Refs}
		snapshot.RetainedObjects = append(snapshot.RetainedObjects, reachable...)
	}
	if len(roots) != 0 {
		snapshot.Roots = roots
	}
	return snapshot, nil
}
