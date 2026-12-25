package worker

import (
	"context"

	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

// ReconcileProjectSandboxes settles and removes the trees of a project's ended
// jobs and those ended reports: trees of removed jobs and of lanes left behind.
// A tree an active or pending job names stays.
func ReconcileProjectSandboxes(
	ctx context.Context,
	sandboxRoot, primaryDir string,
	settle workspace.SandboxSettler,
	loadTasks func(context.Context) ([]api.WorkerTask, error),
	ended workspace.EndedBranches,
) (removed int, err error) {
	return workspace.ReconcileStaleSandboxes(ctx, sandboxRoot, primaryDir, settle, func(ctx context.Context, names []string) (map[string]struct{}, error) {
		over, loadErr := ended(ctx, names)
		if loadErr != nil {
			return nil, loadErr
		}
		tasks, loadErr := loadTasks(ctx)
		if loadErr != nil {
			return nil, loadErr
		}
		for _, task := range tasks {
			over[task.ID] = struct{}{}
		}
		retained := ActiveSandboxBranches(tasks)
		for _, task := range tasks {
			if task.EffectiveScope().IsWrite() && task.WorkspaceOverlayPath != "" && task.MergeStatus == api.WorkerMergeStatusPending {
				retainTaskBranch(retained, task)
			}
		}
		for name := range retained {
			delete(over, name)
		}
		return over, nil
	})
}

func retainTaskBranch(retained map[string]struct{}, task api.WorkerTask) {
	retained[task.ID] = struct{}{}
	if name := branchName(task.WorkspaceRoot); name != "" {
		retained[name] = struct{}{}
	}
}

// ActiveSandboxBranches returns the branch names whose on-disk trees
// project-open reconciliation keeps for live and pending jobs.
func ActiveSandboxBranches(tasks []api.WorkerTask) map[string]struct{} {
	out := make(map[string]struct{})
	for _, task := range tasks {
		if !task.EffectiveScope().IsWrite() {
			continue
		}
		switch task.MergeStatus {
		case api.WorkerMergeStatusMerged,
			api.WorkerMergeStatusOrphaned,
			api.WorkerMergeStatusRejected,
			api.WorkerMergeStatusAborted:
			continue
		case api.WorkerMergeStatusPending, api.WorkerMergeStatusApplying, api.WorkerMergeStatusRebasing:
		}
		switch task.Status {
		case api.WorkerStatusFailed, api.WorkerStatusCanceled:
			continue
		case api.WorkerStatusPending, api.WorkerStatusRunning, api.WorkerStatusWaiting, api.WorkerStatusComplete, api.WorkerStatusHeld:
		}
		retainTaskBranch(out, task)
	}
	return out
}
