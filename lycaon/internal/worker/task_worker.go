package worker

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

func replayTaskCall(ctx context.Context, deps TaskToolDeps, tctx tools.ToolContext, sourceDigest string) (string, bool, error) {
	if deps.TaskReceipt == nil || strings.TrimSpace(tctx.Identity.ToolCallID) == "" {
		return "", false, nil
	}
	prior, err := deps.TaskReceipt(ctx, tctx.Identity.SessionID, strings.TrimSpace(tctx.Identity.ToolCallID))
	if err != nil || prior == nil {
		return "", false, err
	}
	if err := compareTaskReceipt(prior, api.WorkerTask{SourceCall: api.WorkerSourceCall{ID: tctx.Identity.ToolCallID, ArgsDigest: sourceDigest}}); err != nil {
		return "", true, err
	}
	scope := project.ScopeFromToolContext(tctx.Identity.ProjectID, tctx.Source.ActiveRootID, tctx.Source.Roots, tctx.ActiveRootPath())
	var name string
	record := func() (err error) {
		if name, err = startWorkerRound(ctx, deps, tctx, *prior); err != nil {
			return err
		}
		return accountReplayedReview(ctx, deps, tctx, prior.ID)
	}
	if prior.HoldReason == string(workerstate.HeldForRound) {
		err = workerops.StartHeldJob(ctx, deps.Queue, prior.ID, record)
	} else {
		err = record()
	}
	if err != nil {
		return "", true, runstate.RefuseToolCall("task", err)
	}
	out, err := taskEnqueueOutput(tctx, scope, *prior, name)
	return out, true, err
}

func parseTaskFilesArg(args map[string]any) []string {
	var files []string
	if raw, ok := args["files"].([]any); ok {
		for _, item := range raw {
			if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
				files = append(files, strings.TrimSpace(s))
			}
		}
	}
	return files
}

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
	var mode string
	var paths []string
	if scope != nil {
		mode = string(scope.Mode)
		paths = scope.Paths
	}
	w, mergedAfter, ok, err := deps.Plan.PreparePlannedTask(ctx, coordinatorActor(tctx), projectID, workID, mode, paths, after)
	if err != nil || !ok {
		return nil, after, files, err
	}
	if name != "" && name != w.Name {
		return nil, nil, nil, &toolrejection.ToolReject{
			Code: policycode.ToolArgsInvalid,
			Data: map[string]any{"tool": "task", "field": "name", "worker": w.Name, "reason": "planned_worker_name_mismatch"},
		}
	}
	if len(files) == 0 && len(w.Files) > 0 {
		files = append([]string(nil), w.Files...)
	}
	if scope != nil && len(scope.Paths) == 0 && len(w.Files) > 0 {
		scope.Paths = append([]string(nil), w.Files...)
	}
	return &w, mergedAfter, files, nil
}

func workerNameArg(args map[string]any) (string, error) {
	raw, ok := args["name"]
	if !ok || raw == nil {
		return "", nil
	}
	name, ok := raw.(string)
	name = strings.TrimSpace(name)
	if !ok || name == "" || len([]rune(name)) > 64 {
		return "", &toolrejection.ToolReject{Code: policycode.ToolArgsInvalid, Data: map[string]any{"tool": "task", "field": "name", "reason": "invalid_worker_name"}}
	}
	return name, nil
}

func taskWorkerOp(tctx tools.ToolContext, part string) workerrecords.Op {
	return workerrecords.Op{ID: "task:" + strings.TrimSpace(tctx.Identity.SessionID) + ":" + strings.TrimSpace(tctx.Identity.ToolCallID) + ":" + part}
}

func buildTaskWorkerSpec(ctx context.Context, deps TaskToolDeps, task api.WorkerTask, name string, charter api.WorkerTaskCharter) workerrecords.WorkerSpec {
	mode := workerrecords.ScopeRead
	if task.EffectiveScope().IsWrite() {
		mode = workerrecords.ScopeWrite
	}
	var baseSHA string
	if deps.HeadSHA != nil {
		if root := strings.TrimSpace(task.PrimaryRootPath()); root != "" {
			if sha, shaErr := deps.HeadSHA.HeadSHA(ctx, root); shaErr == nil {
				baseSHA = strings.TrimSpace(sha)
			}
		}
	}
	return workerrecords.WorkerSpec{
		Name: name, AgentType: task.AgentType, ScopeMode: mode, Charter: charter,
		BaseSHA:       baseSHA,
		WorkflowRunID: task.WorkflowRunID, WorkflowPhase: task.WorkflowPhase, WorkflowWorkID: task.WorkflowWorkID,
	}
}

func buildTaskRoundSpec(task api.WorkerTask, subject *workerrecords.ReviewSubject) (workerrecords.RoundSpec, error) {
	target := string(task.ExecutionTarget)
	if target == "" {
		target = string(api.ExecutionTargetLocal)
	}
	spec := workerrecords.RoundSpec{JobID: task.ID, ExecutionTarget: target}
	if subject != nil {
		var err error
		if spec.ReviewSubject, err = json.Marshal(subject); err != nil {
			return workerrecords.RoundSpec{}, err
		}
	}
	return spec, nil
}

// startAtomicTask creates any new worker, its held job, and its first round in
// one SQLite transaction, then records any review start and releases the job.
func startAtomicTask(
	ctx context.Context,
	deps TaskToolDeps,
	tctx tools.ToolContext,
	task api.WorkerTask,
	name string,
	charter api.WorkerTaskCharter,
	planned *workerrecords.Worker,
	subject *workerrecords.ReviewSubject,
) (api.WorkerTask, workerrecords.WorkerReceipt, error) {
	actor := coordinatorActor(tctx)
	req := workerrecords.StartWorkerRequest{
		Actor:    actor,
		WorkerOp: taskWorkerOp(tctx, "worker"),
		RoundOp:  taskWorkerOp(tctx, "round"),
		ReviewOp: taskWorkerOp(tctx, "review"),
		BriefOp:  taskWorkerOp(tctx, "brief"),
	}
	if planned != nil {
		req.ExistingWorkerID = planned.ID
		c := charter
		req.Charter = &c
	} else {
		if strings.TrimSpace(tctx.Identity.ToolCallID) == "" {
			return task, workerrecords.WorkerReceipt{}, runstate.RefuseToolCall("task", fmt.Errorf("task requires a tool call identity"))
		}
		if task.WorkflowRunID != "" && task.WorkflowWorkID != "" {
			req.BeforeCreate = func(ctx context.Context, tx *workerrecords.StartWorkerTx) error {
				return deps.Plan.SupersedeSettledWorkflowWorkerTx(ctx, tx, actor, taskWorkerOp(tctx, "supersede"), task.WorkflowRunID, task.WorkflowPhase, task.WorkflowWorkID)
			}
		}
		req.WorkerSpec = buildTaskWorkerSpec(ctx, deps, task, name, charter)
	}

	var created workerrecords.WorkerReceipt
	enqueuedID, err := deps.Queue.EnqueueWithTx(ctx, "", task, func(ctx context.Context, prepared api.WorkerTask, insertJob func(ctx context.Context, tx *sql.Tx) error) (string, error) {
		roundSpec, err := buildTaskRoundSpec(prepared, subject)
		if err != nil {
			return "", err
		}
		txReq := req
		txReq.RoundSpec = roundSpec
		txReq.InsertJob = insertJob
		receipt, _, err := deps.WorkerRecords.StartWorkerRound(ctx, txReq)
		if err != nil {
			return "", err
		}
		created = receipt
		return prepared.ID, nil
	})
	if err != nil {
		if errors.Is(err, workerrecords.ErrNameTaken) {
			return task, created, &toolrejection.ToolReject{Code: policycode.TaskWorkerNameTaken, Data: map[string]any{"tool": "task", "worker": name}}
		}
		var active *ReviewAssignmentActiveError
		if errors.As(err, &active) {
			return task, created, &toolrejection.ToolReject{Code: policycode.ToolArgsInvalid, Data: map[string]any{"tool": "task", "field": "workflow_work_id", "reason": "review_assignment_already_active", "action": "wait_for_work", "job_ids": []string{active.JobID}, "workflow_work_id": task.WorkflowWorkID}}
		}
		return task, created, runstate.RefuseToolCall("task", err)
	}
	task.ID = enqueuedID
	if created.Name == "" {
		round, admitted, rErr := deps.WorkerRecords.RoundByJob(ctx, task.ID)
		if rErr != nil {
			return task, created, runstate.RefuseToolCall("task", rErr)
		}
		if !admitted {
			return task, created, runstate.RefuseToolCall("task", fmt.Errorf("worker round missing for job %s", task.ID))
		}
		w, wErr := deps.WorkerRecords.Worker(ctx, actor, round.WorkerID)
		if wErr != nil {
			return task, created, runstate.RefuseToolCall("task", wErr)
		}
		created = workerrecords.WorkerReceipt{WorkerID: w.ID, Name: w.Name}
	}
	if subject != nil && deps.Reviews != nil {
		deps.Reviews.NoteReviewAccounted(actor.SessionID, subject.JobID)
	}
	if err := workerops.StartHeldJob(ctx, deps.Queue, task.ID, nil); err != nil {
		return task, created, runstate.RefuseToolCall("task", err)
	}
	if deps.TaskReceipt != nil && strings.TrimSpace(tctx.Identity.ToolCallID) != "" {
		stored, rErr := deps.TaskReceipt(ctx, tctx.Identity.SessionID, tctx.Identity.ToolCallID)
		if rErr != nil {
			return task, created, runstate.RefuseToolCall("task", rErr)
		}
		if stored != nil {
			return *stored, created, nil
		}
	}
	if subject != nil {
		task.ReviewOf = subject.ResultID
	}
	task.WorkspaceKind = workerrecords.JobWorkPlace(workerrecords.JobWorkPlaceInput{Task: &task}).Kind
	return task, created, nil
}

// startWorkerRound finds the worker and round a replayed task call created,
// admitting the round if a pre-atomic replay still had a held job without one.
func startWorkerRound(ctx context.Context, deps TaskToolDeps, tctx tools.ToolContext, task api.WorkerTask) (string, error) {
	actor := coordinatorActor(tctx)
	if round, admitted, err := deps.WorkerRecords.RoundByJob(ctx, task.ID); err != nil {
		return "", err
	} else if admitted {
		w, wErr := deps.WorkerRecords.Worker(ctx, actor, round.WorkerID)
		if wErr != nil {
			return "", wErr
		}
		return w.Name, nil
	}
	if task.Status.IsTerminal() {
		return "", fmt.Errorf("task %s ended before its worker started", task.ID)
	}
	receipt, err := resolveReplayedWorkerReceipt(ctx, deps, actor, tctx, task)
	if err != nil {
		return "", err
	}
	target := string(task.ExecutionTarget)
	if target == "" {
		target = string(api.ExecutionTargetLocal)
	}
	spec := workerrecords.RoundSpec{JobID: task.ID, ExecutionTarget: target}
	if _, err := deps.WorkerRecords.AdmitRound(ctx, actor, taskWorkerOp(tctx, "round"), receipt.WorkerID, spec); err != nil {
		return "", err
	}
	return receipt.Name, nil
}

func resolveReplayedWorkerReceipt(ctx context.Context, deps TaskToolDeps, actor workerrecords.Actor, tctx tools.ToolContext, task api.WorkerTask) (workerrecords.WorkerReceipt, error) {
	kind, raw, ok, err := deps.WorkerRecords.Operation(ctx, actor, taskWorkerOp(tctx, "worker").ID)
	if err != nil {
		return workerrecords.WorkerReceipt{}, err
	}
	if ok && kind == "create_worker" {
		var w workerrecords.WorkerReceipt
		err = json.Unmarshal(raw, &w)
		return w, err
	}
	if strings.TrimSpace(task.WorkflowWorkID) != "" {
		workers, wErr := deps.WorkerRecords.Workers(ctx, actor)
		if wErr != nil {
			return workerrecords.WorkerReceipt{}, wErr
		}
		for _, w := range workers {
			if w.ClosedAt == "" && w.WorkflowWorkID == task.WorkflowWorkID {
				return workerrecords.WorkerReceipt{WorkerID: w.ID, Name: w.Name}, nil
			}
		}
	}
	return workerrecords.WorkerReceipt{}, fmt.Errorf("task %s started no worker", task.ID)
}

// bindReviewSubject validates review_of and resolves the sealed result it addresses.
func bindReviewSubject(ctx context.Context, deps TaskToolDeps, tctx tools.ToolContext, args map[string]any, workflowWorkID string, after []string, scope api.TaskScope) (*workerrecords.ReviewSubject, error) {
	raw, given := args["review_of"]
	if !given || raw == nil {
		return nil, nil
	}
	handle, _ := raw.(string)
	handle = strings.TrimSpace(handle)
	invalid := func(reason string) error {
		return &toolrejection.ToolReject{Code: policycode.ToolArgsInvalid, Data: map[string]any{"tool": "task", "field": "review_of", "reason": reason}}
	}
	switch {
	case handle == "":
		return nil, invalid("result_handle_required")
	case scope.IsWrite():
		return nil, invalid("review_requires_read_scope")
	case strings.TrimSpace(scope.BaseOverlayID) != "":
		return nil, invalid("review_excludes_base_overlay_id")
	case len(after) > 0:
		return nil, invalid("review_excludes_after_workers")
	case workflowWorkID != "":
		return nil, invalid("review_excludes_workflow_work_id")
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
		scope.BaseOverlayID = ref.JobID
	}
	return jobs, nil
}

// accountReplayedReview notifies the in-memory progress latch for a replayed
// review whose round and result accounting already committed.
func accountReplayedReview(ctx context.Context, deps TaskToolDeps, tctx tools.ToolContext, jobID string) error {
	round, ok, err := deps.WorkerRecords.RoundByJob(ctx, jobID)
	if err != nil || !ok {
		return err
	}
	subject, reviewer, err := round.Subject()
	if err != nil {
		return err
	}
	if !reviewer || deps.Reviews == nil {
		return nil
	}
	deps.Reviews.NoteReviewAccounted(tctx.Identity.SessionID, subject.JobID)
	return nil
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
