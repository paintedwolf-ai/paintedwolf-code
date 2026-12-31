package worker

import (
	"context"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/resultlineage"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

// sealedOverlayPublisher states a finished materialized parent's overlay as a checkpoint.
type sealedOverlayPublisher interface {
	PublishSealedOverlayCheckpoint(ctx context.Context, sealed workspace.SealedOverlay) (string, error)
}

// stackedParentCheckpoint names the immutable checkpoint a job outside any worker round starts from:
// its base's result, or what remains of it once changes it carries were rejected or landed. Empty
// means the live project. A base still producing its result has nothing immutable to stack on: its
// working tree is never a source.
func (b *BranchService) stackedParentCheckpoint(ctx context.Context, task *api.WorkerTask, roots []projectroot.RootRef, publisher sealedOverlayPublisher) (string, error) {
	if task == nil {
		return "", fmt.Errorf("worker task required")
	}
	baseID := strings.TrimSpace(task.EffectiveScope().BaseOverlayID)
	if baseID == "" {
		return "", nil
	}
	base, ok, err := b.store.readTask(ctx, baseID)
	if err != nil {
		return "", fmt.Errorf("%w: %s: %w", ErrWorkerBranchUnread, baseID, err)
	}
	if !ok || base == nil {
		return "", fmt.Errorf("base overlay %q is unavailable", baseID)
	}
	if base.ID == task.ID || base.ProjectID != task.ProjectID || base.ParentSessionID != task.ParentSessionID {
		return "", fmt.Errorf("base overlay %q does not belong to this worker lineage", baseID)
	}
	if !base.EffectiveScope().IsWrite() {
		return "", fmt.Errorf("base overlay %q has no complete branch", baseID)
	}
	lineage, err := b.Lineage(ctx, task.ProjectID, task.ParentSessionID)
	if err != nil {
		return "", err
	}
	result, _ := lineage.Result(baseID)
	if !result.Status.IsInFlight() || result.CheckpointID != "" {
		point, _, err := lineage.BuildOn(baseID)
		return point, err
	}
	published, err := publishCapture(ctx, base, roots, result, publisher)
	if err != nil {
		return "", err
	}
	point, _, err := lineage.RestartPoint(published)
	return point, err
}

func publishCapture(ctx context.Context, base *api.WorkerTask, roots []projectroot.RootRef, result resultlineage.Result, publisher sealedOverlayPublisher) (string, error) {
	baseID := base.ID
	overlay := strings.TrimSpace(base.WorkspaceOverlayPath)
	if overlay == "" {
		return "", fmt.Errorf("base overlay %q has no published result to stack on", baseID)
	}
	if publisher == nil {
		return "", fmt.Errorf("base overlay %q has no checkpoint store", baseID)
	}
	if result.Unread != nil {
		return "", fmt.Errorf("base overlay %q: %w", baseID, result.Unread)
	}
	sealed := workspace.SealedOverlay{
		JobID: base.ID, ProjectID: base.ProjectID, BaselinePath: base.WorkspaceBaselinePath, OverlayPath: overlay, Roots: roots,
	}
	if len(result.StartsFrom) > 0 {
		// The base's result is its delta over what it started from, so that link joins the chain.
		sealed.ParentCheckpointID = result.StartsFrom[0]
	}
	return publisher.PublishSealedOverlayCheckpoint(ctx, sealed)
}
