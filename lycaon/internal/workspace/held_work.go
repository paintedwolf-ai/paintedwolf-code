package workspace

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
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
// a branch only after this; DestroyWorkerWorkspace takes the same steps itself.
func (m *Manager) SettleForRemoval(ctx context.Context, jobID, root string) error {
	if _, err := m.SettleBranchRuntime(ctx, root); err != nil {
		return err
	}
	return m.keepUnheldWork(ctx, jobID, root) //nolint:contextcheck // The shared private Git store opens once for the engine, not for this call.
}

// keepUnheldWork is the condition for deleting a branch tree. A tree equal to its checkpoint may go;
// what differs goes to the recovery folder first. An error means that the tree has to stay.
func (m *Manager) keepUnheldWork(ctx context.Context, jobID, root string) error {
	delta, err := treeDeltaOf(ctx, root)
	if err != nil {
		return unresolvedRetention(jobID, jobID, root, err)
	}
	if !delta.compared {
		return nil
	}
	if delta.unlisted == nil {
		held, err := heldByCheckpoint(root, delta.changed)
		if err != nil {
			return unresolvedRetention(jobID, jobID, root, err)
		}
		if held {
			return nil
		}
	}
	_, err = m.keepTree(ctx, StoppedBranch{JobID: jobID, Root: root}, delta.viewID, delta.changed, delta.unlisted)
	return err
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
	held, err := heldByCheckpoint(root, delta.changed)
	if err != nil {
		return fmt.Errorf("%w: compare the tree with its checkpoint: %w", ErrBranchRetained, err)
	}
	if !held {
		return fmt.Errorf("%w: the tree holds changes its checkpoint does not", ErrBranchRetained)
	}
	return nil
}

// treeDelta is what a copied tree holds beyond its base.
type treeDelta struct {
	viewID string
	// compared is false for a tree that holds nothing of its own: an absent one, one no worker was given
	// or whose removal had begun, a mounted view, whose settlement keeps its work, and a tree of an
	// earlier format, whose result is its sealed overlay.
	compared bool
	changed  []recovery.ChangedWorkingFile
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
		return treeDelta{}, nil
	}
	if err != nil {
		return treeDelta{}, fmt.Errorf("read the record of the branch: %w", err)
	}
	if !meta.SnapshotComplete || meta.PreparationKind == adapter.PreparationMounted || meta.SelectionReason == "" {
		return treeDelta{}, nil
	}
	delta := treeDelta{viewID: strings.TrimSpace(meta.ViewID), compared: true}
	if delta.viewID == "" {
		delta.viewID = jobIDForBranch(root)
	}
	delta.changed, delta.unlisted = materializedChangedWorkingFiles(ctx, root)
	return delta, ctx.Err()
}

// heldByCheckpoint reports that the branch's last checkpoint has every changed file as it is now.
func heldByCheckpoint(root string, changed []recovery.ChangedWorkingFile) (bool, error) {
	if len(changed) == 0 {
		return true, nil
	}
	storeDir, checkpointID, ok := BranchCheckpoint(root)
	if !ok {
		return false, nil
	}
	store, err := checkpoint.NewStore(storeDir)
	if err != nil {
		return false, err
	}
	manifest, err := store.LoadManifest(checkpointID)
	if err != nil {
		// A checkpoint that cannot be read holds nothing.
		return false, nil //nolint:nilerr // The caller then keeps the work itself.
	}
	entries := make(map[layeredfs.QualifiedPath]checkpoint.ManifestEntry, len(manifest.Entries))
	for _, entry := range manifest.Entries {
		entries[entry.Path] = entry
	}
	return !slices.ContainsFunc(changed, func(file recovery.ChangedWorkingFile) bool {
		entry, ok := entries[file.Path]
		return !ok || !sameAsEntry(file, entry)
	}), nil
}

func sameAsEntry(file recovery.ChangedWorkingFile, entry checkpoint.ManifestEntry) bool {
	if file.Source == "" {
		return entry.Deleted
	}
	if entry.Deleted {
		return false
	}
	info, err := os.Lstat(file.Source)
	if err != nil {
		return false
	}
	if info.Mode()&os.ModeSymlink != 0 {
		target, err := os.Readlink(file.Source)
		return err == nil && entry.Kind == layeredfs.EntrySymlink && target == entry.Final.LinkTarget
	}
	if !info.Mode().IsRegular() {
		return true
	}
	if entry.Kind != layeredfs.EntryRegular || info.Size() != entry.Final.Size || info.Mode().Perm() != entry.Final.Mode.Perm() {
		return false
	}
	in, err := os.Open(file.Source)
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
