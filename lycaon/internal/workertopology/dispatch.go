package workertopology

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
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

	actor := coordinatorActorForSession(batchCopy.SessionID)
	roundOp := workerrecords.Op{ID: "topology:" + batchID + ":round:" + unitID}
	if kind, raw, exists, err := r.Records.Operation(ctx, actor, roundOp); err != nil {
		if errors.Is(err, workerrecords.ErrOperationConflict) || errors.Is(err, workerrecords.ErrInvalidActor) {
			return nil, err
		}
		return nil, runstate.NotWritten(err)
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
		unit := r.recordDispatchedUnit(batchID, unitID, receipt.JobID)
		return &unit, nil
	}

	if err := r.Coordination.Check(ctx, batchCopy.SessionID, "", unitCopy.AgentType); err != nil {
		return nil, err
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
	unit := r.recordDispatchedUnit(batchID, unitID, stored.ID)
	return &unit, nil
}

func (r *Runtime) recordDispatchedUnit(batchID, unitID, jobID string) orchestration.TopologyUnit {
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
		return r.units[batchID][i]
	}
	return orchestration.TopologyUnit{ID: unitID, JobID: jobID, Status: api.LegStatusDispatched}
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
		status, _, _, pErr := r.projectWorkerUnit(ctx, w)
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
) (status api.LegStatus, summary, jobID string, err error) {
	actor := coordinatorActorForSession(w.SessionID)
	stateSummary, err := r.Records.ReadStateSummary(ctx, actor, w.ID)
	if err != nil {
		return "", "", "", err
	}
	obs, err := workeroutcomes.StateReader{
		Jobs:      r.Tasks,
		Decisions: r.Decisions,
	}.Observe(ctx, actor, w, stateSummary, nil)
	if err != nil {
		return "", "", "", err
	}
	if stateSummary.LatestRound == nil {
		return legStatusFromView(obs.View, obs.Facts, false, nil), "", "", nil
	}
	jobID = stateSummary.LatestRound.JobID
	if obs.LatestJob == nil {
		// Only the job says how its round ended; a failed one has a result too.
		return "", "", "", fmt.Errorf("%w: worker %q has no job %q", orchestration.ErrTopologyUnitNotFound, w.ID, jobID)
	}
	status = legStatusFromView(obs.View, obs.Facts, true, obs.LatestJob)
	switch status {
	case api.LegStatusComplete:
		if obs.LatestJob.Result != nil {
			summary = strings.TrimSpace(obs.LatestJob.Result.Summary)
		}
	case api.LegStatusFailed:
		summary = unitFailureSummary(obs.LatestJob)
	}
	return status, summary, jobID, nil
}

func unitFailureSummary(job *api.WorkerTask) string {
	if job == nil {
		return ""
	}
	if job.Result != nil {
		if s := strings.TrimSpace(job.Result.Summary); s != "" {
			return s
		}
		if cr := job.Result.CompletionReport; cr != nil {
			if b := strings.TrimSpace(cr.Brief); b != "" {
				return b
			}
			var risks []string
			for _, risk := range cr.RemainingRisk {
				if trimmed := strings.TrimSpace(risk); trimmed != "" {
					risks = append(risks, trimmed)
				}
			}
			if len(risks) > 0 {
				return strings.Join(risks, "; ")
			}
			var gaps []string
			for _, gap := range cr.CoverageGaps {
				if reason := strings.TrimSpace(gap.Reason); reason != "" {
					gaps = append(gaps, reason)
				} else if subj := strings.TrimSpace(gap.Subject); subj != "" {
					gaps = append(gaps, subj)
				}
			}
			if len(gaps) > 0 {
				return strings.Join(gaps, "; ")
			}
		}
		if r := strings.TrimSpace(job.Result.Response); r != "" {
			return r
		}
	}
	return strings.TrimSpace(job.Error)
}

func settledRoundLegStatus(viewState api.WorkerState, latest *workerstate.Round, job *api.WorkerTask) api.LegStatus {
	if viewState != api.WorkerStateClosed && job != nil && workeroutcomes.TaskResultStanding(job).CarriesOn() {
		return api.LegStatusDispatched
	}
	if latest != nil && latest.Reported {
		if job != nil && api.WorkerTaskLegStatus(*job) == string(api.CompletionLegStatusBlocked) {
			return api.LegStatusFailed
		}
		return api.LegStatusComplete
	}
	if job != nil && job.Status == api.WorkerStatusCanceled {
		return api.LegStatusCanceled
	}
	return api.LegStatusFailed
}

func legStatusFromView(view workerstate.View, facts workerstate.Facts, hasRound bool, job *api.WorkerTask) api.LegStatus {
	switch view.State {
	case api.WorkerStateClosed:
		if hasRound && facts.Latest != nil && facts.Latest.Settled {
			return settledRoundLegStatus(view.State, facts.Latest, job)
		}
		return api.LegStatusCanceled
	case api.WorkerStatePlanned:
		return api.LegStatusPending
	case api.WorkerStateWaiting, api.WorkerStateAsking:
		return api.LegStatusHeld
	case api.WorkerStateWorking:
		if view.Reason == workerstate.ReasonQueued {
			return api.LegStatusDispatched
		}
		return api.LegStatusRunning
	case api.WorkerStateDelivered:
		return settledRoundLegStatus(view.State, facts.Latest, job)
	case api.WorkerStateIdle:
		if !hasRound {
			return api.LegStatusPending
		}
		return settledRoundLegStatus(view.State, facts.Latest, job)
	case api.WorkerStateFailed:
		return settledRoundLegStatus(view.State, facts.Latest, job)
	case api.WorkerStateRecovering:
		if !hasRound {
			return api.LegStatusPending
		}
		return api.LegStatusHeld
	default:
		return api.LegStatusPending
	}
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
