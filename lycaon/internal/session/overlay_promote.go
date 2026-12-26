package session

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session/promotionstate"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
	"github.com/lycaon/lycaon/pkg/api"
)

// CheckpointStoreDirForTask names the recovery store holding the checkpoint a task's branch published.
func CheckpointStoreDirForTask(task *api.WorkerTask) string {
	if task == nil {
		return ""
	}
	dir, _, _ := taskBranchCheckpoint(task)
	return dir
}

// taskBranchCheckpoint names the checkpoint a task's mounted branch published. A sealed overlay is
// newer: a view rebuilt as a materialized tree after that checkpoint captures its result there. A
// worker's rounds share one lane, whose record holds only its latest checkpoint, so a round's job
// names the checkpoint its round published.
func taskBranchCheckpoint(task *api.WorkerTask) (storeDir, checkpointID string, ok bool) {
	if strings.TrimSpace(task.WorkspaceOverlayPath) != "" {
		return "", "", false
	}
	storeDir, checkpointID, ok = workspace.BranchCheckpoint(task.WorkspaceRoot)
	if !ok {
		return storeDir, checkpointID, ok
	}
	if round, found := roundCheckpoint(task.ID); found {
		checkpointID = round
	}
	return storeDir, checkpointID, ok
}

var (
	roundCheckpointsMu sync.RWMutex
	roundCheckpoints   func(jobID string) (checkpointID string, ok bool)
)

// SetRoundCheckpoints names the checkpoint each worker round published.
func SetRoundCheckpoints(fn func(jobID string) (string, bool)) {
	roundCheckpointsMu.Lock()
	defer roundCheckpointsMu.Unlock()
	roundCheckpoints = fn
}

func roundCheckpoint(jobID string) (string, bool) {
	roundCheckpointsMu.RLock()
	fn := roundCheckpoints
	roundCheckpointsMu.RUnlock()
	if fn == nil {
		return "", false
	}
	checkpointID, ok := fn(jobID)
	return checkpointID, ok && checkpointID != ""
}

// OpenTaskCheckpointStore loads the selected checkpoint or the current branch checkpoint.
func OpenTaskCheckpointStore(task *api.WorkerTask, checkpointID string) (*checkpoint.Store, checkpoint.Manifest, bool, error) {
	dir := CheckpointStoreDirForTask(task)
	if dir == "" {
		return nil, checkpoint.Manifest{}, false, nil
	}
	store, err := checkpoint.NewStore(dir)
	if err != nil {
		return nil, checkpoint.Manifest{}, true, err
	}
	// The store is shared across workers, so only the branch's own record can name its checkpoint.
	if checkpointID == "" {
		_, checkpointID, _ = taskBranchCheckpoint(task)
	}
	manifest, err := store.LoadManifest(checkpointID)
	if err != nil {
		return nil, checkpoint.Manifest{}, true, err
	}
	return store, manifest, true, nil
}

// OverlayWorkspaceChangedPaths returns overlay changes since the leg started.
func OverlayWorkspaceChangedPaths(ctx context.Context, task *api.WorkerTask, roots []projectroot.RootRef, checkpointID string) []string {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	paths, err := InspectOverlayChanges(ctx, task, roots, checkpointID)
	if err != nil {
		slog.WarnContext(ctx, "workspace baseline changes unavailable", "error", err)
	}
	return paths
}

// ErrOverlayWorkspaceUnavailable reports that a task's overlay has neither a readable live
// directory, nor a published checkpoint, nor a sealed overlay manifest.
var ErrOverlayWorkspaceUnavailable = errors.New("overlay workspace unavailable")

// InspectOverlayChanges returns overlay changes and any baseline, sealed-overlay, or checkpoint
// read error. When no live folder, checkpoint, or sealed overlay is present, it returns
// ErrOverlayWorkspaceUnavailable so callers distinguish "not there" from "no changes".
func InspectOverlayChanges(ctx context.Context, task *api.WorkerTask, roots []projectroot.RootRef, checkpointID string) ([]string, error) {
	entries, err := InspectOverlayChangedEntries(ctx, task, roots, checkpointID)
	if err != nil {
		return nil, err
	}
	paths := make([]string, 0, len(entries))
	for _, entry := range entries {
		paths = append(paths, entry.Path)
	}
	if len(roots) > 0 {
		return FilterOverlayPromoteCandidatePathsForRoots(roots, paths), nil
	}
	return promotionstate.FilterOverlayPromoteCandidatePaths(paths), nil
}

// OverlayTree compares a running worker's branch with its base for its own tools, over the paths
// promotion would consider. A layered branch answers from its view; a branch of an earlier format
// answers from the baseline sealed when its leg began.
type OverlayTree struct{}

// TreeChanges returns the promotion candidates and how each changed.
func (OverlayTree) TreeChanges(ctx context.Context, tree tools.SourceTree) ([]workspacebaseline.Change, error) {
	if changes, ok, err := workspace.BranchTreeChanges(ctx, tree.BranchRoot, tree.Roots); ok {
		if err != nil {
			return nil, err
		}
		return admittedChanges(tree.Roots, changes), nil
	}
	baseline, err := workspacebaseline.Open(ctx, tree.BaselinePath, workspacebaseline.ContentStore(tree.BaselinePath))
	if err != nil {
		return nil, err
	}
	defer func() { _ = baseline.Close() }()
	changes, err := baseline.ChangeSet(ctx, tree.Roots, tree.BranchRoot)
	if err != nil {
		return nil, err
	}
	return admittedChanges(tree.Roots, changes), nil
}

func admittedChanges(roots []projectroot.RootRef, changes []workspacebaseline.Change) []workspacebaseline.Change {
	out := changes[:0]
	for _, change := range changes {
		if overlayTreeAdmits(roots, change.Path) {
			out = append(out, change)
		}
	}
	return out
}

// TreePathChange compares one path. A path promotion omits reads as unchanged.
func (OverlayTree) TreePathChange(ctx context.Context, tree tools.SourceTree, path string) (workspacebaseline.PathComparison, error) {
	if !overlayTreeAdmits(tree.Roots, path) {
		return workspacebaseline.PathComparison{}, nil
	}
	if comparison, ok, err := workspace.BranchPathChange(ctx, tree.BranchRoot, tree.Roots, path); ok {
		return comparison, err
	}
	baseline, err := workspacebaseline.Open(ctx, tree.BaselinePath, workspacebaseline.ContentStore(tree.BaselinePath))
	if err != nil {
		return workspacebaseline.PathComparison{}, err
	}
	defer func() { _ = baseline.Close() }()
	return baseline.ComparePath(ctx, tree.Roots, tree.BranchRoot, path)
}

// TreeMovesUnchanged compares content hashes; a baseline stays open for all of them.
func (OverlayTree) TreeMovesUnchanged(ctx context.Context, tree tools.SourceTree, moves []workspacebaseline.PathMove) (map[workspacebaseline.PathMove]bool, error) {
	if unchanged, ok, err := workspace.BranchMovesUnchanged(ctx, tree.BranchRoot, tree.Roots, moves); ok {
		return unchanged, err
	}
	baseline, err := workspacebaseline.Open(ctx, tree.BaselinePath, workspacebaseline.ContentStore(tree.BaselinePath))
	if err != nil {
		return nil, err
	}
	defer func() { _ = baseline.Close() }()
	unchanged := make(map[workspacebaseline.PathMove]bool, len(moves))
	for _, move := range moves {
		same, err := baseline.MoveUnchanged(ctx, tree.Roots, tree.BranchRoot, move)
		if err != nil {
			return nil, err
		}
		if same {
			unchanged[move] = true
		}
	}
	return unchanged, nil
}

func overlayTreeAdmits(roots []projectroot.RootRef, path string) bool {
	return len(FilterOverlayPromoteCandidatePathsForRoots(roots, []string{path})) == 1
}

// OverlayFolderExists reports whether the task's live overlay root exists on disk as a real
// directory (never a symlink, checkpoint, or sealed record). An error means the path could not be
// inspected.
func OverlayFolderExists(task *api.WorkerTask) (bool, error) {
	if task == nil {
		return false, nil
	}
	root := strings.TrimSpace(task.WorkspaceRoot)
	if root == "" {
		return false, nil
	}
	st, err := os.Lstat(root)
	if err == nil {
		return st.IsDir(), nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return false, err
}

// OverlayChangesReadable reports whether the task's changes can be read from a sealed overlay
// record, a live overlay directory, or a published checkpoint store.
func OverlayChangesReadable(task *api.WorkerTask) (bool, error) {
	if task == nil {
		return false, nil
	}
	if overlay := strings.TrimSpace(task.WorkspaceOverlayPath); overlay != "" {
		st, err := os.Lstat(overlay)
		if err == nil {
			return st.Mode().IsRegular(), nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return false, err
		}
	}
	exists, err := OverlayFolderExists(task)
	if exists {
		return true, nil
	}
	if CheckpointStoreDirForTask(task) != "" {
		return true, nil
	}
	return false, err
}

// OverlayAwaitingPromote keeps changed or unreadable write overlays open.
func OverlayAwaitingPromote(ctx context.Context, task *api.WorkerTask) bool {
	if task == nil || !task.EffectiveScope().IsWrite() {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	paths, err := InspectOverlayChanges(ctx, task, nil, "")
	if errors.Is(err, ErrOverlayWorkspaceUnavailable) {
		return false
	}
	return err != nil || len(paths) > 0
}

// OverlayWorkspaceDivergencePaths compares the overlay or published checkpoint with the live project.
func OverlayWorkspaceDivergencePaths(ctx context.Context, task *api.WorkerTask, roots []projectroot.RootRef) ([]string, error) {
	if task == nil || !task.EffectiveScope().IsWrite() {
		return nil, nil
	}
	if _, manifest, hasCheckpoint, err := OpenTaskCheckpointStore(task, ""); err != nil {
		return nil, err
	} else if hasCheckpoint {
		return CheckpointManifestChangedPaths(manifest, roots), nil
	}
	overlay := strings.TrimSpace(task.WorkspaceRoot)
	if overlay == "" {
		return nil, nil
	}
	if exists, err := OverlayFolderExists(task); err != nil || !exists {
		return nil, err
	}
	if paths, handled, err := workspace.OverlayWorkspaceDivergencePaths(ctx, overlay); handled {
		if err != nil {
			return nil, err
		}
		if len(roots) > 1 {
			return FilterOverlayPromoteCandidatePathsForRoots(roots, paths), nil
		}
		return promotionstate.FilterOverlayPromoteCandidatePaths(paths), nil
	}
	if len(roots) > 1 {
		projSnap, err := SnapshotWorkspaceFromRoots(roots)
		if err != nil {
			return nil, err
		}
		changed, err := DiffBranchWorkspaceSnapshot(roots, overlay, projSnap)
		if err != nil {
			return nil, err
		}
		return FilterOverlayPromoteCandidatePathsForRoots(roots, changed), nil
	}
	projDir := task.WorkspacePath
	if len(roots) == 1 {
		projDir = roots[0].Path
	}
	projSnap, err := SnapshotWorkspace(projDir)
	if err != nil {
		return nil, err
	}
	changed, err := DiffWorkspaceSnapshot(overlay, projSnap)
	if err != nil {
		return nil, err
	}
	return promotionstate.FilterOverlayPromoteCandidatePaths(changed), nil
}

// ResolveWorkerSummaryStatus keeps completed work open until its overlay is resolved.
func ResolveWorkerSummaryStatus(ctx context.Context, status api.WorkerSummaryStatus, task *api.WorkerTask) api.WorkerSummaryStatus {
	if status != api.WorkerSummaryStatusComplete {
		return status
	}
	if !api.WorkerTaskOverlayOpen(task) && !OverlayAwaitingPromote(ctx, task) {
		return status
	}
	return api.WorkerSummaryStatusOpen
}

// QualifyCheckpointPath formats a checkpoint path as a qualified promote path across multi-root scopes.
func QualifyCheckpointPath(qpath layeredfs.QualifiedPath, roots []projectroot.RootRef) string {
	rel := filepath.ToSlash(filepath.Clean(strings.TrimSpace(qpath.Rel)))
	if rel == "" || rel == "." {
		return ""
	}
	if len(roots) > 1 {
		for _, r := range roots {
			if r.ID == qpath.RootID {
				return projectroot.BaselineDisplayPath(roots, r.ID, rel)
			}
		}
	}
	return rel
}

// InspectOverlayChangedEntries returns overlay changed entries with their manifest kinds.
func InspectOverlayChangedEntries(ctx context.Context, task *api.WorkerTask, roots []projectroot.RootRef, checkpointID string) ([]workercompletion.ChangedEntry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if task == nil {
		return nil, ErrOverlayWorkspaceUnavailable
	}
	if overlay := strings.TrimSpace(task.WorkspaceOverlayPath); overlay != "" {
		return inspectSealedOverlayChangedEntries(ctx, overlay, roots)
	}
	if readable, err := OverlayChangesReadable(task); err != nil {
		return nil, err
	} else if !readable {
		return nil, ErrOverlayWorkspaceUnavailable
	}
	if _, manifest, hasCheckpoint, err := OpenTaskCheckpointStore(task, checkpointID); err != nil {
		return nil, err
	} else if hasCheckpoint {
		return CheckpointManifestChangedEntries(manifest, roots), nil
	}
	return LiveOverlayChangedEntries(ctx, task, roots)
}

func inspectSealedOverlayChangedEntries(ctx context.Context, overlayPath string, roots []projectroot.RootRef) ([]workercompletion.ChangedEntry, error) {
	overlay, err := workspacebaseline.Open(ctx, overlayPath, workspacebaseline.ContentStore(overlayPath))
	if err != nil {
		return nil, err
	}
	defer func() { _ = overlay.Close() }()
	var entries []workercompletion.ChangedEntry
	err = overlay.Each(ctx, func(path string, file workspacebaseline.File) error {
		if !overlayCandidatePathAllowed(path, roots) {
			return nil
		}
		entries = append(entries, workercompletion.ChangedEntry{
			Path:    path,
			Kind:    changedEntryKindFromMode(os.FileMode(file.Mode)),
			Deleted: file.Deleted,
		})
		return nil
	})
	if err != nil {
		return nil, err
	}
	return entries, nil
}

// LiveOverlayChangedEntries returns the changes a worker's workspace holds now, published or not.
func LiveOverlayChangedEntries(ctx context.Context, task *api.WorkerTask, roots []projectroot.RootRef) ([]workercompletion.ChangedEntry, error) {
	if task.WorkspaceRoot == "" {
		return nil, errors.New("worker checkpoint unavailable")
	}
	if divEntries, handled, err := workspace.OverlayWorkspaceDivergenceEntries(ctx, task.WorkspaceRoot); handled {
		if err != nil {
			return nil, err
		}
		entries := make([]workercompletion.ChangedEntry, 0, len(divEntries))
		for _, de := range divEntries {
			if !overlayCandidatePathAllowed(de.Path, roots) {
				continue
			}
			kind, ok := changedEntryKindFromLayeredFS(de.Kind, layeredfs.EntryRegular, de.Deleted)
			if !ok {
				continue
			}
			entries = append(entries, workercompletion.ChangedEntry{
				Path:    de.Path,
				Kind:    kind,
				Deleted: de.Deleted,
			})
		}
		return entries, nil
	}
	baseline, err := workspacebaseline.Open(ctx, task.WorkspaceBaselinePath, workspacebaseline.ContentStore(task.WorkspaceBaselinePath))
	if err != nil {
		return nil, err
	}
	defer func() { _ = baseline.Close() }()
	if len(roots) == 0 {
		roots, err = workspace.LoadBranchRoots(task.WorkspaceRoot)
		if err != nil {
			return nil, err
		}
	}
	changes, err := baseline.ChangeSet(ctx, roots, task.WorkspaceRoot)
	if err != nil {
		return nil, err
	}
	entries := make([]workercompletion.ChangedEntry, 0, len(changes))
	for _, ch := range changes {
		if !overlayCandidatePathAllowed(ch.Path, roots) {
			continue
		}
		deleted := ch.Kind == workspacebaseline.ChangeDeleted
		kind := workercompletion.ChangedEntryKindFile
		if !deleted {
			if loc, locErr := workspacebaseline.LocateInBranch(roots, task.WorkspaceRoot, ch.Path); locErr == nil {
				if info, statErr := os.Lstat(loc.Abs); statErr == nil {
					kind = changedEntryKindFromMode(info.Mode())
				}
			}
		} else if baseFile, found, bErr := baseline.Lookup(ctx, ch.Path); bErr == nil && found {
			kind = changedEntryKindFromMode(os.FileMode(baseFile.Mode))
		}
		entries = append(entries, workercompletion.ChangedEntry{
			Path:    ch.Path,
			Kind:    kind,
			Deleted: deleted,
		})
	}
	return entries, nil
}

func overlayCandidatePathAllowed(path string, roots []projectroot.RootRef) bool {
	if len(roots) > 0 {
		return len(FilterOverlayPromoteCandidatePathsForRoots(roots, []string{path})) > 0
	}
	return !promotionstate.OmitOverlayPromotePath(path)
}

func changedEntryKindFromMode(mode os.FileMode) workercompletion.ChangedEntryKind {
	switch {
	case mode.IsDir():
		return workercompletion.ChangedEntryKindDirectory
	case mode&os.ModeSymlink != 0:
		return workercompletion.ChangedEntryKindSymlink
	default:
		return workercompletion.ChangedEntryKindFile
	}
}

// CheckpointChangedPaths returns the filtered promote candidate paths from the
// entries of checkpointID's own sealed checkpoint manifest (not the composed
// chain or live workspace). It returns nil when checkpointID is empty or the
// task has no checkpoint store.
func CheckpointChangedPaths(task *api.WorkerTask, roots []projectroot.RootRef, checkpointID string) ([]string, error) {
	checkpointID = strings.TrimSpace(checkpointID)
	if task == nil || checkpointID == "" {
		return nil, nil
	}
	_, manifest, hasCheckpoint, err := OpenTaskCheckpointStore(task, checkpointID)
	if err != nil {
		return nil, err
	}
	if !hasCheckpoint {
		return nil, nil
	}
	return CheckpointManifestChangedPaths(manifest, roots), nil
}

// CheckpointManifestChangedPaths returns the filtered promote candidate paths of manifest.
func CheckpointManifestChangedPaths(manifest checkpoint.Manifest, roots []projectroot.RootRef) []string {
	changed := make([]string, 0, len(manifest.Entries))
	for _, e := range manifest.Entries {
		if rel := QualifyCheckpointPath(e.Path, roots); rel != "" {
			changed = append(changed, rel)
		}
	}
	if len(roots) > 0 {
		return FilterOverlayPromoteCandidatePathsForRoots(roots, changed)
	}
	return promotionstate.FilterOverlayPromoteCandidatePaths(changed)
}

// CheckpointManifestChangedEntries returns the filtered changed entries of manifest.
func CheckpointManifestChangedEntries(manifest checkpoint.Manifest, roots []projectroot.RootRef) []workercompletion.ChangedEntry {
	entries := make([]workercompletion.ChangedEntry, 0, len(manifest.Entries))
	for _, e := range manifest.Entries {
		rel := QualifyCheckpointPath(e.Path, roots)
		if rel == "" {
			continue
		}
		if len(roots) > 0 {
			if len(FilterOverlayPromoteCandidatePathsForRoots(roots, []string{rel})) == 0 {
				continue
			}
		} else if promotionstate.OmitOverlayPromotePath(rel) {
			continue
		}
		kind, ok := changedEntryKindFromLayeredFS(e.Kind, e.Base.Kind, e.Deleted)
		if !ok {
			continue
		}
		entries = append(entries, workercompletion.ChangedEntry{
			Path:    rel,
			Kind:    kind,
			Deleted: e.Deleted,
		})
	}
	slices.SortFunc(entries, func(a, b workercompletion.ChangedEntry) int {
		return cmp.Compare(a.Path, b.Path)
	})
	return entries
}

func changedEntryKindFromLayeredFS(kind, baseKind layeredfs.EntryKind, deleted bool) (workercompletion.ChangedEntryKind, bool) {
	k := kind
	if deleted && (k == "" || k == layeredfs.EntryAbsent) {
		k = baseKind
	}
	switch k {
	case layeredfs.EntryDirectory:
		return workercompletion.ChangedEntryKindDirectory, true
	case layeredfs.EntrySymlink:
		return workercompletion.ChangedEntryKindSymlink, true
	case layeredfs.EntryRegular:
		return workercompletion.ChangedEntryKindFile, true
	default:
		return "", false
	}
}
