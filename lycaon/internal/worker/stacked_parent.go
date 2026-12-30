package worker

import (
	"context"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

func baseJobLookup(lanes *WorkerLanes) func(context.Context, *api.WorkerTask) (string, error) {
	return func(ctx context.Context, t *api.WorkerTask) (string, error) {
		if t == nil {
			return "", nil
		}
		if lanes != nil && lanes.Records != nil {
			baseRes, err := lanes.Records.BaseResultByJob(ctx, t.ID)
			if err != nil {
				return "", err
			}
			if baseRes != "" {
				actor := workerrecords.Actor{SessionID: t.ParentSessionID, Role: workerrecords.RoleCoordinator, PrincipalID: t.ParentSessionID}
				ref, err := lanes.Records.ResultAnyState(ctx, actor, baseRes)
				if err != nil {
					return "", err
				}
				return ref.JobID, nil
			}
		}
		if t.Scope != nil {
			return strings.TrimSpace(t.Scope.BaseOverlayID), nil
		}
		return "", nil
	}
}

// sealedOverlayPublisher states a finished materialized parent's overlay as a checkpoint.
type sealedOverlayPublisher interface {
	PublishSealedOverlayCheckpoint(ctx context.Context, sealed workspace.SealedOverlay) (string, error)
}

// stackedParentCheckpoint names the immutable checkpoint a stacked worker starts from. A worker whose
// base already landed, or that has no base, starts from the live project. A parent still producing
// its result has nothing immutable to stack on: its working tree is never a source.
func stackedParentCheckpoint(
	ctx context.Context,
	task *api.WorkerTask,
	roots []projectroot.RootRef,
	baseJobOf func(context.Context, *api.WorkerTask) (string, error),
	lookup func(context.Context, string) (*api.WorkerTask, bool),
	publisher sealedOverlayPublisher,
) (string, error) {
	if task == nil {
		return "", fmt.Errorf("worker task required")
	}
	if baseJobOf == nil {
		return "", nil
	}
	baseID, err := baseJobOf(ctx, task)
	if err != nil {
		return "", err
	}
	baseID = strings.TrimSpace(baseID)
	if baseID == "" {
		return "", nil
	}
	if lookup == nil {
		return "", fmt.Errorf("base overlay %q is unavailable", baseID)
	}
	base, ok := lookup(ctx, baseID)
	if !ok || base == nil {
		return "", fmt.Errorf("base overlay %q is unavailable", baseID)
	}
	if base.ID == task.ID || base.ProjectID != task.ProjectID || base.ParentSessionID != task.ParentSessionID {
		return "", fmt.Errorf("base overlay %q does not belong to this worker lineage", baseID)
	}
	switch base.MergeStatus {
	case api.WorkerMergeStatusMerged:
		return "", nil
	case api.WorkerMergeStatusRejected, api.WorkerMergeStatusOrphaned, api.WorkerMergeStatusAborted:
		return "", fmt.Errorf("base overlay %q is %s", baseID, base.MergeStatus)
	case api.WorkerMergeStatusPending, api.WorkerMergeStatusApplying, api.WorkerMergeStatusRebasing:
	}
	if !base.EffectiveScope().IsWrite() {
		return "", fmt.Errorf("base overlay %q has no complete branch", baseID)
	}
	if strings.TrimSpace(base.WorkspaceOverlayPath) != "" {
		return publishCapture(ctx, base, roots, baseJobOf, lookup, publisher)
	}
	if _, checkpointID, published := workspace.BranchCheckpoint(base.WorkspaceRoot); published {
		return checkpointID, nil
	}
	return "", fmt.Errorf("base overlay %q has no published result to stack on", baseID)
}

func publishCapture(ctx context.Context, task *api.WorkerTask, roots []projectroot.RootRef, baseJobOf func(context.Context, *api.WorkerTask) (string, error), lookup func(context.Context, string) (*api.WorkerTask, bool), publisher sealedOverlayPublisher) (string, error) {
	if publisher == nil {
		return "", fmt.Errorf("worker %q has no checkpoint store", task.ID)
	}
	parent, err := stackedParentCheckpoint(ctx, task, roots, baseJobOf, lookup, publisher)
	if err != nil {
		return "", err
	}
	return publisher.PublishSealedOverlayCheckpoint(ctx, workspace.SealedOverlay{
		JobID: task.ID, ProjectID: task.ProjectID, BaselinePath: task.WorkspaceBaselinePath,
		OverlayPath: strings.TrimSpace(task.WorkspaceOverlayPath), Roots: roots, ParentCheckpointID: parent,
	})
}
