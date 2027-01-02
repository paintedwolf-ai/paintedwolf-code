package session

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
	"github.com/lycaon/lycaon/pkg/api"
)

// CheckpointStoreDirForTask names the recovery store holding the checkpoint a task's branch published.
func CheckpointStoreDirForTask(task *api.WorkerTask) string {
	if task == nil || strings.TrimSpace(task.WorkspaceOverlayPath) != "" {
		return ""
	}
	dir, id, err := workspace.ReadBranchCheckpoint(task.WorkspaceRoot)
	if err != nil || id == "" {
		return ""
	}
	return dir
}

// An unsettled round compares its live files to the inherited publication.
// A settled round always reads its own result, even after the lane advances.
type taskPublication struct {
	meta      workspace.JobMeta
	id, start string
	capture   bool
}

func taskBranchCheckpoint(ctx context.Context, task *api.WorkerTask) (taskPublication, error) {
	if task == nil || task.WorkspaceRoot == "" {
		return taskPublication{}, nil
	}
	if task.WorkspaceOverlayPath != "" {
		return selectPublication(task, workerrecords.Round{}, false)
	}
	roundCheckpointsMu.RLock()
	read := roundCheckpoints
	roundCheckpointsMu.RUnlock()
	var round workerrecords.Round
	var found bool
	if read != nil {
		var err error
		round, found, err = read(ctx, task.ID)
		if err != nil {
			return taskPublication{}, fmt.Errorf("read round checkpoint for job %s: %w", task.ID, err)
		}
		if found && round.SettledAt == "" {
			if task.WorkspaceBaselinePath != "" {
				if uses, useErr := workspace.BranchUsesCheckpoints(task.WorkspaceRoot); (useErr == nil && !uses) || errors.Is(useErr, os.ErrNotExist) {
					return taskPublication{}, nil
				}
			}
			start, err := round.LiveStart()
			return taskPublication{start: start}, err
		}
	}
	return selectPublication(task, round, found)
}

func selectPublication(task *api.WorkerTask, round workerrecords.Round, found bool) (taskPublication, error) {
	if task.WorkspaceOverlayPath != "" {
		return taskPublication{id: workspace.SealedCheckpointID(task.WorkspaceOverlayPath), capture: true}, nil
	}
	meta, err := workspace.ReadBranchMeta(task.WorkspaceStateRoot, task.WorkspaceRoot)
	id := meta.LastPublishedCheckpointID
	if err != nil {
		return taskPublication{}, err
	}
	if found {
		if id == "" && round.SealedCheckpoint() != "" {
			return taskPublication{}, fmt.Errorf("worker round %s has no folder publication", task.ID)
		}
		if id != "" || round.FileResult {
			id, err = round.PublishedCheckpoint(id)
		}
	}
	return taskPublication{meta: meta, id: id}, err
}

var (
	roundCheckpointsMu  sync.RWMutex
	roundCheckpoints    func(context.Context, string) (workerrecords.Round, bool, error)
	roundCheckpointsGen uint64
)

// SetRoundCheckpoints supplies the round record for a job sharing a branch and
// returns a release function that clears it only if this installation is still
// the active one.
func SetRoundCheckpoints(fn func(context.Context, string) (workerrecords.Round, bool, error)) func() {
	roundCheckpointsMu.Lock()
	roundCheckpointsGen++
	gen := roundCheckpointsGen
	roundCheckpoints = fn
	roundCheckpointsMu.Unlock()
	return func() {
		roundCheckpointsMu.Lock()
		if roundCheckpointsGen == gen {
			roundCheckpoints = nil
		}
		roundCheckpointsMu.Unlock()
	}
}

// OpenTaskCheckpointStore loads the selected checkpoint or the current branch checkpoint.
func OpenTaskCheckpointStore(ctx context.Context, task *api.WorkerTask, checkpointID string) (*checkpoint.Store, checkpoint.Manifest, bool, error) {
	selected, err := selectTaskResult(ctx, task, checkpointID)
	if err != nil {
		return nil, checkpoint.Manifest{}, true, err
	}
	return selected.open(task, checkpointID)
}

func selectTaskResult(ctx context.Context, task *api.WorkerTask, checkpointID string) (taskPublication, error) {
	selected, err := taskBranchCheckpoint(ctx, task)
	if checkpointID != "" && errors.Is(err, os.ErrNotExist) {
		err = errors.Join(checkpoint.ErrStalePreviewCheckpointChanged, err)
	}
	return selected, err
}

func (selected taskPublication) open(task *api.WorkerTask, checkpointID string) (*checkpoint.Store, checkpoint.Manifest, bool, error) {
	if checkpointID == "" {
		if selected.id == "" {
			return nil, checkpoint.Manifest{}, false, nil
		}
		checkpointID = selected.id
	} else if selected.id == "" || selected.capture && checkpointID != selected.id {
		return nil, checkpoint.Manifest{}, false, checkpoint.ErrStalePreviewCheckpointChanged
	}
	store, manifest, err := selected.meta.OpenPublication(task.WorkspaceStateRoot, checkpointID)
	if err == nil && selected.capture && (manifest.TaskID != task.ID || manifest.ProjectID != task.ProjectID) {
		err = checkpoint.ErrInvalidManifest
	}
	if checkpointID == selected.id {
		err = observeResult(task, err)
	}
	if err != nil {
		return nil, checkpoint.Manifest{}, true, err
	}
	return store, manifest, true, nil
}

// InspectOverlayChanges returns overlay changes and any baseline or checkpoint read error.
func InspectOverlayChanges(ctx context.Context, task *api.WorkerTask, roots []projectroot.RootRef, checkpointID string) ([]string, error) {
	changes, err := inspectWorkerResult(ctx, task, roots, checkpointID)
	return changes.Paths(), err
}

func inspectWorkerResult(ctx context.Context, task *api.WorkerTask, roots []projectroot.RootRef, checkpointID string) (workspace.BranchChanges, error) {
	result, err := OpenWorkerResult(ctx, task, roots, checkpointID)
	if err != nil {
		return workspace.BranchChanges{}, err
	}
	return result.Changes(ctx)
}

// OverlayTree compares a running worker's branch with its base for its own tools, over the paths
// promotion would consider. A layered branch answers from its view; a branch of an earlier format
// answers from the baseline sealed when its leg began.
type OverlayTree struct{ StateRoot string }

// TreeChanges returns the promotion candidates and how each changed.
func (o OverlayTree) TreeChanges(ctx context.Context, tree tools.SourceTree) ([]workspacebaseline.Change, error) {
	if changes, ok, err := workspace.BranchTreeChanges(ctx, o.StateRoot, tree.BranchRoot, tree.Roots); ok {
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
func (o OverlayTree) TreePathChange(ctx context.Context, tree tools.SourceTree, path string) (workspacebaseline.PathComparison, error) {
	if !overlayTreeAdmits(tree.Roots, path) {
		return workspacebaseline.PathComparison{}, nil
	}
	if comparison, ok, err := workspace.BranchPathChange(ctx, o.StateRoot, tree.BranchRoot, tree.Roots, path); ok {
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
func (o OverlayTree) TreeMovesUnchanged(ctx context.Context, tree tools.SourceTree, moves []workspacebaseline.PathMove) (map[workspacebaseline.PathMove]bool, error) {
	if unchanged, ok, err := workspace.BranchMovesUnchanged(ctx, o.StateRoot, tree.BranchRoot, tree.Roots, moves); ok {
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
	if task.Status.IsTerminal() {
		return task.MergeStatus.IsInFlight()
	}
	if !OverlayWorkspaceAvailable(task) {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	paths, err := InspectOverlayChanges(ctx, task, nil, "")
	return err != nil || len(paths) > 0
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

// QualifyCheckpointPath uses the same spelling for checkpoint paths as baseline manifests.
func QualifyCheckpointPath(qpath layeredfs.QualifiedPath, roots []projectroot.RootRef) string {
	rel := qpath.Rel
	if rel == "" || rel == "." {
		return ""
	}
	return projectroot.BaselineDisplayPath(roots, qpath.RootID, rel)
}

// InspectOverlayChangedEntries uses the same observation as the preview paths.
func InspectOverlayChangedEntries(ctx context.Context, task *api.WorkerTask, roots []projectroot.RootRef, checkpointID string) ([]workercompletion.ChangedEntry, error) {
	changes, err := inspectWorkerResult(ctx, task, roots, checkpointID)
	if err != nil {
		return nil, err
	}
	return WorkerChangedEntries(changes.Entries)
}

// InspectManifestChangedEntries translates one checkpoint manifest (standalone or composed)
// into changed entries using the same root admission and path formatting as preview paths.
func InspectManifestChangedEntries(ctx context.Context, task *api.WorkerTask, roots []projectroot.RootRef, store *checkpoint.Store, manifest checkpoint.Manifest) ([]workercompletion.ChangedEntry, error) {
	changes, err := CheckpointResult(task, roots, store, manifest).Changes(ctx)
	if err != nil {
		return nil, err
	}
	return WorkerChangedEntries(changes.Entries)
}

// WorkerChangedEntries translates inspected kinds into the report vocabulary.
func WorkerChangedEntries(entries []workspace.BranchEntry) ([]workercompletion.ChangedEntry, error) {
	out := make([]workercompletion.ChangedEntry, 0, len(entries))
	for _, entry := range entries {
		change := workercompletion.ChangedEntry{Path: entry.Path, Deleted: entry.Deleted}
		switch entry.Kind {
		case layeredfs.EntryDirectory:
			change.Kind = workercompletion.ChangedEntryKindDirectory
		case layeredfs.EntrySymlink:
			change.Kind = workercompletion.ChangedEntryKindSymlink
		case layeredfs.EntryRegular:
			change.Kind = workercompletion.ChangedEntryKindFile
		default:
			return nil, fmt.Errorf("unknown changed entry kind %q at %s", entry.Kind, entry.Path)
		}
		out = append(out, change)
	}
	return out, nil
}
