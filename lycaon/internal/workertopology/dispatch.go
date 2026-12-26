package workertopology

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

// DispatchUnit enqueues a unit's job held, admits its round and releases it. A
// job whose dispatch fails before the release is canceled; one that cannot be
// canceled either stays held, and the end of its run cancels it.
func (r *Runtime) DispatchUnit(ctx context.Context, batchID, unitID string, binding *workspace.Binding) (*orchestration.TopologyUnit, error) {
	batchID = strings.TrimSpace(batchID)
	r.mu.Lock()
	b, ok := r.batches[batchID]
	var batchCopy orchestration.TopologyBatch
	var unitCopy orchestration.TopologyUnit
	foundUnit := false
	if ok {
		batchCopy = *b
		for _, u := range r.units[batchID] {
			if u.ID == unitID {
				unitCopy = u
				foundUnit = true
				break
			}
		}
	}
	r.mu.Unlock()
	if !ok || !foundUnit {
		return nil, fmt.Errorf("topology unit %q not found in batch %q: %w", unitID, batchID, orchestration.ErrTopologyUnitNotFound)
	}
	if batchCopy.WorkspaceMode == orchestration.WorkspaceIsolated && (binding == nil || strings.TrimSpace(binding.ID) == "" || strings.TrimSpace(binding.Root) == "") {
		return nil, fmt.Errorf("isolated topology unit %q missing workspace binding", unitID)
	}

	jobID, err := r.Queue.Enqueue(ctx, buildDispatchTask(batchCopy, unitCopy, binding))
	if err != nil {
		return nil, err
	}
	actor := coordinatorActorForSession(batchCopy.SessionID)
	roundOp := workerrecords.Op{ID: "topology:" + batchID + ":round:" + unitID}
	admitted := false
	if err := workerops.StartHeldJob(ctx, r.Queue, jobID, func() error {
		_, err := r.Records.AdmitRound(ctx, actor, roundOp, unitCopy.WorkerID, workerrecords.RoundSpec{
			JobID:           jobID,
			ExecutionTarget: string(api.ExecutionTargetLocal),
		})
		admitted = err == nil
		if errors.Is(err, workerrecords.ErrWorkerClosed) {
			return fmt.Errorf("topology unit %q closed in batch %q: %w: %w", unitID, batchID, orchestration.ErrTopologyUnitNotFound, err)
		}
		return err
	}); err != nil {
		if admitted && errors.Is(err, workerops.ErrHeldJobLeft) {
			r.recordDispatchedUnit(batchID, unitID, jobID)
		}
		return nil, err
	}
	r.recordDispatchedUnit(batchID, unitID, jobID)
	return r.GetUnit(ctx, batchID, unitID)
}

func (r *Runtime) recordDispatchedUnit(batchID, unitID, jobID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.units[batchID] {
		if r.units[batchID][i].ID != unitID {
			continue
		}
		r.units[batchID][i].JobID = jobID
		if !r.units[batchID][i].Status.IsTerminal() {
			r.units[batchID][i].Status = api.LegStatusDispatched
		}
		break
	}
}

func buildDispatchTask(batchCopy orchestration.TopologyBatch, unitCopy orchestration.TopologyUnit, binding *workspace.Binding) api.WorkerTask {
	mode := api.TaskScopeModeRead
	if strings.TrimSpace(unitCopy.AgentType) == orchestration.ProfileImplementer {
		mode = api.TaskScopeModeWrite
	}
	workflowPhase := ""
	workflowWorkID := ""
	if strings.TrimSpace(batchCopy.WorkflowRunID) != "" {
		workflowPhase = unitCopy.Phase
		workflowWorkID = unitCopy.WorkID
	} else if strings.TrimSpace(batchCopy.BlueprintPath) != "" {
		workflowWorkID = unitCopy.WorkID
	}
	prompt := strings.TrimSpace(unitCopy.Prompt)
	if prompt == "" {
		prompt = strings.TrimSpace(unitCopy.WorkID)
	}
	brief := strings.TrimSpace(unitCopy.WorkID)
	if brief == "" {
		brief = prompt
	}
	workspacePath := batchCopy.WorkspacePath
	workspaceRoot := unitCopy.WorkspaceRoot
	if binding != nil && strings.TrimSpace(binding.Root) != "" {
		workspacePath = binding.Root
		workspaceRoot = binding.Root
	}
	return api.WorkerTask{
		ParentSessionID: batchCopy.SessionID,
		ProjectID:       batchCopy.ProjectID,
		AgentType:       unitCopy.AgentType,
		Brief:           brief,
		Prompt:          prompt,
		Files:           []string{"**/*"},
		Scope:           &api.TaskScope{Mode: mode, Paths: []string{"**/*"}},
		WorkspacePath:   workspacePath,
		WorkspaceRoot:   workspaceRoot,
		WorkflowRunID:   batchCopy.WorkflowRunID,
		WorkflowPhase:   workflowPhase,
		WorkflowWorkID:  workflowWorkID,
		SpawnReason:     api.SpawnReasonInitial,
		Status:          api.WorkerStatusHeld,
		ExecutionTarget: api.ExecutionTargetLocal,
	}
}

func (r *Runtime) WorkflowWorkStatuses(
	ctx context.Context,
	workflowRunID string,
) (map[string]api.LegStatus, error) {
	workflowRunID = strings.TrimSpace(workflowRunID)
	if workflowRunID == "" {
		return nil, nil
	}
	workers, err := r.Records.ByWorkflowRun(ctx, workflowRunID)
	if err != nil {
		return nil, err
	}
	if len(workers) == 0 {
		return nil, nil
	}
	out := make(map[string]api.LegStatus, len(workers))
	for _, w := range workers {
		if w.WorkflowWorkID == "" || w.ClosedReason == workerrecords.CloseSuperseded {
			continue
		}
		status, _, _, _, _, pErr := r.projectWorkerUnit(ctx, w)
		if pErr != nil {
			return nil, pErr
		}
		out[w.WorkflowWorkID] = status
	}
	return out, nil
}

func (r *Runtime) projectWorkerUnit(
	ctx context.Context,
	w workerrecords.Worker,
) (status api.LegStatus, summary, jobID, wsID, wsRoot string, err error) {
	actor := coordinatorActorForSession(w.SessionID)
	rounds, err := r.Records.Rounds(ctx, actor, w.ID)
	if err != nil {
		return "", "", "", "", "", err
	}
	if len(rounds) == 0 {
		if w.ClosedAt != "" {
			return api.LegStatusCanceled, "", "", "", "", nil
		}
		return api.LegStatusPending, "", "", "", "", nil
	}
	latest := rounds[len(rounds)-1]
	jobID = latest.JobID
	if jobID != "" {
		task, ok, err := r.Tasks.ReadTask(ctx, jobID)
		if err != nil {
			return "", "", "", "", "", err
		}
		if ok {
			wsID = task.WorkspaceRootID
			wsRoot = task.WorkspaceRoot
			if wsRoot == "" {
				wsRoot = task.WorkspacePath
			}
			switch task.Status {
			case api.WorkerStatusPending, api.WorkerStatusHeld:
				return api.LegStatusDispatched, "", jobID, wsID, wsRoot, nil
			case api.WorkerStatusRunning, api.WorkerStatusWaiting:
				return api.LegStatusRunning, "", jobID, wsID, wsRoot, nil
			case api.WorkerStatusComplete:
				if task.Result != nil {
					summary = strings.TrimSpace(task.Result.Summary)
				}
				return api.LegStatusComplete, summary, jobID, wsID, wsRoot, nil
			case api.WorkerStatusFailed:
				return api.LegStatusFailed, "", jobID, wsID, wsRoot, nil
			case api.WorkerStatusCanceled:
				return api.LegStatusCanceled, "", jobID, wsID, wsRoot, nil
			}
		}
	}
	if latest.SettledAt != "" {
		if latest.ResultID != "" {
			return api.LegStatusComplete, "", jobID, wsID, wsRoot, nil
		}
		return api.LegStatusCanceled, "", jobID, wsID, wsRoot, nil
	}
	return api.LegStatusRunning, "", jobID, wsID, wsRoot, nil
}

func computeBatchStatus(units []orchestration.TopologyUnit, current orchestration.TopologyBatchStatus) orchestration.TopologyBatchStatus {
	if len(units) == 0 {
		return current
	}
	anyFailed := false
	for _, u := range units {
		if !u.Status.IsTerminal() {
			return orchestration.TopologyBatchActive
		}
		if u.Status == api.LegStatusFailed || u.Status == api.LegStatusCanceled {
			anyFailed = true
		}
	}
	if anyFailed {
		return orchestration.TopologyBatchFailed
	}
	return orchestration.TopologyBatchDone
}

func coordinatorActorForSession(sessionID string) workerrecords.Actor {
	sessionID = strings.TrimSpace(sessionID)
	return workerrecords.Actor{
		SessionID:   sessionID,
		Role:        workerrecords.RoleCoordinator,
		PrincipalID: sessionID,
	}
}
