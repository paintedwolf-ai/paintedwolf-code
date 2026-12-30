package workertopology

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// DispatchUnit inserts a unit's job and admits its round in one transaction so
// the job is claimable with the commit and no job exists without a round.
func (r *Runtime) DispatchUnit(ctx context.Context, batchID, unitID string) (*orchestration.TopologyUnit, error) {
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
		return nil, fmt.Errorf("%w: unit %q in batch %q", orchestration.ErrTopologyUnitNotFound, unitID, batchID)
	}
	if batchCopy.Status == orchestration.TopologyBatchAborted {
		return nil, fmt.Errorf("topology batch %q is aborted", batchID)
	}

	actor := coordinatorActorForSession(batchCopy.SessionID)
	roundOp := workerrecords.Op{ID: "topology:" + batchID + ":round:" + unitID}
	if kind, raw, exists, err := r.Records.Operation(ctx, actor, roundOp.ID); err != nil {
		return nil, err
	} else if exists {
		if kind != "admit_round" {
			return nil, workerrecords.ErrOperationConflict
		}
		var receipt workerrecords.RoundReceipt
		if err := json.Unmarshal(raw, &receipt); err != nil {
			return nil, err
		}
		if receipt.WorkerID != unitCopy.WorkerID {
			return nil, workerrecords.ErrOperationConflict
		}
		unit := r.recordDispatchedUnit(batchID, unitID, receipt.JobID, "", batchCopy.WorkspacePath)
		return &unit, nil
	}

	stored, err := r.Queue.EnqueueWithTx(ctx, batchCopy.ProjectID, buildDispatchTask(batchCopy, unitCopy), func(ctx context.Context, prepared api.WorkerTask, hooks worker.TxJobHooks) (string, error) {
		res, err := r.Records.StartWorkerRound(ctx, workerrecords.StartWorkerRequest{
			Actor:            actor,
			RoundOp:          roundOp,
			ExistingWorkerID: unitCopy.WorkerID,
			RoundSpec: workerrecords.RoundSpec{
				JobID:           prepared.ID,
				ExecutionTarget: string(prepared.ExecutionTarget),
			},
			InsertJob:   hooks.Insert,
			AnnounceJob: hooks.Announce,
		})
		if errors.Is(err, workerrecords.ErrWorkerClosed) {
			return "", fmt.Errorf("topology unit %q closed in batch %q: %w: %w", unitID, batchID, orchestration.ErrTopologyUnitNotFound, err)
		}
		if err != nil {
			return "", err
		}
		return res.Round.JobID, nil
	})
	if err != nil {
		return nil, err
	}
	wsRoot := stored.WorkspaceRoot
	if wsRoot == "" {
		wsRoot = stored.WorkspacePath
	}
	unit := r.recordDispatchedUnit(batchID, unitID, stored.ID, stored.WorkspaceRootID, wsRoot)
	return &unit, nil
}

func (r *Runtime) recordDispatchedUnit(batchID, unitID, jobID, wsID, wsRoot string) orchestration.TopologyUnit {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.units[batchID] {
		if r.units[batchID][i].ID != unitID {
			continue
		}
		r.units[batchID][i].JobID = jobID
		if wsID != "" {
			r.units[batchID][i].WorkspaceID = wsID
		}
		if wsRoot != "" {
			r.units[batchID][i].WorkspaceRoot = wsRoot
		}
		if !r.units[batchID][i].Status.IsTerminal() {
			r.units[batchID][i].Status = api.LegStatusDispatched
		}
		return r.units[batchID][i]
	}
	return orchestration.TopologyUnit{ID: unitID, JobID: jobID, WorkspaceID: wsID, WorkspaceRoot: wsRoot, Status: api.LegStatusDispatched}
}

func buildDispatchTask(batchCopy orchestration.TopologyBatch, unitCopy orchestration.TopologyUnit) api.WorkerTask {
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
	return api.WorkerTask{
		ParentSessionID: batchCopy.SessionID,
		ProjectID:       batchCopy.ProjectID,
		WorkerFolders: api.WorkerFolders{IsolatedWorkspace: orchestration.TopologyRequiresIsolation(orchestration.TopologySpec{
			Pattern:       batchCopy.Pattern,
			WorkspaceMode: batchCopy.WorkspaceMode,
		})},
		AgentType:       unitCopy.AgentType,
		Brief:           brief,
		Prompt:          prompt,
		Files:           []string{"**/*"},
		Scope:           &api.TaskScope{Mode: mode, Paths: []string{"**/*"}},
		WorkspacePath:   batchCopy.WorkspacePath,
		WorkflowRunID:   batchCopy.WorkflowRunID,
		WorkflowPhase:   workflowPhase,
		WorkflowWorkID:  workflowWorkID,
		SpawnReason:     api.SpawnReasonInitial,
		Status:          api.WorkerStatusPending,
		ExecutionTarget: api.ExecutionTargetLocal,
	}
}

func (r *Runtime) AbortBatch(ctx context.Context, batchID, reason string) error {
	units, err := r.ListUnits(ctx, batchID)
	if err != nil {
		return err
	}
	r.mu.Lock()
	b, ok := r.batches[strings.TrimSpace(batchID)]
	if !ok {
		r.mu.Unlock()
		return fmt.Errorf("%w: batch %q", orchestration.ErrTopologyUnitNotFound, batchID)
	}
	b.Status = computeBatchStatus(units, b.Status)
	if b.Status != orchestration.TopologyBatchActive {
		r.mu.Unlock()
		return nil
	}
	sessionID := b.SessionID
	r.mu.Unlock()

	if strings.TrimSpace(reason) == "" {
		reason = "aborted"
	}
	actor := coordinatorActorForSession(sessionID)
	for _, u := range units {
		if u.Status.IsTerminal() {
			continue
		}
		if u.JobID != "" && r.Queue != nil {
			if err := r.Queue.Cancel(ctx, u.JobID, nil); err != nil {
				return err
			}
			continue
		}
		if u.WorkerID != "" {
			op := workerrecords.Op{ID: "topology:" + batchID + ":abort:" + u.ID}
			if _, err := r.Records.Close(ctx, actor, op, u.WorkerID, reason); err != nil && !errors.Is(err, workerrecords.ErrRoundUnsettled) {
				return err
			}
		}
	}

	r.mu.Lock()
	if cur, exists := r.batches[batchID]; exists && cur.Status == orchestration.TopologyBatchActive {
		cur.Status = orchestration.TopologyBatchAborted
		cur.Reason = strings.TrimSpace(reason)
	}
	r.mu.Unlock()
	return nil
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
	if r.Tasks != nil && jobID != "" {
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
	// Only the job says how its round ended; a failed one has a result too.
	return "", "", "", "", "", fmt.Errorf("%w: worker %q has no job %q", orchestration.ErrTopologyUnitNotFound, w.ID, jobID)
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
