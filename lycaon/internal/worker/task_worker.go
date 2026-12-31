package worker

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/workerlane"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

func applyPlannedWorkerTask(
	ctx context.Context,
	deps TaskToolDeps,
	tctx tools.ToolContext,
	projectID string,
	workID string,
	name string,
	scope *api.TaskScope,
	files []string,
	after []string,
) (*workerrecords.Worker, []string, []string, error) {
	w, mergedAfter, ok, err := deps.Plan.PreparePlannedTask(ctx, coordinatorActor(tctx), projectID, workID, string(scope.Mode), scope.Paths, after)
	if err != nil || !ok {
		return nil, after, files, err
	}
	if name != "" && name != w.Name {
		return nil, nil, nil, &toolrejection.ToolReject{
			Code: policycode.ToolArgsInvalid,
			Data: map[string]any{"tool": "task", "field": "name", "worker": w.Name, "reason": "planned_worker_name_mismatch"},
		}
	}
	*scope, files = roundFocus(*scope, files, w, nil)
	return &w, mergedAfter, files, nil
}

// roundFocus resolves files independently of scope. A plan supplies defaults
// for the first round only. Later rounds keep the job's files, even none, and
// keep its paths while the scope mode holds. A round that returns to the
// worker's own mode has the worker's files as its paths again.
func roundFocus(scope api.TaskScope, files []string, plan workerrecords.Worker, prior *api.WorkerTask) (api.TaskScope, []string) {
	if prior != nil {
		last := prior.EffectiveScope()
		if scope.Mode == last.Mode {
			scope.Paths, scope.BaseOverlayID = last.Paths, last.BaseOverlayID
		} else if scope.Mode == api.TaskScopeMode(plan.ScopeMode) {
			scope.Paths = slices.Clone(plan.Files)
		}
		return scope, slices.Clone(prior.Files)
	}
	if files == nil {
		files = slices.Clone(plan.Files)
	}
	if len(scope.Paths) == 0 && scope.Mode == api.TaskScopeMode(plan.ScopeMode) {
		scope.Paths = slices.Clone(plan.Files)
	}
	return scope, files
}

func resolveTaskBaseResultID(ctx context.Context, deps TaskToolDeps, task api.WorkerTask) (string, error) {
	baseJob := strings.TrimSpace(task.EffectiveScope().BaseOverlayID)
	if baseJob == "" {
		return "", nil
	}
	names, ok, err := deps.WorkerRecords.NamesByJob(ctx, baseJob)
	if err != nil {
		return "", err
	}
	if !ok || strings.TrimSpace(names.Handle) == "" {
		return "", fmt.Errorf("%w: %s has no settled result", workerlane.ErrStackedBaseUnavailable, baseJob)
	}
	return names.Handle, nil
}

// bindReviewSubject resolves the sealed result the task addresses.
func bindReviewSubject(ctx context.Context, deps TaskToolDeps, tctx tools.ToolContext, handle string) (*workerrecords.ReviewSubject, error) {
	if handle == "" {
		return nil, nil
	}
	subject, err := deps.Reviews.Review(ctx, coordinatorActor(tctx), handle)
	if err != nil {
		return nil, reviewReject(handle, err)
	}
	return &subject, nil
}

// resolveTaskAddresses turns the worker names in after_workers into the jobs
// of those workers' latest rounds, and a result handle in base_overlay_id
// into its job. A prerequisite follows its producer's later rounds on its
// own, so the latest round is where it starts.
func resolveTaskAddresses(ctx context.Context, deps TaskToolDeps, tctx tools.ToolContext, after []string, scope *api.TaskScope) ([]string, error) {
	actor := coordinatorActor(tctx)
	jobs := make([]string, 0, len(after))
	for _, name := range after {
		w, err := deps.WorkerRecords.Resolve(ctx, actor, name)
		if errors.Is(err, workerrecords.ErrWorkerNotFound) {
			return nil, &toolrejection.ToolReject{Code: policycode.WorkerNameUnknown, Data: map[string]any{"tool": "task", "worker": name}}
		}
		if err != nil {
			return nil, err
		}
		rounds, err := deps.WorkerRecords.Rounds(ctx, actor, w.ID)
		if err != nil {
			return nil, err
		}
		if len(rounds) == 0 {
			return nil, &toolrejection.ToolReject{Code: policycode.WorkerNameUnknown, Data: map[string]any{"tool": "task", "worker": name}}
		}
		jobs = append(jobs, rounds[len(rounds)-1].JobID)
	}
	if scope != nil && strings.TrimSpace(scope.BaseOverlayID) != "" {
		handle := strings.TrimSpace(scope.BaseOverlayID)
		ref, err := deps.WorkerRecords.Result(ctx, actor, handle)
		if errors.Is(err, workerrecords.ErrResultNotFound) {
			return nil, &toolrejection.ToolReject{Code: policycode.ResultHandleUnknown, Data: map[string]any{"tool": "task", "overlay_id": handle}}
		}
		if err != nil {
			return nil, err
		}
		if len(tctx.Source.Roots) > 0 {
			if deps.Lanes == nil || deps.Lanes.Lanes == nil {
				return nil, fmt.Errorf("worker lanes unavailable")
			}
			if err := deps.Lanes.Lanes.CheckResultWorkspace(ctx, ref.JobID, ref.ResultID, tctx.Source.Roots); err != nil {
				return nil, ToolRejectFromError("task", "", "", err, handle)
			}
		}
		scope.BaseOverlayID = ref.JobID
	}
	return jobs, nil
}

func reviewReject(handle string, err error) error {
	var settled *workerops.ReviewSettledError
	switch {
	case errors.Is(err, workerrecords.ErrResultNotFound):
		return &toolrejection.ToolReject{Code: policycode.ResultHandleUnknown, Data: map[string]any{"tool": "task", "overlay_id": handle}}
	case errors.Is(err, workerrecords.ErrSourceUnavailable):
		return &toolrejection.ToolReject{Code: policycode.ReviewSourceUnavailable, Data: map[string]any{"tool": "task", "overlay_id": handle}}
	case errors.Is(err, workerops.ErrReviewNoChanges):
		return &toolrejection.ToolReject{Code: policycode.ReviewOfNoChanges, Data: map[string]any{"tool": "task", "overlay_id": handle}}
	case errors.As(err, &settled):
		status := api.WorkerMergeStatusRejected
		if settled.Change == workerrecords.ChangeLanded {
			status = api.WorkerMergeStatusMerged
		}
		return &toolrejection.ToolReject{Code: policycode.ReviewOfNotAdmitted, Data: map[string]any{"tool": "task", "overlay_id": handle, "worker": settled.Worker, "merge_status": string(status)}}
	}
	return err
}
