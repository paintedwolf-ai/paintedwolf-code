package workspace

import (
	"context"
	"io"
	"maps"
	"slices"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/layeredfs/privategit"
)

// gitHold is what one checkpoint read of a view's repositories. Finish keeps the objects their refs add
// and exports those of the project's repositories beside the checkpoint's manifest, so that promotion
// needs neither the private repositories nor the view.
type gitHold struct {
	mgr                            *privategit.Manager
	viewID, checkpointID, storeDir string
	// core has the files of a mounted view. It is nil for a copied folder, which nothing holds.
	core *layeredfs.Core

	projects []projectRepository
	// taken has, by view, object files of the worker's repositories from before the hold.
	taken map[string]*privategit.TakenObjects
	made  []*privategit.MadeRepository
}

// projectRepository is a private copy of a repository the project has. key is empty for the primary root's own.
type projectRepository struct {
	key, viewID string
	git         *privategit.HeldGitState
}

// BeforeHold establishes the repositories, copies the objects of those the worker made in a mounted view,
// and reads the project's ones of a copied folder. With them read
// before the files, a program that still runs can leave files newer than its last commit, but no commit
// without its files.
func (h *gitHold) BeforeHold(ctx context.Context) error {
	for _, id := range h.views() {
		if err := h.mgr.EstablishRepositories(ctx, id); err != nil {
			return err
		}
	}
	if h.core != nil {
		return h.takeObjects(ctx)
	}
	return h.readProjects(ctx)
}

// Hold reads the rest. It starts no process: their number would decide how long writes are held.
func (h *gitHold) Hold(ctx context.Context, left []layeredfs.ChangeEntry) error {
	if h.core == nil {
		return h.readMade(ctx, privategit.MadeSource{Copied: adapter.CapturedRepositories(h.viewID)})
	}
	if err := h.readProjects(ctx); err != nil {
		return err
	}
	return h.readMade(ctx, heldRepositories(h.core, left))
}

// takeObjects copies what would take the longest during the hold: a clone can have any size.
func (h *gitHold) takeObjects(ctx context.Context) error {
	changes, err := gitChanges(h.core)
	if err != nil {
		return err
	}
	source := heldRepositories(h.core, changes)
	if source.LeftOut, err = leavesRepositoriesOut(); err != nil {
		return err
	}
	h.taken = map[string]*privategit.TakenObjects{}
	for _, id := range h.views() {
		if h.taken[id], err = h.mgr.TakeObjects(ctx, id, source); err != nil {
			return err
		}
	}
	return nil
}

// gitChanges lists the files below .git that a mounted view changed, without reading them.
func gitChanges(core *layeredfs.Core) ([]layeredfs.ChangeEntry, error) {
	changes, err := core.EnumerateChangesReading(true, func(string) bool { return false })
	return slices.DeleteFunc(changes, func(change layeredfs.ChangeEntry) bool {
		return !layeredfs.IsGitMetadataPath(change.Path.Rel)
	}), err
}

// heldRepositories gives the files below .git that a mounted view changed.
func heldRepositories(core *layeredfs.Core, changes []layeredfs.ChangeEntry) privategit.MadeSource {
	return privategit.MadeSource{Held: changes, Open: func(entry layeredfs.ChangeEntry) (io.ReadCloser, error) {
		return core.OpenBackingReader(entry.NodeID, entry.Generation)
	}}
}

func (h *gitHold) close() {
	for _, repository := range h.projects {
		repository.git.Close()
	}
	for _, repository := range h.made {
		repository.Close()
	}
	for _, objects := range h.taken {
		objects.Close()
	}
	h.projects, h.made, h.taken = nil, nil, nil
}

func (h *gitHold) views() []string {
	return append([]string{h.viewID}, h.mgr.SecondaryViews(h.viewID)...)
}

// readProjects reads the repositories that the project has too.
func (h *gitHold) readProjects(ctx context.Context) error {
	for _, id := range h.views() {
		found, err := h.mgr.CheckpointRepositories(id)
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
		source.Taken = h.taken[id]
		found, err := h.mgr.MadeRepositories(ctx, id, source, false)
		if err != nil {
			return err
		}
		h.made = append(h.made, found...)
	}
	return nil
}

// Finish gives the repositories up.
func (h *gitHold) Finish(ctx context.Context, keep bool) (checkpoint.PrivateGitSnapshot, error) {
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
		stashes := checkpointStashes(state.Stashes)
		staged := checkpointIndex(state.StagedIndex)
		if repository.key == "" {
			snapshot.HeadRef, snapshot.Refs = state.HeadSymbolic, state.Refs
			snapshot.Stashes, snapshot.StagedIndex, snapshot.StagedIndexSet = stashes, staged, state.StagedIndexSet
		} else {
			roots[repository.key] = checkpoint.RootGitRefs{
				HeadRef: state.HeadSymbolic, Refs: state.Refs,
				Stashes: stashes, StagedIndex: staged, StagedIndexSet: state.StagedIndexSet,
			}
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

func checkpointStashes(in []privategit.StashEntry) []checkpoint.GitStashEntry {
	if len(in) == 0 {
		return nil
	}
	out := make([]checkpoint.GitStashEntry, len(in))
	for i, s := range in {
		out[i] = checkpoint.GitStashEntry{OID: s.OID, Message: s.Message}
	}
	return out
}

func checkpointIndex(in []privategit.IndexEntry) []checkpoint.GitIndexEntry {
	if len(in) == 0 {
		return nil
	}
	out := make([]checkpoint.GitIndexEntry, len(in))
	for i, e := range in {
		out[i] = checkpoint.GitIndexEntry{Mode: e.Mode, OID: e.OID, Stage: e.Stage, Path: e.Path}
	}
	return out
}
