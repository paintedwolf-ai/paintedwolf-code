package session

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

// RevalidateTaskCheckpointPreview checks whether any bound PromotionPreview target observations drifted.
func RevalidateTaskCheckpointPreview(ctx context.Context, task *api.WorkerTask, roots []projectroot.RootRef, bound *checkpoint.PromotionPreview) error {
	if task == nil || bound == nil {
		return nil
	}
	store, _, promoter, ok, err := NewTaskCheckpointPromoter(task, roots, bound.CheckpointID)
	if err != nil || !ok {
		return err
	}
	// A worker has one durable promotion completion. Refresh review before applying
	// a superseded checkpoint rather than marking newer, unreviewed work merged.
	// The recovery store is shared, so only the branch's own record can name its newest checkpoint.
	latest, err := taskLatestCheckpointID(task, store)
	if err != nil {
		return err
	}
	if latest != bound.CheckpointID {
		return checkpoint.ErrStalePreviewCheckpointChanged
	}
	if err := context.Cause(ctx); err != nil {
		return err
	}
	return promoter.RevalidatePreviewTargets(bound)
}

func taskLatestCheckpointID(task *api.WorkerTask, store *checkpoint.Store) (string, error) {
	if _, published, ok := taskBranchCheckpoint(task); ok {
		return published, nil
	}
	return store.LatestCheckpointID()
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
func NewTaskCheckpointPromoter(task *api.WorkerTask, roots []projectroot.RootRef, checkpointID string) (*checkpoint.Store, checkpoint.Manifest, *checkpoint.Promoter, bool, error) {
	store, manifest, ok, err := OpenTaskCheckpointStore(task, checkpointID)
	if err != nil || !ok {
		return nil, checkpoint.Manifest{}, nil, ok, err
	}
	targetRoots, primaryRoot, err := TargetRootsForTaskCheckpoint(task, roots, manifest)
	if err != nil {
		return nil, checkpoint.Manifest{}, nil, true, err
	}
	promoter, err := checkpoint.NewPromoter(checkpoint.PromoterConfig{
		Store: store, TargetRoots: targetRoots, PrimaryRoot: primaryRoot, RetainedGitObjects: workspace.BranchGitObjectStores(task.WorkspaceRoot),
	})
	if err != nil {
		return nil, checkpoint.Manifest{}, nil, true, err
	}
	return store, manifest, promoter, true, nil
}

func checkpointNonDirectoryEntries(manifest checkpoint.Manifest) map[layeredfs.QualifiedPath]bool {
	replaced := make(map[layeredfs.QualifiedPath]bool)
	for _, entry := range manifest.Entries {
		if !entry.Deleted && (entry.Kind == layeredfs.EntrySymlink || entry.Kind == layeredfs.EntryRegular) {
			replaced[entry.Path] = true
		}
	}
	return replaced
}

// A child recorded beneath a path that became a file or symlink no longer exists
// in the final tree, and following that entry would leave the branch.
func beneathCheckpointNonDirectory(path layeredfs.QualifiedPath, replaced map[layeredfs.QualifiedPath]bool) bool {
	for parent := filepath.Dir(path.Rel); parent != "." && parent != string(filepath.Separator); parent = filepath.Dir(parent) {
		if replaced[layeredfs.QualifiedPath{RootID: path.RootID, Rel: parent}] {
			return true
		}
	}
	return false
}

// CheckpointKeepTargetResolutions builds ResolutionKeepTarget entries for any Stage-1 resolved
// promote paths so Stage-2 checkpoint promotion preserves the bytes Stage-1 already wrote or kept.
func CheckpointKeepTargetResolutions(task *api.WorkerTask, manifest checkpoint.Manifest, roots []projectroot.RootRef, resolvedPaths []string) map[layeredfs.QualifiedPath]checkpoint.ConflictResolution {
	if len(resolvedPaths) == 0 {
		return nil
	}
	resolvedSet := make(map[string]struct{}, len(resolvedPaths))
	for _, p := range resolvedPaths {
		clean := filepath.ToSlash(filepath.Clean(strings.TrimSpace(p)))
		if clean != "" && clean != "." {
			resolvedSet[clean] = struct{}{}
		}
	}
	if len(resolvedSet) == 0 {
		return nil
	}
	out := make(map[layeredfs.QualifiedPath]checkpoint.ConflictResolution, len(resolvedSet)*2)
	add := func(qp layeredfs.QualifiedPath) {
		if qp.Rel == "" || qp.Rel == "." {
			return
		}
		out[qp] = checkpoint.ConflictResolution{
			Path:   qp,
			Choice: checkpoint.ResolutionKeepTarget,
		}
	}
	for _, entry := range manifest.Entries {
		rel := QualifyCheckpointPath(entry.Path, roots)
		if _, ok := resolvedSet[rel]; ok {
			add(entry.Path)
			continue
		}
		if _, ok := resolvedSet[entry.Path.Rel]; ok {
			add(entry.Path)
		}
	}
	primaryID, _ := taskPrimaryRoot(task, roots)
	for rel := range resolvedSet {
		if len(roots) > 0 {
			if abs, rootRef, err := projectroot.ResolveAbs(roots, "", rel); err == nil {
				cleanSub := filepath.ToSlash(filepath.Clean(projectroot.ScopeRel(rootRef, abs)))
				add(layeredfs.QualifiedPath{RootID: rootRef.ID, Rel: cleanSub})
				continue
			}
		}
		if primaryID != "" {
			add(layeredfs.QualifiedPath{RootID: primaryID, Rel: rel})
		}
	}
	return out
}

// ApplyTaskCheckpoint joins checkpoint and Git ref effects to the promotion transaction.
func ApplyTaskCheckpoint(ctx context.Context, txn *checkpoint.Transaction, task *api.WorkerTask, roots []projectroot.RootRef, checkpointID string, resolvedPaths ...string) error {
	store, manifest, promoter, ok, err := NewTaskCheckpointPromoter(task, roots, checkpointID)
	if err != nil || !ok {
		return err
	}
	txID := "tx-" + manifest.CheckpointID
	if rec, exists, lErr := store.LoadPromotionRecord(txID); lErr != nil || (exists && rec.State == checkpoint.PromotionStateApplied) {
		return lErr
	}
	resolutions := CheckpointKeepTargetResolutions(task, manifest, roots, resolvedPaths)
	cpPreview, err := promoter.Preview(ctx, checkpoint.PreviewRequest{
		CheckpointID:      manifest.CheckpointID,
		ExpectedWorkerID:  manifest.WorkerID,
		ExpectedProjectID: task.ProjectID,
		Resolutions:       resolutions,
	})
	if err != nil {
		return errors.Join(err, txn.Rollback(context.WithoutCancel(ctx)))
	}
	_, err = txn.ApplyCheckpoint(ctx, promoter, checkpoint.ApplyRequest{TransactionID: txID, Preview: cpPreview, ImportGitRefs: true})
	return err
}
