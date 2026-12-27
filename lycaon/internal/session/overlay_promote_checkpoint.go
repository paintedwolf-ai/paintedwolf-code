package session

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

// RevalidateTaskCheckpointPreview checks whether any bound PromotionPreview target observations drifted.
// Every checkpoint landing must supply a preview; nil is refused.
func RevalidateTaskCheckpointPreview(ctx context.Context, task *api.WorkerTask, roots []projectroot.RootRef, bound *checkpoint.PromotionPreview) error {
	if bound == nil || task == nil || bound.SourceCheckpointID() == "" {
		return checkpoint.ErrStalePreviewCheckpointChanged
	}
	sourceID := bound.SourceCheckpointID()
	_, _, promoter, ok, err := NewTaskCheckpointPromoter(ctx, task, roots, sourceID)
	if err != nil {
		return err
	}
	if !ok {
		return checkpoint.ErrStalePreviewCheckpointChanged
	}
	// A worker has one durable promotion completion. Refresh review before applying
	// a superseded checkpoint rather than marking newer, unreviewed work merged.
	// The recovery store is shared, so only the branch's own record can name its newest checkpoint.
	latest, err := taskBranchCheckpoint(ctx, task)
	if err != nil {
		return err
	}
	if latest.id == "" || latest.id != sourceID {
		return checkpoint.ErrStalePreviewCheckpointChanged
	}
	if err := context.Cause(ctx); err != nil {
		return err
	}
	return promoter.RevalidatePreviewTargets(bound)
}

// taskPrimaryRoot names the root that holds a task's top-level checkpoint Git refs: the project's
// primary root, or the task's own workspace root when the task records no roots.
func taskPrimaryRoot(task *api.WorkerTask, roots []projectroot.RootRef) (id, dir string) {
	for _, r := range roots {
		if r.IsPrimary {
			return r.ID, r.Path
		}
	}
	if task != nil {
		return strings.TrimSpace(task.WorkspaceRootID), strings.TrimSpace(task.WorkspacePath)
	}
	return "", ""
}

// TargetRootsForTaskCheckpoint maps each root id a task's checkpoint names to its directory and
// names the primary root. A root id the task's roots do not hold is refused.
func TargetRootsForTaskCheckpoint(task *api.WorkerTask, roots []projectroot.RootRef, manifest checkpoint.Manifest) (map[string]string, string, error) {
	targetRoots := make(map[string]string, len(roots)+1)
	for _, r := range roots {
		if r.ID != "" && r.Path != "" {
			targetRoots[r.ID] = r.Path
		}
	}
	primaryID, primaryDir := taskPrimaryRoot(task, roots)
	if primaryID == "" || primaryDir == "" {
		return nil, "", fmt.Errorf("%w: checkpoint has no primary root", layeredfs.ErrInvalidRoot)
	}
	if _, ok := targetRoots[primaryID]; !ok {
		targetRoots[primaryID] = primaryDir
	}
	for _, obs := range manifest.SourceObservations {
		if strings.TrimSpace(targetRoots[obs.Path.RootID]) == "" {
			return nil, "", fmt.Errorf("%w: unresolved checkpoint source root id %q", layeredfs.ErrInvalidRoot, obs.Path.RootID)
		}
	}
	for _, entry := range manifest.Entries {
		if strings.TrimSpace(targetRoots[entry.Path.RootID]) == "" {
			return nil, "", fmt.Errorf("%w: unresolved checkpoint root id %q", layeredfs.ErrInvalidRoot, entry.Path.RootID)
		}
	}
	return targetRoots, primaryID, nil
}

// NewTaskCheckpointPromoter creates a checkpoint.Promoter bound to task's published checkpoint store and target roots.
func NewTaskCheckpointPromoter(ctx context.Context, task *api.WorkerTask, roots []projectroot.RootRef, checkpointID string) (*checkpoint.Store, checkpoint.Manifest, *checkpoint.Promoter, bool, error) {
	store, manifest, ok, err := OpenTaskCheckpointStore(ctx, task, checkpointID)
	if err != nil || !ok {
		return nil, checkpoint.Manifest{}, nil, ok, err
	}
	targetRoots, primaryRoot, err := TargetRootsForTaskCheckpoint(task, roots, manifest)
	if err != nil {
		return nil, checkpoint.Manifest{}, nil, true, err
	}
	promoter, err := checkpoint.NewPromoter(checkpoint.PromoterConfig{
		Store: store, TargetRoots: targetRoots, PrimaryRoot: primaryRoot, RetainedGitObjects: workspace.BranchGitObjectStores(task.WorkspaceStateRoot, task.WorkspaceRoot),
	})
	if err != nil {
		return nil, checkpoint.Manifest{}, nil, true, err
	}
	return store, manifest, promoter, true, nil
}

// CheckpointResolutions names the choices made for promote paths by the checkpoint paths they decide.
func CheckpointResolutions(task *api.WorkerTask, manifest checkpoint.Manifest, roots []projectroot.RootRef, choices map[string]checkpoint.ConflictResolution) map[layeredfs.QualifiedPath]checkpoint.ConflictResolution {
	if len(choices) == 0 {
		return nil
	}
	out := make(map[layeredfs.QualifiedPath]checkpoint.ConflictResolution, len(choices))
	decide := func(path layeredfs.QualifiedPath, choice checkpoint.ConflictResolution) {
		choice.Path = path
		out[path] = choice
	}
	left := maps.Clone(choices)
	for _, entry := range manifest.Entries {
		rel := QualifyCheckpointPath(entry.Path, roots)
		if choice, chosen := choices[rel]; chosen {
			decide(entry.Path, choice)
			delete(left, rel)
		}
	}
	// A stacked checkpoint also lands paths that only its ancestors changed.
	primaryID, _ := taskPrimaryRoot(task, roots)
	for rel, choice := range left {
		if abs, root, err := projectroot.ResolveAbs(roots, "", rel); len(roots) > 0 && err == nil {
			decide(layeredfs.QualifiedPath{RootID: root.ID, Rel: filepath.Clean(projectroot.ScopeRel(root, abs))}, choice)
		} else if primaryID != "" {
			decide(layeredfs.QualifiedPath{RootID: primaryID, Rel: filepath.FromSlash(rel)}, choice)
		}
	}
	return out
}

// ApplyTaskCheckpoint joins a validated checkpoint preview and its Git ref effects to the
// promotion transaction. It computes no preview itself and verifies freshness and target
// observations before writing.
func ApplyTaskCheckpoint(ctx context.Context, txn *checkpoint.Transaction, task *api.WorkerTask, roots []projectroot.RootRef, preview *checkpoint.PromotionPreview, coordinator *recovery.Coordinator) error {
	if preview == nil || task == nil || preview.SourceCheckpointID() == "" {
		return errors.Join(checkpoint.ErrStalePreviewCheckpointChanged, txn.Rollback(context.WithoutCancel(ctx)))
	}
	sourceID := preview.SourceCheckpointID()
	store, _, promoter, ok, err := NewTaskCheckpointPromoter(ctx, task, roots, sourceID)
	if err != nil {
		return errors.Join(err, txn.Rollback(context.WithoutCancel(ctx)))
	}
	if !ok {
		return errors.Join(checkpoint.ErrStalePreviewCheckpointChanged, txn.Rollback(context.WithoutCancel(ctx)))
	}
	if err := RevalidateTaskCheckpointPreview(ctx, task, roots, preview); err != nil {
		return errors.Join(err, txn.Rollback(context.WithoutCancel(ctx)))
	}
	var landed bool
	if coordinator != nil {
		landed, err = coordinator.CheckpointLanded(sourceID)
	} else {
		landed, err = recovery.CheckpointLanded(store, "", sourceID)
	}
	if err != nil {
		return errors.Join(err, txn.Rollback(context.WithoutCancel(ctx)))
	}
	if landed {
		return nil
	}
	txID := "tx-" + sourceID
	_, err = txn.ApplyCheckpoint(ctx, promoter, checkpoint.ApplyRequest{TransactionID: txID, Preview: preview, ImportGitRefs: true})
	return err
}
