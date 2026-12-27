package session

import (
	"context"
	"errors"
	"fmt"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
	"github.com/lycaon/lycaon/pkg/api"
)

// WorkerResult keeps path discovery and content reads on the same publication.
type WorkerResult struct {
	task     *api.WorkerTask
	evidence workspace.BranchEvidence
	store    *checkpoint.Store
	capture  bool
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
	if !workspace.BranchTreePresent(task.WorkspaceRoot) {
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

func (r *WorkerResult) Changes(ctx context.Context) (workspace.BranchChanges, error) {
	var changes workspace.BranchChanges
	var err error
	if r.capture {
		files, readErr := capturedResultPaths(ctx, r.task)
		if readErr != nil {
			return workspace.BranchChanges{}, readErr
		}
		for i := range files {
			files[i].Path = projectroot.BaselineDisplayPath(r.evidence.Roots, files[i].RootID, files[i].ScopeRel)
		}
		changes, err = workspace.BaselineChanges(r.evidence.Roots, files)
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

// PublishedBytes distinguishes explicit deletions from paths missing in a publication.
func (r *WorkerResult) PublishedBytes(ctx context.Context, rootID, rel string) ([]byte, bool, error) {
	if !r.capture {
		if r.Live() {
			return nil, false, errors.New("worker result is not published")
		}
		path := layeredfs.QualifiedPath{RootID: rootID, Rel: rel}
		for _, entry := range r.evidence.Checkpoint.Entries {
			if entry.Path != path {
				continue
			}
			if entry.Deleted {
				return nil, false, nil
			}
			if entry.Kind != layeredfs.EntryRegular {
				return nil, false, fmt.Errorf("no regular file for %q in worker checkpoint", rel)
			}
			data, err := r.store.ReadBlob(entry.Final.SHA256)
			return data, err == nil, err
		}
		return nil, false, fmt.Errorf("path %q absent from worker checkpoint", rel)
	}
	var (
		found   bool
		deleted bool
		body    []byte
		readErr error
	)
	errFound := errors.New("found")
	err := workspacebaseline.EachOverlayChange(ctx, r.task.WorkspaceBaselinePath, r.task.WorkspaceOverlayPath, r.evidence.Roots, func(change workspacebaseline.OverlayChange) error {
		if change.RootID != rootID || change.Rel != rel {
			return nil
		}
		found = true
		if change.Final.Deleted {
			deleted = true
			return errFound
		}
		if change.Final.Opaque || change.Final.SHA256 == "" {
			readErr = fmt.Errorf("no captured regular file for %q", rel)
			return errFound
		}
		body, readErr = change.Body(change.Final.SHA256)
		return errFound
	})
	if err != nil && !errors.Is(err, errFound) {
		return nil, false, err
	}
	if readErr != nil {
		return nil, false, readErr
	}
	if !found {
		return nil, false, fmt.Errorf("path %q absent from worker capture", rel)
	}
	if deleted {
		return nil, false, nil
	}
	return body, true, nil
}
