package session

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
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

// InspectOverlayChanges returns overlay changes and any baseline or checkpoint read error.
func InspectOverlayChanges(ctx context.Context, task *api.WorkerTask, roots []projectroot.RootRef, checkpointID string) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if task == nil || !OverlayWorkspaceAvailable(task) {
		return nil, nil
	}
	if _, manifest, hasCheckpoint, err := OpenTaskCheckpointStore(task, checkpointID); err != nil {
		return nil, err
	} else if hasCheckpoint {
		return CheckpointManifestChangedPaths(manifest, roots), nil
	}
	return inspectLiveOverlayChanges(ctx, task, roots)
}

func inspectLiveOverlayChanges(ctx context.Context, task *api.WorkerTask, roots []projectroot.RootRef) ([]string, error) {
	if task.WorkspaceRoot == "" {
		return nil, nil
	}
	if paths, handled, err := workspace.OverlayWorkspaceDivergencePaths(ctx, task.WorkspaceRoot); handled {
		if err != nil {
			return nil, err
		}
		if len(roots) > 0 {
			return FilterOverlayPromoteCandidatePathsForRoots(roots, paths), nil
		}
		return promotionstate.FilterOverlayPromoteCandidatePaths(paths), nil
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
	changed, err := baseline.Changes(ctx, roots, task.WorkspaceRoot)
	if err != nil {
		return nil, err
	}
	if len(roots) > 0 {
		return FilterOverlayPromoteCandidatePathsForRoots(roots, changed), nil
	}
	return promotionstate.FilterOverlayPromoteCandidatePaths(changed), nil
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

// OverlayWorkspaceAvailable reports whether the task's overlay root is a real directory or has a
// published checkpoint store.
func OverlayWorkspaceAvailable(task *api.WorkerTask) bool {
	if task == nil {
		return false
	}
	root := strings.TrimSpace(task.WorkspaceRoot)
	if root != "" {
		st, err := os.Lstat(root)
		if err != nil {
			return CheckpointStoreDirForTask(task) != ""
		}
		if st.Mode()&os.ModeSymlink != 0 || !st.IsDir() {
			return false
		}
		return true
	}
	return CheckpointStoreDirForTask(task) != ""
}

// OverlayAwaitingPromote keeps changed or unreadable write overlays open.
func OverlayAwaitingPromote(ctx context.Context, task *api.WorkerTask) bool {
	if task == nil || !task.EffectiveScope().IsWrite() {
		return false
	}
	if !OverlayWorkspaceAvailable(task) {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	paths, err := InspectOverlayChanges(ctx, task, nil, "")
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
	if overlay == "" || !OverlayWorkspaceAvailable(task) {
		return nil, nil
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
		changed := DiffBranchWorkspaceSnapshot(roots, overlay, projSnap)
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
	var changed []string
	if len(projSnap) == 0 {
		overlaySnap, err := SnapshotWorkspace(overlay)
		if err != nil {
			return nil, err
		}
		changed = make([]string, 0, len(overlaySnap))
		for rel := range overlaySnap {
			changed = append(changed, rel)
		}
	} else {
		changed = DiffWorkspaceSnapshot(overlay, projSnap)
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
	if !OverlayWorkspaceAvailable(task) {
		return nil, errors.New("worker overlay unavailable")
	}
	if _, manifest, hasCheckpoint, err := OpenTaskCheckpointStore(task, checkpointID); err != nil {
		return nil, err
	} else if hasCheckpoint {
		return CheckpointManifestChangedEntries(manifest, roots), nil
	}
	return LiveOverlayChangedEntries(ctx, task, roots)
}

// LiveOverlayChangedEntries returns the changes a worker's workspace holds now, published or not.
func LiveOverlayChangedEntries(ctx context.Context, task *api.WorkerTask, roots []projectroot.RootRef) ([]workercompletion.ChangedEntry, error) {
	if task.WorkspaceRoot == "" {
		return nil, errors.New("worker checkpoint unavailable")
	}
	paths, err := inspectLiveOverlayChanges(ctx, task, roots)
	if err != nil {
		return nil, err
	}
	entries := make([]workercompletion.ChangedEntry, 0, len(paths))
	for _, p := range paths {
		entries = append(entries, workercompletion.ChangedEntry{Path: p, Kind: workercompletion.ChangedEntryKindFile})
	}
	return entries, nil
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
