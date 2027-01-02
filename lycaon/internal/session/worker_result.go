package session

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
	"github.com/lycaon/lycaon/pkg/api"
)

type capturedEndState struct {
	roots   []projectroot.RootRef
	changes []workspacebaseline.Change
	byPath  map[layeredfs.QualifiedPath]workspacebaseline.OverlayChange
}

// WorkerResult keeps path discovery and content reads on the same publication.
type WorkerResult struct {
	task     *api.WorkerTask
	evidence workspace.BranchEvidence
	store    *checkpoint.Store
	capture  bool
	mu       sync.Mutex
	captured *capturedEndState
}

func OpenWorkerResult(ctx context.Context, task *api.WorkerTask, roots []projectroot.RootRef, checkpointID string) (*WorkerResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if task == nil || task.WorkspaceRoot == "" {
		return nil, errors.New("worker overlay unavailable")
	}
	selected, err := selectTaskResult(ctx, task, checkpointID)
	if err != nil {
		return nil, err
	}
	// The branch's own record says how its change lists are spelled.
	if recorded, err := workspace.LoadBranchRoots(task.WorkspaceRoot); err == nil && len(recorded) > 0 {
		roots = recorded
	}
	r := &WorkerResult{task: task, evidence: workspace.BranchEvidence{
		StateRoot: task.WorkspaceStateRoot, Baseline: task.WorkspaceBaselinePath, Roots: roots,
	}}
	if selected.capture && checkpointID == "" {
		r.capture = true
		if len(roots) == 0 {
			r.evidence.Roots, err = workspace.LoadBranchRoots(task.WorkspaceRoot)
			if err != nil {
				return nil, err
			}
		}
		return r, nil
	}
	store, manifest, published, err := selected.open(task, checkpointID)
	if err != nil {
		return nil, err
	}
	if published {
		return CheckpointResult(task, roots, store, manifest), nil
	}
	present, err := workspace.BranchTreePresent(task.WorkspaceRoot)
	if err != nil {
		return nil, err
	}
	if !present {
		return nil, errors.New("worker overlay unavailable")
	}
	r.evidence.StartCheckpointID = selected.start
	return r, nil
}

// CheckpointResult uses the exact manifest already opened for promotion.
func CheckpointResult(task *api.WorkerTask, roots []projectroot.RootRef, store *checkpoint.Store, manifest checkpoint.Manifest) *WorkerResult {
	return &WorkerResult{task: task, store: store, evidence: workspace.BranchEvidence{
		StateRoot: task.WorkspaceStateRoot, Baseline: task.WorkspaceBaselinePath, Roots: roots, Checkpoint: &manifest,
	}}
}

func (r *WorkerResult) Live() bool {
	return r.store == nil && !r.capture
}

func (r *WorkerResult) capturedState(ctx context.Context) (*capturedEndState, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.captured != nil {
		return r.captured, nil
	}
	roots := r.evidence.Roots
	if len(roots) == 0 && r.task.WorkspaceRoot != "" {
		var err error
		roots, err = workspace.LoadBranchRoots(r.task.WorkspaceRoot)
		if err != nil {
			return nil, err
		}
	}
	var changes []workspacebaseline.Change
	byPath := make(map[layeredfs.QualifiedPath]workspacebaseline.OverlayChange)
	err := workspacebaseline.EachOverlayChange(ctx, r.task.WorkspaceBaselinePath, r.task.WorkspaceOverlayPath, roots, func(change workspacebaseline.OverlayChange) error {
		entry, err := overlayChangeEntry(change)
		if err != nil {
			return err
		}
		changes = append(changes, entry)
		byPath[layeredfs.QualifiedPath{RootID: change.RootID, Rel: change.Rel}] = change
		return nil
	})
	if err != nil {
		return nil, err
	}
	r.captured = &capturedEndState{roots: roots, changes: changes, byPath: byPath}
	return r.captured, nil
}

func (r *WorkerResult) Changes(ctx context.Context) (workspace.BranchChanges, error) {
	var changes workspace.BranchChanges
	var err error
	if r.capture {
		state, readErr := r.capturedState(ctx)
		if readErr != nil {
			return workspace.BranchChanges{}, readErr
		}
		files := slices.Clone(state.changes)
		for i := range files {
			files[i].Path = projectroot.BaselineDisplayPath(state.roots, files[i].RootID, files[i].ScopeRel)
		}
		changes, err = workspace.BaselineChanges(state.roots, files)
	} else {
		changes, err = workspace.InspectBranch(ctx, r.task.WorkspaceRoot, workspace.ReviewBranch, r.evidence)
	}
	if err != nil {
		return workspace.BranchChanges{}, err
	}
	entries := changes.Entries[:0]
	for _, entry := range changes.Entries {
		if overlayTreeAdmits(changes.Roots, entry.Path) {
			entries = append(entries, entry)
		}
	}
	changes.Entries = entries
	return changes, nil
}

// PublishedContent distinguishes explicit deletions from paths missing in a publication.
func (r *WorkerResult) PublishedContent(ctx context.Context, rootID, rel string) (checkpoint.Content, bool, error) {
	if !r.capture {
		if r.Live() {
			return checkpoint.Content{}, false, errors.New("worker result is not published")
		}
		path := layeredfs.QualifiedPath{RootID: rootID, Rel: rel}
		for _, entry := range r.evidence.Checkpoint.Entries {
			if entry.Path != path {
				continue
			}
			if entry.Deleted {
				return checkpoint.Content{}, false, nil
			}
			if entry.Kind != layeredfs.EntryRegular {
				return checkpoint.Content{}, false, fmt.Errorf("no regular file for %q in worker checkpoint", rel)
			}
			content, err := r.store.Content(entry.Final.SHA256, checkpoint.MaxMergeBytes)
			return content, err == nil, err
		}
		return checkpoint.Content{}, false, fmt.Errorf("path %q absent from worker checkpoint", rel)
	}
	state, err := r.capturedState(ctx)
	if err != nil {
		return checkpoint.Content{}, false, err
	}
	change, ok := state.byPath[layeredfs.QualifiedPath{RootID: rootID, Rel: rel}]
	if !ok {
		return checkpoint.Content{}, false, fmt.Errorf("path %q absent from worker capture", rel)
	}
	if change.Final.Deleted {
		return checkpoint.Content{}, false, nil
	}
	if change.Final.Opaque || change.Final.SHA256 == "" {
		return checkpoint.Content{}, false, fmt.Errorf("no captured regular file for %q", rel)
	}
	blobs := workspacebaseline.ContentStore(r.task.WorkspaceBaselinePath)
	if change.Final.Size > checkpoint.MaxMergeBytes {
		return checkpoint.Content{SHA256: change.Final.SHA256, Large: true, Source: func(to io.Writer) error {
			return blobs.CopySHA(context.WithoutCancel(ctx), change.Final.SHA256, to)
		}}, true, nil
	}
	var content bytes.Buffer
	if err := blobs.CopySHA(ctx, change.Final.SHA256, &content); err != nil {
		return checkpoint.Content{}, false, err
	}
	return checkpoint.HeldContent(content.Bytes()), true, nil
}
