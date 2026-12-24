package worker

import (
	"context"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

// sealedOverlayPublisher states a finished materialized parent's overlay as a checkpoint.
type sealedOverlayPublisher interface {
	PublishSealedOverlayCheckpoint(ctx context.Context, sealed workspace.SealedOverlay) (string, error)
}

// stackedParentCheckpoint names the immutable checkpoint a stacked worker starts from. A worker whose
// base already landed, or that has no base, starts from the live project. A parent still producing
// its result has nothing immutable to stack on: its working tree is never a source.
func stackedParentCheckpoint(ctx context.Context, task *api.WorkerTask, roots []projectroot.RootRef, lookup func(context.Context, string) (*api.WorkerTask, bool, error), publisher sealedOverlayPublisher) (string, error) {
	if task == nil {
		return "", fmt.Errorf("worker task required")
	}
	baseID := strings.TrimSpace(task.EffectiveScope().BaseOverlayID)
	if baseID == "" {
		return "", nil
	}
	if lookup == nil {
		return "", fmt.Errorf("%w: base overlay %q", ErrStackedBaseUnavailable, baseID)
	}
	base, ok, err := lookup(ctx, baseID)
	if err != nil {
		return "", fmt.Errorf("%w: %s: %w", ErrWorkerBranchUnread, baseID, err)
	}
	if !ok || base == nil {
		return "", fmt.Errorf("%w: base overlay %q", ErrStackedBaseUnavailable, baseID)
	}
	if base.ID == task.ID || base.ProjectID != task.ProjectID || base.ParentSessionID != task.ParentSessionID {
		return "", fmt.Errorf("%w: base overlay %q does not belong to this worker lineage", ErrStackedBaseUnavailable, baseID)
	}
	switch base.MergeStatus {
	case api.WorkerMergeStatusMerged:
		return "", nil
	case api.WorkerMergeStatusRejected, api.WorkerMergeStatusOrphaned, api.WorkerMergeStatusAborted:
		return "", fmt.Errorf("%w: base overlay %q is %s", ErrStackedBaseUnavailable, baseID, base.MergeStatus)
	case api.WorkerMergeStatusPending, api.WorkerMergeStatusApplying, api.WorkerMergeStatusRebasing:
	}
	if !base.EffectiveScope().IsWrite() {
		return "", fmt.Errorf("%w: base overlay %q has no complete branch", ErrStackedBaseUnavailable, baseID)
	}
	if overlay := strings.TrimSpace(base.WorkspaceOverlayPath); overlay != "" {
		if publisher == nil {
			return "", fmt.Errorf("%w: base overlay %q has no checkpoint store", ErrStackedBaseUnavailable, baseID)
		}
		// The parent's result is its delta over its own parent, so that link joins the chain.
		grandparent, err := stackedParentCheckpoint(ctx, base, roots, lookup, publisher)
		if err != nil {
			return "", err
		}
		return publisher.PublishSealedOverlayCheckpoint(ctx, workspace.SealedOverlay{
			JobID: base.ID, ProjectID: base.ProjectID, BaselinePath: base.WorkspaceBaselinePath, OverlayPath: overlay, Roots: roots,
			ParentCheckpointID: grandparent,
		})
	}
	if _, checkpointID, published := workspace.BranchCheckpoint(base.WorkspaceRoot); published {
		return checkpointID, nil
	}
	return "", fmt.Errorf("%w: base overlay %q has no published result to stack on", ErrStackedBaseUnavailable, baseID)
}
