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
	"github.com/lycaon/lycaon/internal/sandbox"
)

// SettleForRemoval settles a branch's runtime and keeps what only its tree holds. Reconciliation deletes
// a branch only with this consent; it drops no retention, so what names a checkpoint now names it later.
func (m *Manager) SettleForRemoval(ctx context.Context, hold *BranchHold, unsealed *UnsealedBaseline) (RemovalConsent, error) {
	if _, err := m.SettleBranchRuntime(ctx, hold.Root()); err != nil {
		return RemovalConsent{}, err
	}
	return m.workKeeper().keepUnheldWork(ctx, hold, branchRemoval{unsealed: unsealed})
}

// workKeeper checks a tree before it is deleted, and moves what nothing else holds to the recovery folder.
type workKeeper struct {
	coordinator func() (*recovery.Coordinator, error)
	moved       WorkMoved
	// releases is false for a manager without a state folder, which has no retention to drop.
	releases bool
}

func (m *Manager) workKeeper() workKeeper {
	return workKeeper{coordinator: m.keepingCoordinator, moved: m.workMoved, releases: strings.TrimSpace(m.branchRoot) != ""}
}

// branchRemoval is a tree about to be deleted and what goes with it.
type branchRemoval struct {
	unsealed *UnsealedBaseline
	// releases says that the branch's retention is dropped too, so its checkpoint may lose its content.
	releases bool
	// decided is the checkpoint that was landed or rejected. A later one of the branch was not.
	decided string
	// recovered hears of work that went to the recovery folder. Its error keeps the branch.
	recovered func(*recovery.InterruptedWorkingRecord) error
}

func (k workKeeper) report(ctx context.Context, name string, removal branchRemoval, record *recovery.InterruptedWorkingRecord) error {
	if record == nil {
		return nil
	}
	if err := k.moved(ctx, name, record); err != nil {
		return err
	}
	return removal.report(record)
}

func (r branchRemoval) report(record *recovery.InterruptedWorkingRecord) error {
	if record == nil || r.recovered == nil {
		return nil
	}
	return r.recovered(record)
}

func (r branchRemoval) decidedOn(meta JobMeta) bool {
	last := strings.TrimSpace(meta.LastPublishedCheckpointID)
	return last != "" && last == r.decided
}

// keepUnheldWork is the one condition for deleting a branch tree. A tree equal to a checkpoint that
// stays may go; what differs, or would go with its checkpoint, goes to the recovery folder first.
func (k workKeeper) keepUnheldWork(ctx context.Context, hold *BranchHold, removal branchRemoval) (RemovalConsent, error) {
	return checkedRemoval(ctx, hold, func(root string) error { return k.keepWorkOf(ctx, root, removal) })
}

func (k workKeeper) keepWorkOf(ctx context.Context, root string, removal branchRemoval) error {
	name := jobIDForBranch(root)
	delta, err := treeDeltaOf(ctx, root)
	if err != nil {
		return unresolvedRetention(name, name, root, err)
	}
	if delta.earlierFormat && removal.unsealed != nil {
		delta.compared = true
		delta.changed, delta.unlisted = changedSinceBaseline(ctx, root, delta.meta, *removal.unsealed)
	}
	if delta.compared {
		held, err := k.checkpointHolds(root, removal, delta)
		if err != nil {
			return unresolvedRetention(name, delta.viewID, root, err)
		}
		if !held {
			record, err := k.keepTree(ctx, name, root, delta)
			if err != nil {
				return err
			}
			if err := k.report(ctx, name, removal, record); err != nil {
				return err
			}
		}
	}
	if !delta.complete && removal.releases && !removal.decidedOn(delta.meta) {
		// The tree did not have the whole result, so the checkpoint may be all there is of it.
		record, err := k.keepReleasedCheckpoint(name)
		if err != nil {
			return unresolvedRetention(name, delta.viewID, root, err)
		}
		if err := k.report(ctx, name, removal, record); err != nil {
			return err
		}
	}
	return k.moved(ctx, name, nil)
}

// checkpointHolds reports that every change of a tree is in a checkpoint, and that this checkpoint was
// decided on or is still named by something after the removal.
func (k workKeeper) checkpointHolds(root string, removal branchRemoval, delta treeDelta) (bool, error) {
	if delta.unlisted != nil {
		return false, nil //nolint:nilerr // Unlisted changes are not proven checkpointed; keepTree preserves the whole tree.
	}
	if len(delta.changed) == 0 {
		return true, nil
	}
	checkpointed, ok := loadCheckpointedFiles(root, delta.meta)
	if !ok || !checkpointed.hold(delta.changed) {
		return false, nil
	}
	if removal.decidedOn(delta.meta) {
		return true, nil
	}
	coord, err := k.coordinator()
	if err != nil {
		return false, err
	}
	released := ""
	if removal.releases {
		released = jobIDForBranch(root)
	}
	return coord.CheckpointOutlives(strings.TrimSpace(delta.meta.LastPublishedCheckpointID), released)
}

// keepReleasedCheckpoint keeps the content of a checkpoint that nothing names after its worker's
// retention is dropped.
func (k workKeeper) keepReleasedCheckpoint(name string) (*recovery.InterruptedWorkingRecord, error) {
	if !k.releases {
		return nil, nil
	}
	coord, err := k.coordinator()
	if err != nil {
		return nil, err
	}
	return coord.PreserveReleasedCheckpoint(name, "result of a worker's workspace that was removed before anyone decided on it")
}

// keepTree moves a tree's changes to the recovery folder, or the whole tree if they could not be listed.
func (k workKeeper) keepTree(ctx context.Context, jobID, root string, delta treeDelta) (*recovery.InterruptedWorkingRecord, error) {
	coord, err := k.coordinator()
	if err != nil {
		return nil, unresolvedRetention(jobID, delta.viewID, root, err)
	}
	var record *recovery.InterruptedWorkingRecord
	err = delta.unlisted
	switch {
	case delta.unlisted == nil:
		record, err = coord.PreserveChangedWorkingFiles(jobID, delta.viewID, "changed paths of a worker's workspace that was removed", delta.changed)
	case ctx.Err() != nil:
		// The caller gave up; this says nothing about the baseline.
	default:
		record, err = coord.PreserveWholeWorkingTree(jobID, delta.viewID, fmt.Sprintf("changes of a worker's workspace that was removed could not be listed: %v", delta.unlisted), root)
	}
	if err != nil {
		return nil, unresolvedRetention(jobID, delta.viewID, root, err)
	}
	return record, nil
}

// refuseUnheldWork is the condition for evicting a tree that is rebuilt from its checkpoint later. Work
// the checkpoint does not have would be missing from the rebuilt tree, so such a tree stays.
func refuseUnheldWork(ctx context.Context, hold *BranchHold) (RemovalConsent, error) {
	return checkedRemoval(ctx, hold, func(root string) error { return checkpointRebuilds(ctx, root) })
}

func checkpointRebuilds(ctx context.Context, root string) error {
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
	if !ok && len(delta.changed) > 0 {
		return fmt.Errorf("%w: no readable checkpoint holds the changes of the tree", ErrBranchRetained)
	}
	if ok && (!checkpointed.hold(delta.changed) || !checkpointed.rebuild(root, delta.meta, delta.changed)) {
		return fmt.Errorf("%w: the tree is not what its checkpoint would rebuild", ErrBranchRetained)
	}
	return nil
}

var errPlainFilesInMountedBranch = errors.New("a branch without its mounted view holds plain files")

// treeDelta is what a branch tree holds beyond its base.
type treeDelta struct {
	meta   JobMeta
	viewID string
	// compared is false for a tree that holds nothing of its own: an absent one, one no worker was given
	// or whose removal had begun, an empty mount point, whose view's settlement kept its work, and a tree
	// of an earlier format, whose result is its sealed overlay.
	compared bool
	// complete says that the tree has the whole result of its worker.
	complete bool
	// earlierFormat says that only the job's baseline could list the tree's changes.
	earlierFormat bool
	changed       []recovery.ChangedWorkingFile
	// unlisted says why the changes of a compared tree could not be listed.
	unlisted error
}

func treeDeltaOf(ctx context.Context, root string) (treeDelta, error) {
	_, treeErr := os.Lstat(root)
	if treeErr != nil && !errors.Is(treeErr, os.ErrNotExist) {
		return treeDelta{}, treeErr
	}
	meta, err := LoadJobMeta(enginepaths.MetaDirForBranchRoot(root))
	if treeErr != nil && (err == nil || errors.Is(err, os.ErrNotExist) || errors.Is(err, recovery.ErrCorruptRecoveryMetadata)) {
		// Without a record that can be read no checkpoint counts as decided on, so its content is kept.
		return treeDelta{meta: meta}, nil
	}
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
	if meta.PreparationKind == adapter.PreparationMounted {
		if err := RefuseMountedBranch(root); err != nil {
			return treeDelta{}, err
		}
		// Whatever wrote here after the view was gone wrote past every record of the worker.
		plain, err := holdsFiles(ctx, root)
		if err != nil {
			return treeDelta{}, err
		}
		if plain {
			delta.compared, delta.unlisted = true, errPlainFilesInMountedBranch
		}
		return delta, nil
	}
	if !meta.SnapshotComplete {
		return delta, nil
	}
	if meta.SelectionReason == "" {
		delta.earlierFormat = true
		return delta, nil
	}
	delta.compared, delta.complete = true, true
	delta.changed, delta.unlisted = materializedChangedWorkingFiles(ctx, root)
	return delta, ctx.Err()
}

// holdsFiles reports that a tree has any entry besides directories.
func holdsFiles(ctx context.Context, root string) (bool, error) {
	found := false
	err := sandbox.WalkEntireTree(ctx, root, func(entry sandbox.SurveyEntry) (sandbox.SurveyAction, error) {
		if entry.IsDir {
			return sandbox.SurveyContinue, nil
		}
		found = true
		return sandbox.SurveyStop, nil
	})
	return found, err
}

// checkpointedFiles is what a branch's checkpoints hold beyond the base of its tree.
type checkpointedFiles map[layeredfs.QualifiedPath]checkpoint.ManifestEntry

// loadCheckpointedFiles reads the branch's last checkpoint and, where that lists only what changed since
// an earlier checkpoint of the branch, that one too. ok is false without a readable checkpoint, which
// holds nothing.
func loadCheckpointedFiles(root string, meta JobMeta) (files checkpointedFiles, ok bool) {
	last := strings.TrimSpace(meta.LastPublishedCheckpointID)
	if last == "" {
		return nil, false
	}
	files, err := checkpoint.ResultEntries(last, meta.ParentCheckpointIDs, func(id string) (checkpoint.Manifest, error) {
		storeDir := branchCheckpointStoreDir(root, meta, id)
		if storeDir == "" {
			return checkpoint.Manifest{}, checkpoint.ErrCheckpointNotFound
		}
		store, err := checkpoint.NewStore(storeDir)
		if err != nil {
			return checkpoint.Manifest{}, err
		}
		return store.LoadManifest(id)
	})
	return files, err == nil
}

// hold reports that every changed file is checkpointed as it is now, and every deletion as a deletion.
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

var errEntriesBesideBranchRoots = errors.New("entries lie beside the project folders of the branch")

// checkEntriesBesideBranchRoots ensures no stray file or folder sits beside the
// declared project root directories in a multi-root branch container.
func checkEntriesBesideBranchRoots(branchRoot string, targets map[string]string) error {
	if len(targets) <= 1 {
		return nil
	}
	allowed := make(map[string]struct{}, len(targets))
	for _, dir := range targets {
		allowed[filepath.Base(dir)] = struct{}{}
	}
	entries, err := os.ReadDir(branchRoot)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if _, ok := allowed[entry.Name()]; !ok {
			return fmt.Errorf("%w: %s", errEntriesBesideBranchRoots, entry.Name())
		}
	}
	return nil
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
	if err := checkEntriesBesideBranchRoots(branchRoot, targets); err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp(metaDir, "compare-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = removeRecordPart(branchRoot, filepath.Base(dir)) }()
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
