package workspace

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	pathpkg "path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
)

// SettleForRemoval settles a branch's runtime and keeps what only its tree holds. Reconciliation deletes
// a branch only after this; DestroyWorkerWorkspace takes the same steps itself. An error means that the
// tree stays.
func (m *Manager) SettleForRemoval(ctx context.Context, jobID, root string, unsealed *UnsealedBaseline) error {
	if _, err := m.SettleBranchRuntime(ctx, root); err != nil {
		return err
	}
	_, err := keepUnheldWork(ctx, m.keepingCoordinator, jobID, root, unsealed) //nolint:contextcheck // The shared private Git store opens once for the engine, not for this call.
	return err
}

// keepUnheldWork is the one condition for deleting a branch tree. A tree equal to its checkpoint may go;
// what differs goes to the recovery folder first, and its record is returned.
func keepUnheldWork(ctx context.Context, coordinator func() (*recovery.Coordinator, error), jobID, root string, unsealed *UnsealedBaseline) (*recovery.InterruptedWorkingRecord, error) {
	delta, err := treeDeltaOf(ctx, root)
	if err != nil {
		return nil, unresolvedRetention(jobID, jobID, root, err)
	}
	if delta.earlierFormat && unsealed != nil {
		delta.changed, delta.unlisted = changedSinceBaseline(ctx, root, delta.meta, *unsealed)
	} else if !delta.compared {
		return nil, nil
	}
	if delta.unlisted == nil {
		checkpointed, ok := loadCheckpointedFiles(root, delta.meta)
		if len(delta.changed) == 0 || (ok && checkpointed.hold(delta.changed)) {
			return nil, nil
		}
	}
	return keepTree(ctx, coordinator, jobID, root, delta)
}

// refuseUnheldWork is the condition for evicting a tree that is rebuilt from its checkpoint later. Work
// the checkpoint does not have would be missing from the rebuilt tree, so such a tree stays.
func refuseUnheldWork(ctx context.Context, root string) error {
	delta, err := treeDeltaOf(ctx, root)
	if err == nil {
		err = delta.unlisted
	}
	if err != nil {
		return fmt.Errorf("%w: compare the tree with its checkpoint: %w", ErrBranchRetained, err)
	}
	if !delta.compared {
		return nil
	}
	checkpointed, ok := loadCheckpointedFiles(root, delta.meta)
	if !ok {
		if len(delta.changed) == 0 {
			return nil
		}
		return fmt.Errorf("%w: no readable checkpoint holds the changes of the tree", ErrBranchRetained)
	}
	if !checkpointed.hold(delta.changed) || !checkpointed.rebuild(root, delta.meta, delta.changed) {
		return fmt.Errorf("%w: the tree is not what its checkpoint would rebuild", ErrBranchRetained)
	}
	return nil
}

// treeDelta is what a copied tree holds beyond its base.
type treeDelta struct {
	meta   JobMeta
	viewID string
	// compared is false for a tree that holds nothing of its own: an absent one, one no worker was given
	// or whose removal had begun, a mounted view, whose settlement keeps its work, and a tree of an
	// earlier format, whose result is its sealed overlay.
	compared bool
	// earlierFormat says that only the job's baseline could list the tree's changes.
	earlierFormat bool
	changed       []recovery.ChangedWorkingFile
	// unlisted says why the changes of a compared tree could not be listed.
	unlisted error
}

func treeDeltaOf(ctx context.Context, root string) (treeDelta, error) {
	if _, err := os.Lstat(root); errors.Is(err, os.ErrNotExist) {
		return treeDelta{}, nil
	} else if err != nil {
		return treeDelta{}, err
	}
	meta, err := LoadJobMeta(enginepaths.MetaDirForBranchRoot(root))
	if errors.Is(err, os.ErrNotExist) {
		return treeDelta{viewID: jobIDForBranch(root), earlierFormat: true}, nil
	}
	if err != nil {
		return treeDelta{}, fmt.Errorf("read the record of the branch: %w", err)
	}
	delta := treeDelta{meta: meta, viewID: strings.TrimSpace(meta.ViewID)}
	if delta.viewID == "" {
		delta.viewID = jobIDForBranch(root)
	}
	if !meta.SnapshotComplete || meta.PreparationKind == adapter.PreparationMounted {
		return delta, nil
	}
	if meta.SelectionReason == "" {
		delta.earlierFormat = true
		return delta, nil
	}
	delta.compared = true
	delta.changed, delta.unlisted = materializedChangedWorkingFiles(ctx, root)
	return delta, ctx.Err()
}

// checkpointedFiles is what a branch's checkpoints hold beyond the base of its tree.
type checkpointedFiles map[layeredfs.QualifiedPath]checkpoint.ManifestEntry

// loadCheckpointedFiles reads the branch's last checkpoint and, where that lists only what changed since
// an earlier checkpoint of the branch, that one too. ok is false without a readable checkpoint, which
// holds nothing.
func loadCheckpointedFiles(root string, meta JobMeta) (files checkpointedFiles, ok bool) {
	pending := []string{strings.TrimSpace(meta.LastPublishedCheckpointID)}
	if pending[0] == "" {
		return nil, false
	}
	files = checkpointedFiles{}
	seen := map[string]bool{}
	for _, base := range meta.ParentCheckpointIDs {
		seen[base] = true
	}
	for len(pending) > 0 {
		id := pending[0]
		pending = pending[1:]
		if seen[id] {
			continue
		}
		seen[id] = true
		storeDir := branchCheckpointStoreDir(root, meta, id)
		if storeDir == "" {
			return nil, false
		}
		store, err := checkpoint.NewStore(storeDir)
		if err != nil {
			return nil, false
		}
		manifest, err := store.LoadManifest(id)
		if err != nil {
			return nil, false
		}
		for _, entry := range manifest.Entries {
			if _, newer := files[entry.Path]; !newer {
				files[entry.Path] = entry
			}
		}
		pending = append(pending, manifest.ParentCheckpoints...)
	}
	return files, true
}

// hold reports that every changed file is checkpointed as it is now.
func (f checkpointedFiles) hold(changed []recovery.ChangedWorkingFile) bool {
	return !slices.ContainsFunc(changed, func(file recovery.ChangedWorkingFile) bool {
		entry, ok := f[file.Path]
		if !ok {
			return file.Source != "" || !f.deletesAbove(file.Path)
		}
		return !sameAsEntry(file.Source, entry)
	})
}

// deletesAbove reports that a directory above the path was deleted or replaced as a whole.
func (f checkpointedFiles) deletesAbove(path layeredfs.QualifiedPath) bool {
	for dir := pathpkg.Dir(path.Rel); dir != "." && dir != "/"; dir = pathpkg.Dir(dir) {
		if entry, ok := f[layeredfs.QualifiedPath{RootID: path.RootID, Rel: dir}]; ok && (entry.Deleted || entry.Kind != layeredfs.EntryDirectory) {
			return true
		}
	}
	return false
}

// rebuild reports that no checkpointed file was put back to its base since, which would undo that.
func (f checkpointedFiles) rebuild(root string, meta JobMeta, changed []recovery.ChangedWorkingFile) bool {
	layout, err := layoutFromJobMeta(meta)
	if err != nil {
		return false
	}
	dirs, err := branchTargetDirs(root, grantsForSources(layout.Roots))
	if err != nil {
		return false
	}
	listed := make(map[layeredfs.QualifiedPath]bool, len(changed))
	for _, file := range changed {
		listed[file.Path] = true
	}
	for path, entry := range f {
		if listed[path] || layeredfs.IsGitMetadataPath(path.Rel) {
			continue
		}
		abs := filepath.Join(dirs[path.RootID], filepath.FromSlash(path.Rel))
		present, err := entryInBranchTree(dirs[path.RootID], abs)
		if err != nil {
			return false
		}
		if !present {
			abs = ""
		}
		if !sameAsEntry(abs, entry) {
			return false
		}
	}
	return true
}

// sameAsEntry compares a file of the tree, or its absence, with a checkpoint's entry.
func sameAsEntry(source string, entry checkpoint.ManifestEntry) bool {
	absent := entry.Deleted || entry.Kind == layeredfs.EntryAbsent
	if source == "" || absent {
		return source == "" && absent
	}
	info, err := os.Lstat(source)
	if err != nil {
		return false
	}
	switch {
	case info.IsDir():
		return entry.Kind == layeredfs.EntryDirectory
	case info.Mode()&os.ModeSymlink != 0:
		target, err := os.Readlink(source)
		return err == nil && entry.Kind == layeredfs.EntrySymlink && target == entry.Final.LinkTarget
	case !info.Mode().IsRegular():
		// A special file has no bytes of its own.
		return true
	case entry.Kind != layeredfs.EntryRegular || info.Size() != entry.Final.Size || info.Mode().Perm() != entry.Final.Mode.Perm():
		return false
	}
	in, err := os.Open(source)
	if err != nil {
		return false
	}
	defer func() { _ = in.Close() }()
	sum := sha256.New()
	if _, err := io.Copy(sum, in); err != nil {
		return false
	}
	return hex.EncodeToString(sum.Sum(nil)) == entry.Final.SHA256
}

// materializedChangedWorkingFiles compares the tree with its base through a view of its own, so the
// answer depends on neither a view already released nor one opened for an earlier tree at this place.
func materializedChangedWorkingFiles(ctx context.Context, branchRoot string) ([]recovery.ChangedWorkingFile, error) {
	metaDir := enginepaths.MetaDirForBranchRoot(branchRoot)
	meta, err := LoadJobMeta(metaDir)
	if err != nil {
		return nil, err
	}
	parentLayers, _, err := openBranchParentLayers(ctx, nil, branchRoot, meta, "")
	if err != nil {
		return nil, err
	}
	layout, err := layoutFromJobMeta(meta)
	if err != nil {
		return nil, err
	}
	targets, err := branchTargetDirs(branchRoot, grantsForSources(layout.Roots))
	if err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp(metaDir, "compare-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	reader := adapter.NewEagerCopyAdapter()
	view, err := reader.Reopen(ctx, adapter.ReopenRequest{
		ViewID: filepath.Base(branchRoot) + "-" + filepath.Base(dir), RuntimeDir: dir, BackingDir: filepath.Join(dir, "backing"),
		StatManifestPath: enginepaths.StatManifestForBranchRoot(branchRoot), ParentLayers: parentLayers,
		WorkspaceDirs: targets, PristineDir: enginepaths.PristineTreeForBranchRoot(branchRoot),
	})
	if err != nil {
		return nil, err
	}
	defer reader.Forget(view.ViewID)
	changed, _, err := reader.ChangedPaths(ctx, view.ViewID)
	if err != nil {
		return nil, err
	}
	workspaces := make(map[string]string, len(view.Roots))
	for _, r := range view.Roots {
		workspaces[r.RootID] = r.WorkspacePath
	}
	out := make([]recovery.ChangedWorkingFile, 0, len(changed))
	for _, qp := range changed {
		abs := filepath.Join(workspaces[qp.RootID], filepath.FromSlash(qp.Rel))
		present, err := entryInBranchTree(workspaces[qp.RootID], abs)
		if err != nil {
			return nil, err
		}
		// A directory has no bytes to keep; its changed children are entries themselves.
		if info, err := os.Lstat(abs); present && err == nil && info.IsDir() {
			continue
		}
		if !present && reader.IsDirectoryBase(view.ViewID, qp) {
			continue
		}
		file := recovery.ChangedWorkingFile{Path: qp}
		if present {
			file.Source = abs
		}
		out = append(out, file)
	}
	return out, nil
}
