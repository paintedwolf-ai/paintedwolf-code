package session

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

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

// ReadCheckpointStoreDir reports the store holding the selected result.
func ReadCheckpointStoreDir(task *api.WorkerTask) (string, error) {
	dir, _, err := taskBranchCheckpoint(task)
	return dir, err
}

// taskBranchCheckpoint names the checkpoint a task's mounted branch published. A sealed overlay is
// newer: a view rebuilt as a materialized tree after that checkpoint captures its result there. A
// worker's rounds share one lane, whose record holds only its latest checkpoint, so a round's job
// names the checkpoint its round published.
func taskBranchCheckpoint(task *api.WorkerTask) (storeDir, checkpointID string, err error) {
	if task == nil || strings.TrimSpace(task.WorkspaceOverlayPath) != "" {
		return "", "", nil
	}
	dir, id, err := workspace.ReadBranchCheckpoint(task.WorkspaceRoot)
	if os.IsNotExist(err) {
		if _, statErr := os.Lstat(task.WorkspaceRoot); os.IsNotExist(statErr) {
			return "", "", errors.Join(errOverlayGone, err)
		}
	}
	if err != nil || id == "" {
		return "", "", err
	}
	if round, found := roundCheckpoint(task.ID); found {
		id = round
	}
	return dir, id, nil
}

var (
	errOverlayGone     = errors.New("worker overlay and its record are missing")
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
	dir, published, err := taskBranchCheckpoint(task)
	if err != nil {
		return nil, checkpoint.Manifest{}, false, err
	}
	if dir == "" {
		if checkpointID != "" {
			return nil, checkpoint.Manifest{}, false, checkpoint.ErrStalePreviewCheckpointChanged
		}
		return nil, checkpoint.Manifest{}, false, nil
	}
	store, err := checkpoint.NewStore(dir)
	if err != nil {
		return nil, checkpoint.Manifest{}, true, err
	}
	// The store is shared across workers, so only the branch's own record can name its checkpoint.
	if checkpointID == "" {
		checkpointID = published
	}
	manifest, err := store.LoadManifest(checkpointID)
	if err != nil {
		return nil, checkpoint.Manifest{}, true, err
	}
	return store, manifest, true, nil
}

// OverlayInspection ties promotion candidates to their source evidence.
// Checkpoint kinds without a source representation still participate in promotion.
type OverlayInspection struct {
	CheckpointID string
	Paths        []string
	Entries      []workercompletion.ChangedEntry
	store        *checkpoint.Store
	sealed       map[string]checkpoint.ManifestEntry
}

// SameCheckpoint compares the selected result, including the store that owns it.
func (i OverlayInspection) SameCheckpoint(other OverlayInspection) bool {
	if i.CheckpointID != other.CheckpointID {
		return false
	}
	if i.CheckpointID == "" {
		return true
	}
	return i.store != nil && other.store != nil && i.store.RootDir() == other.store.RootDir()
}

// SealedFile reads the exact worker version a keep-theirs choice would land.
func (i OverlayInspection) SealedFile(path string) ([]byte, layeredfs.EntryKind, error) {
	entry, ok := i.sealed[path]
	if !ok || i.store == nil {
		return nil, "", fmt.Errorf("path %q is not in checkpoint %s", path, i.CheckpointID)
	}
	if entry.Deleted {
		return nil, layeredfs.EntryAbsent, nil
	}
	if entry.Kind != layeredfs.EntryRegular {
		return nil, entry.Kind, nil
	}
	body, err := i.store.ReadBlob(entry.Final.SHA256)
	return body, entry.Kind, err
}

// InspectOverlayChanges lists the worker's changes from one checkpoint or branch survey.
func InspectOverlayChanges(ctx context.Context, task *api.WorkerTask, roots []projectroot.RootRef, checkpointID string) (OverlayInspection, error) {
	if err := ctx.Err(); err != nil {
		return OverlayInspection{}, err
	}
	if task == nil {
		return OverlayInspection{}, errors.New("worker overlay unavailable")
	}
	if store, manifest, hasCheckpoint, err := OpenTaskCheckpointStore(task, checkpointID); err != nil {
		return OverlayInspection{}, err
	} else if hasCheckpoint {
		if len(roots) == 0 {
			roots, err = workspace.LoadBranchRoots(task.WorkspaceRoot)
			if err != nil {
				return OverlayInspection{}, err
			}
		}
		for _, entry := range manifest.Entries {
			if strings.TrimSpace(entry.Path.Rel) != entry.Path.Rel {
				return OverlayInspection{}, fmt.Errorf("ambiguous worker path %q", entry.Path.Rel)
			}
		}
		out := inspectCheckpoint(manifest, roots)
		out.store = store
		return out, nil
	}
	if !OverlayWorkspaceAvailable(task) {
		return OverlayInspection{}, errors.New("worker overlay unavailable")
	}
	paths, err := inspectLiveOverlayChanges(ctx, task, roots)
	if err != nil {
		return OverlayInspection{}, err
	}
	out := OverlayInspection{Paths: paths, Entries: make([]workercompletion.ChangedEntry, 0, len(paths))}
	for _, p := range paths {
		out.Entries = append(out.Entries, workercompletion.ChangedEntry{Path: p, Kind: workercompletion.ChangedEntryKindFile})
	}
	return out, nil
}

func inspectLiveOverlayChanges(ctx context.Context, task *api.WorkerTask, roots []projectroot.RootRef) ([]string, error) {
	if paths, handled, err := workspace.OverlayWorkspaceDivergencePaths(ctx, task.WorkspaceRoot); handled {
		if err != nil {
			return nil, err
		}
		return inspectedOverlayPaths(roots, paths)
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
	return inspectedOverlayPaths(roots, changed)
}

func inspectedOverlayPaths(roots []projectroot.RootRef, paths []string) ([]string, error) {
	for _, p := range paths {
		if strings.TrimSpace(p) != p {
			return nil, fmt.Errorf("ambiguous worker path %q", p)
		}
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
			dir, err := ReadCheckpointStoreDir(task)
			return err == nil && dir != ""
		}
		if st.Mode()&os.ModeSymlink != 0 || !st.IsDir() {
			return false
		}
		return true
	}
	return false
}

// OverlayAwaitingPromote keeps changed or unreadable write overlays open.
func OverlayAwaitingPromote(ctx context.Context, task *api.WorkerTask) bool {
	if task == nil || !task.EffectiveScope().IsWrite() {
		return false
	}
	if strings.TrimSpace(task.WorkspaceRoot) == "" {
		return false
	}
	inspection, err := InspectOverlayChanges(ctx, task, nil, "")
	if errors.Is(err, errOverlayGone) {
		return false
	}
	return err != nil || len(inspection.Paths) > 0
}

// OverlayWorkspaceDivergencePaths compares the overlay or published checkpoint with the live project.
func OverlayWorkspaceDivergencePaths(task *api.WorkerTask, roots []projectroot.RootRef) []string {
	if task == nil || !task.EffectiveScope().IsWrite() {
		return nil
	}
	if _, manifest, hasCheckpoint, err := OpenTaskCheckpointStore(task, ""); err == nil && hasCheckpoint {
		return inspectCheckpoint(manifest, roots).Paths
	}
	overlay := strings.TrimSpace(task.WorkspaceRoot)
	if overlay == "" || !OverlayWorkspaceAvailable(task) {
		return nil
	}
	if paths, handled, err := workspace.OverlayWorkspaceDivergencePaths(context.Background(), overlay); handled && err == nil {
		if len(roots) > 1 {
			return FilterOverlayPromoteCandidatePathsForRoots(roots, paths)
		}
		return promotionstate.FilterOverlayPromoteCandidatePaths(paths)
	}
	if len(roots) > 1 {
		projSnap, err := SnapshotWorkspaceFromRoots(roots)
		if err != nil {
			return nil
		}
		changed := DiffBranchWorkspaceSnapshot(roots, overlay, projSnap)
		return FilterOverlayPromoteCandidatePathsForRoots(roots, changed)
	}
	projDir := task.WorkspacePath
	if len(roots) == 1 {
		projDir = roots[0].Path
	}
	projSnap, err := SnapshotWorkspace(projDir)
	if err != nil {
		return nil
	}
	var changed []string
	if len(projSnap) == 0 {
		overlaySnap, err := SnapshotWorkspace(overlay)
		if err != nil {
			return nil
		}
		changed = make([]string, 0, len(overlaySnap))
		for rel := range overlaySnap {
			changed = append(changed, rel)
		}
	} else {
		changed = DiffWorkspaceSnapshot(overlay, projSnap)
	}
	return promotionstate.FilterOverlayPromoteCandidatePaths(changed)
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
	rel := filepath.ToSlash(filepath.Clean(qpath.Rel))
	if rel == "" || rel == "." {
		return ""
	}
	return projectroot.BaselineDisplayPath(roots, qpath.RootID, rel)
}

func inspectCheckpoint(manifest checkpoint.Manifest, roots []projectroot.RootRef) OverlayInspection {
	out := OverlayInspection{CheckpointID: manifest.CheckpointID, sealed: make(map[string]checkpoint.ManifestEntry, len(manifest.Entries))}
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
		out.Paths = append(out.Paths, rel)
		out.sealed[rel] = e
		kind, ok := changedEntryKindFromLayeredFS(e.Kind, e.Base.Kind, e.Deleted)
		if !ok {
			continue
		}
		out.Entries = append(out.Entries, workercompletion.ChangedEntry{
			Path:    rel,
			Kind:    kind,
			Deleted: e.Deleted,
		})
	}
	return out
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
